// file: core/audit/async_count_test.go
// version: 0.1.0
// guid: 60997bdf-1b7e-4565-9020-db9eea25887c
// last-edited: 2026-11-28

package audit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strconv"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/entity"
)

// detail is a records-lost record's count field, 0 when absent.
func detail(t *testing.T, r Record, key string) uint64 {
	t.Helper()
	v, ok := r.Details[key]
	if !ok {
		t.Fatalf("records-lost record has no %q: %v", key, r.Details)
	}
	n, err := strconv.ParseUint(fmt.Sprint(v), 10, 64)
	if err != nil {
		t.Fatalf("%s = %v: %v", key, v, err)
	}
	return n
}

// TestAudit_DroppedFoldCountsItsDenials (F4-08 counting): a fold record stands
// for Coalesced=n denials, so losing it loses n events, not 1, in every path
// that drops: a batch the stopping writer could not write, a record its bound
// cut, and a batch the running writer lost. Five identical denials and one
// from another address are six events in two records.
func TestAudit_DroppedFoldCountsItsDenials(t *testing.T) {
	emit := func(s *Store) {
		for range 5 {
			s.Emit(context.Background(), denial("POST /api/core/v1/roles/{id}"))
		}
		other := denial("POST /api/core/v1/roles/{id}")
		other.Actor.ClientAddr = "192.0.2.77"
		s.Emit(context.Background(), other)
	}
	for _, tc := range []struct {
		name string
		sink *budgetSink
		ctx  time.Duration
	}{
		{"a batch the stop could not write", &budgetSink{err: errors.New("the Batcave is flooded"), lossFast: true}, 5 * time.Second},
		{"records the stop's bound cut", &budgetSink{delay: time.Hour, lossFast: true}, 2 * time.Second},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			synctest.Test(t, func(t *testing.T) {
				s := budgetStore(t, e, &capLog{}, tc.sink)
				if err := s.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				emit(s)
				synctest.Wait()
				ctx, cancel := context.WithTimeout(context.Background(), tc.ctx)
				defer cancel()
				rep, _ := s.Shutdown(ctx)
				if rep.Dropped != 6 || rep.DroppedTotal != 6 {
					t.Errorf("report = %+v, want 6 events dropped (a fold of 5 and one more)", rep)
				}
				lost := lostRecords(tc.sink)
				if len(lost) != 1 || detail(t, lost[0], "dropped_at_stop") != 6 {
					t.Fatalf("records-lost = %v, want one with dropped_at_stop 6", lost)
				}
				if d := s.ctr.dropped.Load(); d != 6 {
					t.Errorf("audit_dropped_total = %d, want 6", d)
				}
			})
		})
	}
	t.Run("a batch the running writer lost", func(t *testing.T) {
		e := newEnv(t)
		synctest.Test(t, func(t *testing.T) {
			sk := &budgetSink{err: errors.New("the Batcave is flooded"), lossFast: true}
			s := budgetStore(t, e, &capLog{}, sk)
			if err := s.Start(context.Background()); err != nil {
				t.Fatal(err)
			}
			emit(s)
			time.Sleep(2 * time.Minute) // past the coalescing window: the folds are written, and fail
			synctest.Wait()
			if got := s.ctr.byCause[dropBatchFailed].Load(); got != 6 {
				t.Errorf("failed-batch drops = %d, want 6 events", got)
			}
			if got := s.ctr.byCause[dropAtStop].Load(); got != 0 {
				t.Errorf("at-stop drops = %d before any stop", got)
			}
			ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
			defer cancel()
			if _, err := s.Shutdown(ctx); err != nil {
				t.Fatal(err)
			}
		})
	})
}

// TestAudit_RecordsLostPartsAddUp (F4-08 counting): the record names each
// cause once and dropped_total is their sum and nothing else. One event is
// lost to each of the four causes the record carries (a failed batch while
// running, a refused event, a full queue, the stop), and an emit after the
// writer stopped is counted in audit_dropped_total and in PostStopEmits but in
// no part and not in the total.
func TestAudit_RecordsLostPartsAddUp(t *testing.T) {
	e := newEnv(t)
	synctest.Test(t, func(t *testing.T) {
		sk := &budgetSink{failFirst: 1, delay: time.Hour, lossFast: true}
		cl := &capLog{}
		d := e.deps()
		d.Log = slog.New(cl)
		s, err := newStore(Options{AsyncBuffer: 2, BatchMax: 1, CoalesceWindow: -1}, d)
		if err != nil {
			t.Fatal(err)
		}
		s.sink = sk
		if err := s.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		bg := context.Background()
		ev := Event{Action: "core.auth.login", Outcome: Failure, Actor: bruce(), Target: entity.Ref{Module: "core", Kind: "user", ID: "oracle"}}
		s.Emit(bg, ev)
		synctest.Wait() // the first write failed at once: a batch lost while running
		s.Emit(bg, ev)
		synctest.Wait() // the second is inside the stalled write
		s.Emit(bg, ev)
		s.Emit(bg, ev) // two queued
		s.Emit(bg, ev) // the queue is full: refused
		s.Emit(bg, Event{Action: "not an action", Outcome: Failure})
		ctx, cancel := context.WithTimeout(bg, 2*time.Second)
		defer cancel()
		rep, err := s.Shutdown(ctx)
		if err != nil {
			t.Fatal(err)
		}
		s.Emit(bg, ev) // after the writer stopped

		lost := lostRecords(sk)
		if len(lost) != 1 {
			t.Fatalf("%d records-lost records, want 1", len(lost))
		}
		r := lost[0]
		want := map[string]uint64{
			"dropped_at_stop": 3, "dropped_queue_full": 1, "dropped_build_refused": 1, "dropped_batch_failed": 1, "dropped_total": 6,
		}
		for k, v := range want {
			if got := detail(t, r, k); got != v {
				t.Errorf("%s = %d, want %d", k, got, v)
			}
		}
		var sum uint64
		for _, k := range []string{"dropped_at_stop", "dropped_queue_full", "dropped_build_refused", "dropped_batch_failed"} {
			sum += detail(t, r, k)
		}
		if total := detail(t, r, "dropped_total"); total != sum {
			t.Errorf("dropped_total = %d, the parts add up to %d", total, sum)
		}
		if len(r.Details) != len(want) {
			t.Errorf("record carries %v, want exactly the %d count fields", r.Details, len(want))
		}
		if rep.Dropped != 3 || rep.DroppedTotal != 6 {
			t.Errorf("report = %+v, want Dropped 3 and DroppedTotal 6", rep)
		}
		if got := s.PostStopEmits(); got != 1 {
			t.Errorf("PostStopEmits = %d, want 1", got)
		}
		if d := s.ctr.dropped.Load(); d != 7 {
			t.Errorf("audit_dropped_total = %d, want 7 (the six and the emit after the stop)", d)
		}
		if again, _ := s.Shutdown(context.Background()); again.DroppedTotal != 6 {
			t.Errorf("a second report's DroppedTotal = %d, want 6: the post-stop emit is no part of it", again.DroppedTotal)
		}
	})
}

// TestAudit_AbandonCancelsTheRecordInFlight (F4-08 review): a Stop with no
// deadline that is cancelled while the records-lost write is running (the
// drain's bound is drainBudget away, so nothing else would end it for 5 s)
// ends that write's context: the write returns Canceled at the cancel, not
// DeadlineExceeded at the end of its slice.
func TestAudit_AbandonCancelsTheRecordInFlight(t *testing.T) {
	e := newEnv(t)
	synctest.Test(t, func(t *testing.T) {
		sk := &budgetSink{err: errors.New("the Batcave is flooded"), lossWait: true}
		s := budgetStore(t, e, &capLog{}, sk)
		if err := s.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		held(s, 2)
		synctest.Wait()
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		start := time.Now()
		got := make(chan error, 1)
		go func() {
			_, err := s.Shutdown(ctx)
			got <- err
		}()
		synctest.Wait() // the batches failed, the record's write is waiting on its context
		if sk.calls.Load() < 2 {
			t.Fatalf("%d sink calls: the records-lost write has not started", sk.calls.Load())
		}
		time.Sleep(300 * time.Millisecond)
		cancel()
		if err := <-got; !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown = %v, want the cancellation", err)
		}
		if !errors.Is(sk.lossErr, context.Canceled) {
			t.Errorf("the record's write ended with %v, want context.Canceled from Shutdown's abandon", sk.lossErr)
		}
		if at := sk.lossAt.Sub(start); at != 300*time.Millisecond {
			t.Errorf("the record's write ended %v after the stop began, want at the cancel (300ms)", at)
		}
	})
}

// TestAudit_LossRecordContextNeverOutlivesItsSlice (F4-08 review): whatever
// the bound's end, the record's context ends within loss of the write
// starting, so a drain that finished early does not leave the write live until
// a bound that is seconds away.
func TestAudit_LossRecordContextNeverOutlivesItsSlice(t *testing.T) {
	e := newEnv(t)
	synctest.Test(t, func(t *testing.T) {
		sk := &budgetSink{}
		s := budgetStore(t, e, &capLog{}, sk)
		w := &writer{s: s}
		start := time.Now()
		w.reportLoss(start.Add(time.Hour), lossRecordBudget)
		if sk.lossDeadline.IsZero() {
			t.Fatal("the record's context had no deadline")
		}
		if got := sk.lossDeadline.Sub(start); got != lossRecordBudget {
			t.Errorf("the record's deadline is %v after the write began, want its slice, %v", got, lossRecordBudget)
		}
		// And a bound nearer than the slice wins.
		sk.lossDeadline = time.Time{}
		w.reportLoss(time.Now().Add(100*time.Millisecond), lossRecordBudget)
		if got := sk.lossDeadline.Sub(time.Now()); got != 100*time.Millisecond {
			t.Errorf("a nearer bound: deadline %v away, want 100ms", got)
		}
	})
}

// postStopEmitsDue is the date after which an audit Emit that arrives once the
// writer has stopped must reach a durable record (todo.d fragment
// AUDIT-POST-STOP-EMITS-DURABLE): either the writer stops last, so the event
// is written, or a final persisted count of such emits is written before the
// storage closes. The repo has no other date-gated test to copy, so this is
// the plain shape: a fixed instant and a comparison with the clock.
var postStopEmitsDue = time.Date(2026, time.December, 12, 0, 0, 0, 0, time.UTC)

// TestAudit_PostStopEmitsDurableByTheirDueDate: today an Emit after the writer
// stopped is counted (PostStopEmits, audit_dropped_total) and logged by the
// kernel's stop, and reaches no record. Before postStopEmitsDue that passes
// with a log naming the fragment; on or after it, it fails until a durable
// record exists: the event itself, or a records-lost style record carrying a
// post-stop count (a dropped_after_stop field). When the work lands, replace
// this with a cell that asserts the chosen design.
func TestAudit_PostStopEmitsDurableByTheirDueDate(t *testing.T) {
	ctx := context.Background()
	e := newEnv(t)
	s := newStoreOn(t, e, Options{}, Deps{})
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	if _, err := s.Shutdown(ctx); err != nil {
		t.Fatal(err)
	}
	s.Emit(ctx, Event{Action: "core.auth.login", Outcome: Failure, Actor: bruce(), Target: entity.Ref{Module: "core", Kind: "user", ID: "oracle"}})
	if got := s.PostStopEmits(); got != 1 {
		t.Fatalf("PostStopEmits = %d, want 1: the emit after the stop must at least be counted", got)
	}
	durable := false
	for _, r := range all(t, newStoreOn(t, e, Options{}, Deps{}), Filter{}) {
		if r.Action == "core.auth.login" {
			durable = true // the event was written
		}
		if _, ok := r.Details["dropped_after_stop"]; ok {
			durable = true // a final count was written
		}
	}
	if durable {
		return
	}
	if !time.Now().Before(postStopEmitsDue) {
		t.Fatalf("an audit Emit after the writer stopped still reaches no durable record, and %s has passed: "+
			"AUDIT-POST-STOP-EMITS-DURABLE (todo.d) is due", postStopEmitsDue.Format("2006-01-02"))
	}
	t.Logf("post-stop audit emits are counted and logged but not persisted; AUDIT-POST-STOP-EMITS-DURABLE (todo.d) is due %s",
		postStopEmitsDue.Format("2006-01-02"))
}

// TestAudit_StopWithNoDeadlineEndsAtTheDrainBudget: a Stop whose context has
// no deadline (and no cancel) bounds the drain by drainBudget from its start,
// less the slice kept for the records-lost record, so a store that never
// answers costs the caller 4.5 s, not forever, and the loss is recorded. The
// cut timer does not exist in this shape, so the batches' own bound is all
// there is.
func TestAudit_StopWithNoDeadlineEndsAtTheDrainBudget(t *testing.T) {
	e := newEnv(t)
	synctest.Test(t, func(t *testing.T) {
		sk := &budgetSink{delay: time.Hour, lossFast: true}
		s := budgetStore(t, e, &capLog{}, sk)
		if err := s.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		held(s, 3)
		synctest.Wait()
		start := time.Now()
		rep, err := s.Shutdown(context.Background())
		if err != nil {
			t.Fatal(err)
		}
		if took, want := time.Since(start), drainBudget-lossRecordBudget; took != want {
			t.Errorf("Shutdown took %v, want %v: drainBudget less the loss slice", took, want)
		}
		if rep.Dropped != 3 || !rep.Settled {
			t.Errorf("report = %+v, want 3 dropped and settled", rep)
		}
		if n := len(lostRecords(sk)); n != 1 {
			t.Errorf("%d records-lost records, want 1", n)
		}
	})
}

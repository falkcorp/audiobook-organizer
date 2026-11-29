// file: core/audit/async_budget_test.go
// version: 0.1.0
// guid: 5d0e7b3a-91c4-4f68-a2b7-3e18c6f4d902
// last-edited: 2026-11-28

package audit

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"path/filepath"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/entity"
)

// capLog is a slog handler that keeps every record, for the tests that assert
// what the writer logged at stop.
type capLog struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (c *capLog) Enabled(context.Context, slog.Level) bool { return true }
func (c *capLog) WithAttrs([]slog.Attr) slog.Handler       { return c }
func (c *capLog) WithGroup(string) slog.Handler            { return c }
func (c *capLog) Handle(_ context.Context, r slog.Record) error {
	c.mu.Lock()
	defer c.mu.Unlock()
	c.recs = append(c.recs, r.Clone())
	return nil
}

// find returns the first record at level whose message is msg, with its
// attributes by key.
func (c *capLog) find(level slog.Level, msg string) (map[string]any, bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, r := range c.recs {
		if r.Level != level || r.Message != msg {
			continue
		}
		attrs := map[string]any{}
		r.Attrs(func(a slog.Attr) bool { attrs[a.Key] = a.Value.Any(); return true })
		return attrs, true
	}
	return nil, false
}

// budgetSink is a sink whose writes cost time or never finish, so a test can
// give the shutdown drain more work than its grant. Every write that is not
// the records-lost record waits delay (cooperatively: it returns the context's
// error when the context ends first), blocks on deaf (ignoring the context,
// the sink that cannot be told to stop), or fails with err at once. With
// lossFast the records-lost record skips all three: a store that is slow for
// the backlog and fine for one small record.
type budgetSink struct {
	mem      memSink
	delay    time.Duration
	deaf     chan struct{}
	err      error
	lossFast bool
	calls    atomic.Int32 // write calls started, whatever became of them
	// failFirst makes the first n write calls fail at once, then the sink
	// behaves as configured otherwise: a batch lost while the writer runs.
	failFirst int
	// lossWait makes the records-lost write wait for its context to end and
	// return its error; lossErr and lossAt are what it saw and when, and
	// lossDeadline the deadline its context carried (zero if none). They are
	// written by the writer goroutine and read after it has exited.
	lossWait     bool
	lossErr      error
	lossAt       time.Time
	lossDeadline time.Time
	lossStart    time.Time // when the records-lost write began
}

func (b *budgetSink) write(ctx context.Context, recs []Record) error {
	n := b.calls.Add(1)
	if len(recs) == 1 && recs[0].Action == actionRecordsLost {
		b.lossStart = time.Now()
		if dl, ok := ctx.Deadline(); ok {
			b.lossDeadline = dl
		}
		if b.lossWait {
			<-ctx.Done()
			b.lossErr, b.lossAt = ctx.Err(), time.Now()
			return ctx.Err()
		}
	}
	if b.failFirst > 0 && int(n) <= b.failFirst {
		return errors.New("the Batcave is flooded")
	}
	if b.lossFast && len(recs) == 1 && recs[0].Action == actionRecordsLost {
		return b.mem.write(ctx, recs)
	}
	if b.err != nil {
		return b.err
	}
	if b.deaf != nil {
		<-b.deaf
		return errors.New("the Batcave is flooded")
	}
	if b.delay > 0 {
		t := time.NewTimer(b.delay)
		defer t.Stop()
		select {
		case <-t.C:
		case <-ctx.Done():
			return ctx.Err()
		}
	}
	return b.mem.write(ctx, recs)
}

// held emits n denials from n distinct addresses. The coalescing window keeps
// each one as an open fold until the stop finishes it, so the backlog the
// drain meets is exactly n records, one batch each at BatchMax 1.
func held(s *Store, n int) {
	for i := range n {
		e := denial("POST /api/core/v1/roles/{id}")
		e.Actor.ClientAddr = fmt.Sprintf("192.0.2.%d", i+1)
		s.Emit(context.Background(), e)
	}
}

// budgetStore is a store over sk that logs into cl.
func budgetStore(t *testing.T, e *env, cl *capLog, sk sink) *Store {
	t.Helper()
	d := e.deps()
	d.Log = slog.New(cl)
	s, err := newStore(Options{BatchMax: 1}, d)
	if err != nil {
		t.Fatal(err)
	}
	s.sink = sk
	return s
}

// lostRecords is the records-lost records the sink holds.
func lostRecords(sk *budgetSink) []Record {
	var out []Record
	for _, r := range sk.mem.records() {
		if r.Action == actionRecordsLost {
			out = append(out, r)
		}
	}
	return out
}

// TestAudit_StopDrainsABacklogBeyondTheOldCaps (F4-08 audit stop budget): a
// backlog that needs 8 s to write, more than the kernel's old 3 s slice and
// than the writer's own 5 s drainBudget, drains whole when Stop's context has
// the time. Every record is written, none dropped, no records-lost record is
// left. Fake clock: the 8 s cost nothing.
func TestAudit_StopDrainsABacklogBeyondTheOldCaps(t *testing.T) {
	e := newEnv(t)
	synctest.Test(t, func(t *testing.T) {
		sk := &budgetSink{delay: time.Second}
		cl := &capLog{}
		s := budgetStore(t, e, cl, sk)
		if err := s.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		held(s, 8)
		synctest.Wait()
		ctx, cancel := context.WithTimeout(context.Background(), 20*time.Second)
		defer cancel()
		start := time.Now()
		rep, err := s.Shutdown(ctx)
		took := time.Since(start)
		if err != nil {
			t.Fatalf("Shutdown = %v, want nil: the grant covered the backlog", err)
		}
		if rep.Dropped != 0 || !rep.Settled {
			t.Errorf("report = %+v, want nothing dropped and settled", rep)
		}
		if got := len(sk.mem.records()); got != 8 {
			t.Errorf("the sink holds %d records, want all 8", got)
		}
		if took <= drainBudget {
			t.Errorf("the drain took %v, want more than the writer's old %v cap (the backlog costs 8 s)", took, drainBudget)
		}
		if n := len(lostRecords(sk)); n != 0 {
			t.Errorf("%d records-lost record(s) for a drain that lost nothing", n)
		}
		if _, ok := cl.find(slog.LevelError, "audit: records dropped at shutdown"); ok {
			t.Error("an ERROR was logged for a drain that lost nothing")
		}
	})
}

// TestAudit_StopOutOfBudgetDropsExactlyAndStaysInsideTheGrant: a store slower
// than the grant. Shutdown returns by Stop's deadline, the report's Dropped is
// exactly what was not written, the ERROR names that count and the total, and
// one records-lost record (written inside the slice the drain kept for it)
// carries both.
func TestAudit_StopOutOfBudgetDropsExactlyAndStaysInsideTheGrant(t *testing.T) {
	e := newEnv(t)
	synctest.Test(t, func(t *testing.T) {
		sk := &budgetSink{delay: time.Second, lossFast: true}
		cl := &capLog{}
		s := budgetStore(t, e, cl, sk)
		if err := s.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		held(s, 8)
		synctest.Wait()
		const grant = 3 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), grant)
		defer cancel()
		start := time.Now()
		rep, err := s.Shutdown(ctx)
		took := time.Since(start)
		if err != nil {
			t.Fatalf("Shutdown = %v: the writer exited inside the grant, so nothing was abandoned", err)
		}
		if took > grant {
			t.Errorf("Shutdown took %v, past its %v grant", took, grant)
		}
		// Batches end at grant - 500 ms = 2.5 s: two written (1 s each), the
		// third cut mid-write (lost), the other five never started.
		written := len(sk.mem.records()) - len(lostRecords(sk))
		if written != 2 {
			t.Fatalf("%d backlog records written, want 2", written)
		}
		if rep.Dropped != 6 || !rep.Settled {
			t.Errorf("report = %+v, want Dropped 6 (8 held, 2 written) and settled", rep)
		}
		attrs, ok := cl.find(slog.LevelError, "audit: records dropped at shutdown")
		if !ok {
			t.Fatal("no ERROR line for the records the stop dropped")
		}
		if fmt.Sprint(attrs["dropped_at_stop"]) != "6" || fmt.Sprint(attrs["dropped_total"]) != "6" {
			t.Errorf("ERROR attrs = %v, want dropped_at_stop 6 and dropped_total 6", attrs)
		}
		lost := lostRecords(sk)
		if len(lost) != 1 {
			t.Fatalf("%d records-lost records, want 1", len(lost))
		}
		if lost[0].Outcome != Error || fmt.Sprint(lost[0].Details["dropped_at_stop"]) != "6" || fmt.Sprint(lost[0].Details["dropped_total"]) != "6" {
			t.Errorf("records-lost record = %+v, want outcome error and counts 6 and 6", lost[0])
		}
	})
}

// TestAudit_StopWhenTheStoreStallsOrFailsEverything: no write finishes (a
// stalled store) or every write fails at once. The records-lost record fails
// for the same reason, and must mask nothing: Shutdown still returns inside
// Stop's deadline plus StopExitWait, Dropped is exact, the ERROR carries the
// count, the record's own failure is logged, and nothing panics. When the
// record cannot be written the ERROR is the only trace.
func TestAudit_StopWhenTheStoreStallsOrFailsEverything(t *testing.T) {
	e := newEnv(t)
	for _, tc := range []struct {
		name string
		sk   func() *budgetSink
	}{
		{"stalled", func() *budgetSink { return &budgetSink{delay: time.Hour} }},
		{"failing", func() *budgetSink { return &budgetSink{err: errors.New("the Batcave is flooded")} }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				sk := tc.sk()
				cl := &capLog{}
				s := budgetStore(t, e, cl, sk)
				if err := s.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				held(s, 8)
				synctest.Wait()
				const grant = 3 * time.Second
				ctx, cancel := context.WithTimeout(context.Background(), grant)
				defer cancel()
				start := time.Now()
				rep, err := s.Shutdown(ctx)
				took := time.Since(start)
				if err != nil && !errors.Is(err, context.DeadlineExceeded) {
					t.Fatalf("Shutdown = %v, want nil or the context's deadline error", err)
				}
				if took > grant+StopExitWait {
					t.Errorf("Shutdown took %v, past the %v grant plus the %v exit wait", took, grant, StopExitWait)
				}
				if rep.Dropped != 8 || !rep.Settled {
					t.Errorf("report = %+v, want all 8 dropped and settled", rep)
				}
				if attrs, ok := cl.find(slog.LevelError, "audit: records dropped at shutdown"); !ok || fmt.Sprint(attrs["dropped_at_stop"]) != "8" {
					t.Errorf("ERROR for the stop = %v (found %v), want dropped_at_stop 8", attrs, ok)
				}
				if _, ok := cl.find(slog.LevelError, "audit: the records-lost record could not be written"); !ok {
					t.Error("the records-lost record's own failure was not logged")
				}
				if n := len(sk.mem.records()); n != 0 {
					t.Errorf("the sink holds %d records, want none", n)
				}
			})
		})
	}
}

// TestAudit_StopOfAWriterStuckInADeafSink: a sink that ignores its context
// holds the writer in a write that never returns. Shutdown still gives up at
// Stop's deadline, waits StopExitWait for the writer (the only extra time it
// can cost), returns the context's error with a report that says it has not
// settled, and logs that at ERROR. StopExitWait is bounded: it covers the loss
// slice and stays under a second.
func TestAudit_StopOfAWriterStuckInADeafSink(t *testing.T) {
	if StopExitWait < lossRecordBudget || StopExitWait > time.Second {
		t.Fatalf("StopExitWait = %v, want at least lossRecordBudget (%v) and at most 1 s", StopExitWait, lossRecordBudget)
	}
	e := newEnv(t)
	synctest.Test(t, func(t *testing.T) {
		sk := &budgetSink{deaf: make(chan struct{})}
		cl := &capLog{}
		s := budgetStore(t, e, cl, sk)
		if err := s.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		held(s, 4)
		synctest.Wait()
		const grant = 3 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), grant)
		defer cancel()
		start := time.Now()
		rep, err := s.Shutdown(ctx)
		took := time.Since(start)
		if !errors.Is(err, context.DeadlineExceeded) {
			t.Fatalf("Shutdown = %v, want the context's deadline error", err)
		}
		if took != grant+StopExitWait {
			t.Errorf("Shutdown took %v, want exactly the grant %v plus StopExitWait %v", took, grant, StopExitWait)
		}
		if rep.Settled {
			t.Errorf("report = %+v: the writer is stuck, it cannot have settled", rep)
		}
		if _, ok := cl.find(slog.LevelError, "audit: the writer had not exited when its stop was abandoned; records it holds are lost"); !ok {
			t.Error("no ERROR line for the unsettled stop")
		}
		stuck := sk.calls.Load()
		close(sk.deaf) // let the writer finish, so the bubble can end
		<-s.done
		if got := sk.calls.Load(); got != stuck {
			t.Errorf("the writer started %d write(s) after Shutdown gave up on it", got-stuck)
		}
	})
}

// TestAudit_AbandonedStopStartsNoWriteWhenTheWriterWakes (F4-08 review): a
// writer stuck in a sink that ignores its context, whose Stop gave up on it,
// must not start the records-lost write when the sink finally returns. The
// caller has moved on to closing the storage, and a write begun then is a
// use-after-close. Two shapes: a Stop context whose deadline passed, and one
// that was cancelled with no deadline at all, where only the abandoned flag
// stands between the woken writer and a record written at the drain's own
// 5 s fallback bound.
func TestAudit_AbandonedStopStartsNoWriteWhenTheWriterWakes(t *testing.T) {
	for _, tc := range []struct {
		name        string
		cancelAfter time.Duration // zero: the context carries its own deadline
		timeout     time.Duration
	}{
		{"deadline passed", 0, 3 * time.Second},
		{"cancelled, no deadline", time.Second, 0},
	} {
		t.Run(tc.name, func(t *testing.T) {
			e := newEnv(t)
			synctest.Test(t, func(t *testing.T) {
				sk := &budgetSink{deaf: make(chan struct{})}
				cl := &capLog{}
				s := budgetStore(t, e, cl, sk)
				if err := s.Start(context.Background()); err != nil {
					t.Fatal(err)
				}
				held(s, 4)
				synctest.Wait()
				var (
					ctx    context.Context
					cancel context.CancelFunc
				)
				if tc.timeout > 0 {
					ctx, cancel = context.WithTimeout(context.Background(), tc.timeout)
				} else {
					ctx, cancel = context.WithCancel(context.Background())
				}
				defer cancel()
				// The writer is already inside the deaf sink when the stop is
				// abandoned: only then is there a write to wake up from.
				type result struct {
					rep StopReport
					err error
				}
				got := make(chan result, 1)
				go func() {
					rep, err := s.Shutdown(ctx)
					got <- result{rep, err}
				}()
				synctest.Wait()
				if tc.cancelAfter > 0 {
					time.Sleep(tc.cancelAfter)
					cancel()
				}
				r := <-got
				rep, err := r.rep, r.err
				if err == nil || rep.Settled {
					t.Fatalf("Shutdown = %+v, %v: want an abandoned, unsettled stop", rep, err)
				}
				stuck := sk.calls.Load()
				if stuck != 1 {
					t.Fatalf("%d sink calls while the writer was stuck, want the one it is blocked in", stuck)
				}
				close(sk.deaf)
				<-s.done
				if got := sk.calls.Load(); got != stuck {
					t.Errorf("a woken writer started %d more sink write(s) after Shutdown returned unsettled", got-stuck)
				}
				if n := len(lostRecords(sk)); n != 0 {
					t.Errorf("%d records-lost record(s) were written after the stop was abandoned", n)
				}
				if _, ok := cl.find(slog.LevelError, "audit: records dropped at shutdown"); !ok {
					t.Error("the loss left no ERROR line")
				}
			})
		})
	}
}

// TestAudit_ReportLossStartsNoWritePastItsBound: reportLoss, handed a bound that
// has already passed, writes nothing even when no abandon was recorded (the
// window between the writer's check and Shutdown's flag): the record's context
// is the bound's instant, not a duration counted from now.
func TestAudit_ReportLossStartsNoWritePastItsBound(t *testing.T) {
	e := newEnv(t)
	sk := &budgetSink{}
	cl := &capLog{}
	s := budgetStore(t, e, cl, sk)
	w := &writer{s: s}
	w.reportLoss(time.Now().Add(-time.Second), lossRecordBudget)
	if n := sk.calls.Load(); n != 0 {
		t.Errorf("reportLoss started %d write(s) after its bound", n)
	}
	if _, ok := cl.find(slog.LevelError, "audit: records dropped at shutdown"); !ok {
		t.Error("no ERROR line")
	}
	// And inside its bound it does write, under a context that ends there.
	w.reportLoss(time.Now().Add(time.Minute), lossRecordBudget)
	if n := len(lostRecords(sk)); n != 1 {
		t.Errorf("%d records-lost record(s) inside the bound, want 1", n)
	}
}

// TestAudit_StopDroppedCountsOnlyTheStop: a record refused for a full queue
// while the store ran is in audit_dropped_total, and so in the records-lost
// record's dropped_total, but not in the report's Dropped nor in the record's
// dropped_at_stop, which are the stop's own loss.
func TestAudit_StopDroppedCountsOnlyTheStop(t *testing.T) {
	e := newEnv(t)
	synctest.Test(t, func(t *testing.T) {
		sk := &budgetSink{delay: time.Hour, lossFast: true}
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
		ev := Event{Action: "core.auth.login", Outcome: Failure, Actor: bruce(), Target: entity.Ref{Module: "core", Kind: "user", ID: "oracle"}}
		s.Emit(context.Background(), ev)
		synctest.Wait() // the writer is inside the stalled write of the first
		for range 3 {
			s.Emit(context.Background(), ev) // two fill the queue, the third is refused
		}
		if d := s.ctr.dropped.Load(); d != 1 {
			t.Fatalf("queue-full drops while running = %d, want 1", d)
		}
		ctx, cancel := context.WithTimeout(context.Background(), 2*time.Second)
		defer cancel()
		rep, err := s.Shutdown(ctx)
		if err != nil {
			t.Fatal(err)
		}
		// The stalled batch (1) and the two queued records (2): the stop's.
		if rep.Dropped != 3 || rep.DroppedTotal != 4 {
			t.Errorf("report = %+v, want Dropped 3 (the stop's) and DroppedTotal 4 (with the queue-full drop)", rep)
		}
		lost := lostRecords(sk)
		if len(lost) != 1 {
			t.Fatalf("%d records-lost records, want 1", len(lost))
		}
		if got := fmt.Sprint(lost[0].Details["dropped_at_stop"]); got != "3" {
			t.Errorf("record dropped_at_stop = %s, want 3", got)
		}
		if got := fmt.Sprint(lost[0].Details["dropped_total"]); got != "4" {
			t.Errorf("record dropped_total = %s, want 4", got)
		}
	})
}

// failingBacklog fails every write but the records-lost record, which goes to
// the real sink under it.
type failingBacklog struct{ real sink }

func (f failingBacklog) write(ctx context.Context, recs []Record) error {
	if len(recs) == 1 && recs[0].Action == actionRecordsLost {
		return f.real.write(ctx, recs)
	}
	return errors.New("the Batcave is flooded")
}

// TestAudit_RecordsLostSurvivesARestart: over the real store (Pebble) the
// records-lost record is committed with Sync, so it is in the log after a
// crash: the filesystem is cloned the way a power cut leaves it (unsynced
// data gone) and a store booted over the clone finds the record with every
// count, dropped_total their sum. A record written NoSync would be lost here.
func TestAudit_RecordsLostSurvivesARestart(t *testing.T) {
	ctx := context.Background()
	fs := vfs.NewCrashableMem()
	path := filepath.Join(t.TempDir(), "main.pebble")
	e := bootEnv(t, fs, path, 4)
	s := newStoreOn(t, e, Options{BatchMax: 4}, Deps{})
	s.sink = failingBacklog{real: s.sink}
	if err := s.Start(ctx); err != nil {
		t.Fatal(err)
	}
	for i := range 10 {
		ev := denial("POST /api/core/v1/roles/{id}")
		ev.Actor.ClientAddr = fmt.Sprintf("192.0.2.%d", i+1)
		s.Emit(ctx, ev)
	}
	short, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	rep, err := s.Shutdown(short)
	if err != nil {
		t.Fatal(err)
	}
	if rep.Dropped != 10 {
		t.Fatalf("Dropped = %d, want 10", rep.Dropped)
	}
	clone := fs.CrashClone(vfs.CrashCloneCfg{})
	e2 := bootEnv(t, clone, path, 4)
	next := newStoreOn(t, e2, Options{}, Deps{})
	got := all(t, next, Filter{ActionPrefix: actionRecordsLost})
	if len(got) != 1 {
		t.Fatalf("a store booted over the crashed filesystem finds %d records-lost records, want 1", len(got))
	}
	d := got[0].Details
	if got[0].Outcome != Error || fmt.Sprint(d["dropped_at_stop"]) != "10" || fmt.Sprint(d["dropped_total"]) != "10" {
		t.Errorf("record = %+v, want outcome error, dropped_at_stop 10 and dropped_total 10", got[0])
	}
}

// TestAudit_DrainBound pins drainBoundOf, the one computation of the drain's
// bound: the Stop deadline when there is one, drainBudget when there is not, a
// loss slice of at most lossRecordBudget and a quarter of the bound, none when
// the bound has passed.
func TestAudit_DrainBound(t *testing.T) {
	now := time.Unix(1_000_000, 0)
	for _, tc := range []struct {
		name     string
		stopBy   time.Time
		wantEnd  time.Time
		wantLoss time.Duration
	}{
		{"long grant", now.Add(20 * time.Second), now.Add(20*time.Second - lossRecordBudget), lossRecordBudget},
		{"short grant", now.Add(time.Second), now.Add(750 * time.Millisecond), 250 * time.Millisecond},
		{"passed", now.Add(-time.Second), now.Add(-time.Second), 0},
		{"no deadline", time.Time{}, now.Add(drainBudget - lossRecordBudget), lossRecordBudget},
	} {
		end, loss := drainBoundOf(tc.stopBy, now)
		if !end.Equal(tc.wantEnd) || loss != tc.wantLoss {
			t.Errorf("%s: drainBoundOf = (%v, %v), want (%v, %v)", tc.name, end.Sub(now), loss, tc.wantEnd.Sub(now), tc.wantLoss)
		}
	}
}

// TestAudit_LossSliceIsFixedAtTheStopNotAtTheDrain: a write is in flight when
// the stop comes (a store that never answers), so the drain only starts when
// the cut timer ends that write, at the batches' bound, 500 ms before the
// 20 s grant. The records-lost record must then get the slice the stop kept
// for it, the full 500 ms to the grant's deadline. Computing the bound again
// when the drain starts sees only those 500 ms left and keeps a quarter of
// them, 125 ms: the record's context would start at the same instant but end
// at 19.625 s. Fake clock.
func TestAudit_LossSliceIsFixedAtTheStopNotAtTheDrain(t *testing.T) {
	e := newEnv(t)
	synctest.Test(t, func(t *testing.T) {
		sk := &budgetSink{delay: time.Hour, lossWait: true}
		s := budgetStore(t, e, &capLog{}, sk)
		if err := s.Start(context.Background()); err != nil {
			t.Fatal(err)
		}
		// A failure is not folded: BatchMax 1 sends it to the sink at once, and
		// the writer sits in that write when the stop comes.
		s.Emit(context.Background(), Event{Action: "core.auth.login", Outcome: Failure, Actor: bruce(), Target: entity.Ref{Module: "core", Kind: "user", ID: "oracle"}})
		synctest.Wait()
		if got := sk.calls.Load(); got != 1 {
			t.Fatalf("%d sink calls before the stop, want the one write in flight", got)
		}
		const grant = 20 * time.Second
		ctx, cancel := context.WithTimeout(context.Background(), grant)
		defer cancel()
		start := time.Now()
		rep, err := s.Shutdown(ctx)
		if err != nil && !errors.Is(err, context.DeadlineExceeded) && !errors.Is(err, context.Canceled) {
			t.Fatalf("Shutdown = %v", err)
		}
		if rep.Dropped != 1 {
			t.Errorf("report = %+v, want the one in-flight record dropped", rep)
		}
		if sk.lossStart.IsZero() {
			t.Fatal("the records-lost record was never written")
		}
		if got, want := sk.lossStart.Sub(start), grant-lossRecordBudget; got != want {
			t.Errorf("the records-lost write began %v after the stop, want %v: the cut at the batches' bound", got, want)
		}
		if got := sk.lossDeadline.Sub(sk.lossStart); got != lossRecordBudget {
			t.Errorf("the records-lost slice is %v, want the %v the stop kept for it", got, lossRecordBudget)
		}
		if got := sk.lossDeadline.Sub(start); got != grant {
			t.Errorf("the records-lost record's deadline is %v after the stop, want the grant's %v", got, grant)
		}
	})
}

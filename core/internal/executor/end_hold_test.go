// file: core/internal/executor/end_hold_test.go
// version: 0.1.0
// guid: 4c8e0b25-71d9-4a36-b5f2-9e1a6d3c7084
// last-edited: 2026-11-28

package executor

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sync"
	"sync/atomic"
	"syscall"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// faultRuns refuses the terminal transition of every run of failKind with err
// while on is set: a store whose disk fails, without a test double inside the
// storage engine. Every other method is the embedded store's.
type faultRuns struct {
	tasks.RunStore
	failKind tasks.Kind
	on       atomic.Bool
	err      atomic.Pointer[error]
}

func (f *faultRuns) Transition(ctx context.Context, b *storage.Batch, id tasks.RunID, want tasks.Expect, next tasks.RunRecord) error {
	if f.on.Load() && next.Kind == f.failKind && next.State.Terminal() {
		if e := f.err.Load(); e != nil {
			return *e
		}
	}
	return f.RunStore.Transition(ctx, b, id, want, next)
}

func (f *faultRuns) fail(err error) { f.err.Store(&err); f.on.Store(true) }
func (f *faultRuns) heal()          { f.on.Store(false) }

// errLines is a slog handler that keeps the ERROR records.
type errLines struct {
	mu   sync.Mutex
	recs []slog.Record
}

func (l *errLines) Enabled(_ context.Context, lv slog.Level) bool { return lv >= slog.LevelError }
func (l *errLines) Handle(_ context.Context, r slog.Record) error {
	l.mu.Lock()
	l.recs = append(l.recs, r)
	l.mu.Unlock()
	return nil
}
func (l *errLines) WithAttrs([]slog.Attr) slog.Handler { return l }
func (l *errLines) WithGroup(string) slog.Handler      { return l }

// naming counts the ERROR records that carry run id as any attribute value.
func (l *errLines) naming(id tasks.RunID) int {
	l.mu.Lock()
	defer l.mu.Unlock()
	n := 0
	for _, r := range l.recs {
		found := false
		r.Attrs(func(a slog.Attr) bool {
			if a.Value.String() == string(id) {
				found = true
			}
			return !found
		})
		if found {
			n++
		}
	}
	return n
}

func (l *errLines) count() int {
	l.mu.Lock()
	defer l.mu.Unlock()
	return len(l.recs)
}

// holdRig is an executor whose run store can be made to refuse the end of
// kind gotham.vigil, a Task that succeeds at once.
type holdRig struct {
	*harness
	faults *faultRuns
	logs   *errLines
}

func newHoldRig(t *testing.T, extra []tasks.Definition, edit func(*Options)) *holdRig {
	t.Helper()
	r := &holdRig{logs: &errLines{}}
	vigil := taskDef("gotham.vigil", okBody)
	r.harness = newHarness(t, append([]tasks.Definition{vigil}, extra...), func(o *Options) {
		synctestConfig(o)
		o.Logger = slog.New(r.logs)
		o.NewBatch = o.Stores.Runs.(batchOpener).NewBatch
		r.faults = &faultRuns{RunStore: o.Stores.Runs, failKind: "gotham.vigil"}
		o.Stores.Runs = r.faults
		o.Principal = principal
		if edit != nil {
			edit(o)
		}
	})
	return r
}

// awaitHeld waits until the executor holds id's end.
func (r *holdRig) awaitHeld(id tasks.RunID) endIntent {
	r.t.Helper()
	for i := 0; i < 5000; i++ {
		if in, ok := r.e.heldEnd(id); ok {
			return in
		}
		time.Sleep(time.Millisecond)
	}
	rec := r.get(id)
	r.t.Fatalf("run %s is %s, and its end was never held", id, rec.State)
	return endIntent{}
}

var errDisk = fmt.Errorf("wal: %w", syscall.EIO)

// A run whose end storage refuses at every rung is held in memory and visible
// (F5-18 D-c, c5a with V1): the row still reads running, but an identical
// start is a new run and not a fold into it, the listing and Get name the
// fault class, and exactly one ERROR line carries the run id.
func TestHeldEnd_IsNotFoldedIntoAndIsVisible(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newHoldRig(t, nil, nil)
		r.faults.fail(errDisk)
		first := r.start("gotham.vigil", tasks.StartRequest{})
		r.awaitHeld(first)
		synctest.Wait()
		if rec := r.get(first); rec.State != tasks.StateRunning {
			t.Fatalf("stored row is %s, want running (the end was refused)", rec.State)
		}
		ref, err := r.x.Start(context.Background(), "gotham.vigil", tasks.StartRequest{Mode: tasks.ModeRequestLive})
		if err != nil {
			t.Fatal(err)
		}
		if ref.Existing || ref.ID == first {
			t.Fatalf("an identical start folded into the held run %s (existing %v)", first, ref.Existing)
		}
		if v := r.viewOf(first); v.EndHeld != "io" || v.State != tasks.StateRunning {
			t.Fatalf("view = %s, end_held %q, want running, io", v.State, v.EndHeld)
		}
		listed := false
		for v, err := range r.x.Runs(context.Background(), tasks.RunQuery{Limit: 50}) {
			if err != nil {
				t.Fatal(err)
			}
			if v.ID == first {
				listed = true
				if v.EndHeld != "io" {
					t.Fatalf("the listing shows end_held %q, want io", v.EndHeld)
				}
			}
		}
		if !listed {
			t.Fatal("the held run is not in the listing")
		}
		if n := r.logs.naming(first); n != 1 {
			t.Fatalf("%d ERROR lines carry the run id, want exactly 1", n)
		}
		r.faults.heal()
	})
}

// A held run is visible only to a caller who may already view its kind: no new
// route and no widening (the ruling's condition on the new field).
func TestHeldEnd_IsVisibleOnlyToWhoMayViewTheRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newHoldRig(t, nil, nil)
		r.faults.fail(errDisk)
		id := r.start("gotham.vigil", tasks.StartRequest{})
		r.awaitHeld(id)
		blind := asUser("barbara", "gotham:unrelated")
		if _, err := r.x.Get(blind, id); !errors.Is(err, tasks.ErrRunNotFound) {
			t.Fatalf("a caller without view got the held run: %v", err)
		}
		for v, err := range r.x.Runs(blind, tasks.RunQuery{Limit: 50}) {
			if err == nil && v.ID == id {
				t.Fatalf("a caller without view lists the held run (end_held %q)", v.EndHeld)
			}
		}
		if v, err := r.x.Get(asUser("lucius", scopeTasksView), id); err != nil || v.EndHeld != "io" {
			t.Fatalf("a caller who may view: %v, end_held %q, want io", err, v.EndHeld)
		}
		r.faults.heal()
	})
}

// A parent awaiting a held child is judged by its own watchdog (c5a, await):
// nothing relays the child's liveness, because the child is not advancing.
func TestHeldEnd_AwaitDoesNotRelayLiveness(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		got := make(chan error, 1)
		parent := taskDef("gotham.stakeout", func(rc *tasks.RC, _ noParams) (string, error) {
			ref, err := rc.Enqueue("gotham.vigil", noParams{})
			if err != nil {
				return "", err
			}
			_, err = rc.Await(ref)
			got <- err
			return "", err
		}, func(c *tasks.Common) {
			c.Effects = tasks.Writes(tasks.Res("gotham", "lab")) // disjoint from the child's write set
			c.ProgressTimeout = time.Minute
			c.Cancel = tasks.Cooperative(time.Second)
		}, withResume(tasks.ResumeDrop))
		r := newHoldRig(t, []tasks.Definition{parent}, func(o *Options) {
			o.Config = Config{DispatchTick: time.Second, WatchdogInterval: 30 * time.Second}
			o.Catalog = catalogWith(t, "gotham:run")
		})
		r.faults.fail(errDisk)
		pid := r.start("gotham.stakeout", tasks.StartRequest{})
		time.Sleep(5 * time.Minute) // limit 1m, pass every 30s
		synctest.Wait()
		if rec := r.get(pid); rec.State != tasks.StateCanceled || rec.Reason != reasonWatchdog {
			t.Fatalf("parent is %s/%q (%s), want canceled/watchdog: a held child must not keep it alive", rec.State, rec.Reason, rec.Error)
		}
		if err := <-got; !errors.Is(err, tasks.ErrCanceled) {
			t.Fatalf("Await returned %v, want the watchdog's cancel", err)
		}
		r.faults.heal()
	})
}

// Once storage accepts the end again, one dispatch pass commits it (c5b): the
// run ends failed (its success could not be stored with its result, so it ends
// with the decided minimal record) and is no longer held.
func TestHeldEnd_IsRetriedByTheDispatchPass(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newHoldRig(t, nil, nil)
		r.faults.fail(errDisk)
		id := r.start("gotham.vigil", tasks.StartRequest{})
		in := r.awaitHeld(id)
		r.faults.heal()
		time.Sleep(3 * time.Second) // a few dispatch ticks
		synctest.Wait()
		rec := r.get(id)
		if !rec.State.Terminal() {
			t.Fatalf("run is still %s after the store healed", rec.State)
		}
		if rec.Error != in.text {
			t.Fatalf("Error %q, want the held end's text %q", rec.Error, in.text)
		}
		if _, held := r.e.heldEnd(id); held {
			t.Fatal("the end is still held after it was stored")
		}
		if v := r.viewOf(id); v.EndHeld != "" {
			t.Fatalf("end_held %q on a run that ended", v.EndHeld)
		}
	})
}

// A cancel before the retry ends the held run canceled, with the held end's
// text (c5c), instead of leaving it to the next boot.
func TestHeldEnd_CancelEndsItCanceledWithTheHeldText(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newHoldRig(t, nil, nil)
		r.faults.fail(errDisk)
		id := r.start("gotham.vigil", tasks.StartRequest{})
		in := r.awaitHeld(id)
		r.faults.heal()
		if err := r.x.Cancel(context.Background(), id); err != nil {
			t.Fatal(err)
		}
		rec := r.get(id)
		if rec.State != tasks.StateCanceled || rec.Reason != reasonCancel {
			t.Fatalf("run is %s/%q, want canceled/cancel", rec.State, rec.Reason)
		}
		if rec.Error != in.text {
			t.Fatalf("Error %q, want the held end's text %q", rec.Error, in.text)
		}
		if _, held := r.e.heldEnd(id); held {
			t.Fatal("the end is still held after the cancel")
		}
	})
}

// The same visibility for a store that is read-only or full (ruling W1): the
// run is named by its fault class, with one ERROR line, whatever refused it.
// A size refusal at the last rung is held too and is not retried.
func TestHeldEnd_NamesTheFaultClass(t *testing.T) {
	for _, c := range []struct {
		name  string
		err   error
		class string
	}{
		{"read only", fmt.Errorf("commit: %w", storage.ErrReadOnly), "read_only"},
		{"no space", fmt.Errorf("wal: %w", syscall.ENOSPC), "no_space"},
		{"io", errDisk, "io"},
		{"too large", fmt.Errorf("batch: %w", storage.ErrBatchTooLarge), "too_large"},
	} {
		t.Run(c.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				r := newHoldRig(t, nil, nil)
				r.faults.fail(c.err)
				id := r.start("gotham.vigil", tasks.StartRequest{})
				r.awaitHeld(id)
				if v := r.viewOf(id); v.EndHeld != c.class {
					t.Fatalf("end_held %q, want %q", v.EndHeld, c.class)
				}
				if n := r.logs.naming(id); n != 1 {
					t.Fatalf("%d ERROR lines carry the run id, want 1", n)
				}
				r.faults.heal()
				time.Sleep(3 * time.Second)
				synctest.Wait()
				rec := r.get(id)
				if c.class == "too_large" {
					if rec.State.Terminal() {
						t.Fatalf("a size refusal was retried: run is %s", rec.State)
					}
				} else if !rec.State.Terminal() {
					t.Fatalf("run is %s after the store healed, want ended", rec.State)
				}
			})
		})
	}
}

// A run already held keeps its first intent and logs nothing more: a second
// refusal of the same run (an abandon or release after the finish) is not a
// second ERROR line, and does not replace the text the cancel will keep.
func TestHeldEnd_SecondHoldKeepsTheFirstAndLogsOnce(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		r := newHoldRig(t, nil, nil)
		r.faults.fail(errDisk)
		id := r.start("gotham.vigil", tasks.StartRequest{})
		first := r.awaitHeld(id)
		log := slog.New(r.logs)
		r.e.holdEnd(log, id, endIntent{state: tasks.StateFailed, class: "no_space", text: "a later refusal"})
		if in, _ := r.e.heldEnd(id); in.text != first.text || in.class != first.class {
			t.Fatalf("held intent = %q (%s), want the first %q (%s)", in.text, in.class, first.text, first.class)
		}
		if n := r.logs.naming(id); n != 1 {
			t.Fatalf("%d ERROR lines carry the run id after two holds, want 1", n)
		}
		r.faults.heal()
	})
}

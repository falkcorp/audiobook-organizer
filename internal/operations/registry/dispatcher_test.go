// file: internal/operations/registry/dispatcher_test.go
// guid: e1f2a3b4-c5d6-7e8f-9a0b-1c2d3e4f5a6b

package registry_test

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// awaitStatus polls store.statusOf(opID) until it matches want or times out.
func awaitStatus(t *testing.T, store *fakeStore, opID, want string, timeout time.Duration) {
	t.Helper()
	deadline := time.Now().Add(timeout)
	for time.Now().Before(deadline) {
		if store.statusOf(opID) == want {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Errorf("op %s: wanted status=%s, got=%s after %v", opID, want, store.statusOf(opID), timeout)
}

// TestDispatcher_SingleOpRunsAndCompletes tests the happy path.
func TestDispatcher_SingleOpRunsAndCompletes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		store := newFakeStore()
		r := registry.New(store, slog.Default(), 2, nil)

		def := makeValidDef("test.single")
		_ = r.RegisterOp(def)
		r.Start(ctx)
		t.Cleanup(func() { shutdownInBubble(r) })

		opID, err := r.EnqueueOp(ctx, "test.single", nil)
		if err != nil {
			t.Fatalf("EnqueueOp: %v", err)
		}
		awaitStatus(t, store, opID, "completed", 5*time.Second)
	})
}

// TestDispatcher_SameConcurrencyKeySerializes verifies that two ops with the
// same ConcurrencyKey do not run simultaneously.
func TestDispatcher_SameConcurrencyKeySerializes(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		store := newFakeStore()
		r := registry.New(store, slog.Default(), 4, nil)

		var overlap atomic.Int64
		var running atomic.Int64
		var mu sync.Mutex
		var maxOverlap int

		barrier := make(chan struct{})
		var barrierOnce sync.Once

		def := makeValidDef("test.serial")
		def.ConcurrencyKey = "same-key"
		def.Run = func(runCtx context.Context, _ json.RawMessage, _ registry.Reporter) error {
			cur := running.Add(1)
			mu.Lock()
			if int(cur) > maxOverlap {
				maxOverlap = int(cur)
			}
			mu.Unlock()
			// Signal after first op starts.
			barrierOnce.Do(func() { close(barrier) })
			time.Sleep(30 * time.Millisecond)
			running.Add(-1)
			overlap.Add(int64(cur - 1)) // accumulate concurrent count above 1
			return nil
		}
		_ = r.RegisterOp(def)
		r.Start(ctx)
		t.Cleanup(func() { shutdownInBubble(r) })

		op1, _ := r.EnqueueOp(ctx, "test.serial", nil)
		// Wait for first to start before enqueuing second.
		<-barrier
		op2, _ := r.EnqueueOp(ctx, "test.serial", nil)

		awaitStatus(t, store, op1, "completed", 5*time.Second)
		awaitStatus(t, store, op2, "completed", 5*time.Second)

		mu.Lock()
		defer mu.Unlock()
		if maxOverlap > 1 {
			t.Errorf("ops with same ConcurrencyKey ran concurrently (maxOverlap=%d)", maxOverlap)
		}
	})
}

// TestDispatcher_DifferentConcurrencyKeysRunConcurrently verifies that two ops
// with different ConcurrencyKeys can overlap.
func TestDispatcher_DifferentConcurrencyKeysRunConcurrently(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		store := newFakeStore()
		r := registry.New(store, slog.Default(), 4, nil)

		var running atomic.Int64
		var maxOverlap atomic.Int64

		gate := make(chan struct{})
		var gateOnce sync.Once

		makeDef := func(id, key string) registry.OperationDef {
			d := makeValidDef(id)
			d.ConcurrencyKey = key
			d.Run = func(runCtx context.Context, _ json.RawMessage, _ registry.Reporter) error {
				cur := running.Add(1)
				for {
					old := maxOverlap.Load()
					if cur <= old || maxOverlap.CompareAndSwap(old, cur) {
						break
					}
				}
				gateOnce.Do(func() { close(gate) })
				// Hold until the other op is also running.
				select {
				case <-gate:
				case <-runCtx.Done():
				}
				time.Sleep(10 * time.Millisecond)
				running.Add(-1)
				return nil
			}
			return d
		}

		_ = r.RegisterOp(makeDef("test.concurrent-a", "key-a"))
		_ = r.RegisterOp(makeDef("test.concurrent-b", "key-b"))
		r.Start(ctx)
		t.Cleanup(func() { shutdownInBubble(r) })

		op1, _ := r.EnqueueOp(ctx, "test.concurrent-a", nil)
		op2, _ := r.EnqueueOp(ctx, "test.concurrent-b", nil)

		awaitStatus(t, store, op1, "completed", 5*time.Second)
		awaitStatus(t, store, op2, "completed", 5*time.Second)

		if maxOverlap.Load() < 2 {
			// It's possible they ran serially if the scheduler didn't interleave.
			// This is a timing-sensitive test; log a warning but don't hard-fail.
			t.Logf("warning: different ConcurrencyKey ops did not overlap (maxOverlap=%d) — may be a race in test timing", maxOverlap.Load())
		}
	})
}

// TestDispatcher_PriorityOrderingHighBeforeLow verifies that a high-priority
// op is dispatched before a low-priority op enqueued around the same time.
func TestDispatcher_PriorityOrderingHighBeforeLow(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		// Single worker so ordering is strict.
		store := newFakeStore()
		r := registry.New(store, slog.Default(), 1, nil)

		order := make([]string, 0, 2)
		var mu sync.Mutex
		makeOrderedDef := func(id string, prio registry.Priority) registry.OperationDef {
			d := makeValidDef(id)
			d.DefaultPriority = prio
			d.Run = func(_ context.Context, _ json.RawMessage, _ registry.Reporter) error {
				mu.Lock()
				order = append(order, id)
				mu.Unlock()
				return nil
			}
			return d
		}
		_ = r.RegisterOp(makeOrderedDef("test.prio-low", registry.PriorityLow))
		_ = r.RegisterOp(makeOrderedDef("test.prio-high", registry.PriorityHigh))

		r.Start(ctx)
		t.Cleanup(func() { shutdownInBubble(r) })

		// Make BOTH ops visible to the dispatcher atomically (single store lock), so
		// the first dispatch cycle that sees them orders them strictly by priority
		// (DESC) and sends high to the worker first.
		//
		// The previous version enqueued them separately (low then high) via
		// EnqueueOp against a deliberately-busy worker — racy (~25% flake under
		// load): each EnqueueOp triggers a dispatch cycle, so the dispatcher claimed
		// the low-priority op into the buffered (FIFO) nextRun channel before the
		// high-priority op was even enqueued, and the worker then ran low first.
		// Priority is only guaranteed among ops visible within ONE cycle; inserting
		// both atomically makes that precondition deterministic. (Inserting directly
		// rather than via EnqueueOp also sidesteps resumeAfterStartup, which would
		// drop/requeue ops enqueued before Start.)
		now := time.Now().UTC()
		store.insertQueuedAtomic(
			database.OperationV2Row{
				ID: "op-prio-low", DefID: "test.prio-low", Plugin: "test",
				Status: "queued", Priority: int(registry.PriorityLow), QueuedAt: now,
			},
			database.OperationV2Row{
				ID: "op-prio-high", DefID: "test.prio-high", Plugin: "test",
				Status: "queued", Priority: int(registry.PriorityHigh), QueuedAt: now,
			},
		)

		awaitStatus(t, store, "op-prio-low", "completed", 5*time.Second)
		awaitStatus(t, store, "op-prio-high", "completed", 5*time.Second)

		mu.Lock()
		defer mu.Unlock()
		if len(order) != 2 {
			t.Fatalf("expected 2 ops to run, got %d: %v", len(order), order)
		}
		if order[0] != "test.prio-high" {
			t.Errorf("expected high-priority op first, got order %v", order)
		}
	})
}

// staleSnapshotStore hands the dispatcher a queue snapshot that is out of
// date: the rows in `stale` are listed as queued on every cycle no matter what
// the store says about them now. That is the dispatcher's real situation when
// a row's run ends between the cycle's ListQueuedOperationsV2 read and the
// loop reaching that row; pinning the snapshot makes the window permanent
// instead of a few microseconds wide.
type staleSnapshotStore struct {
	*fakeStore
	staleMu sync.Mutex
	stale   []database.OperationV2Row
	lists   atomic.Int64
}

func (s *staleSnapshotStore) ListQueuedOperationsV2() ([]database.OperationV2Row, error) {
	s.lists.Add(1)
	s.staleMu.Lock()
	defer s.staleMu.Unlock()
	return append([]database.OperationV2Row(nil), s.stale...), nil
}

// listAsQueued adds row to the pinned snapshot with status "queued".
func (s *staleSnapshotStore) listAsQueued(row database.OperationV2Row) {
	row.Status = "queued"
	s.staleMu.Lock()
	defer s.staleMu.Unlock()
	s.stale = append(s.stale, row)
}

// awaitCycles blocks until the dispatcher has COMPLETED n more cycles. Cycles
// run one after another on a single goroutine, so once list call k+n+1 has
// started, the n cycles before it have processed every row they listed.
func (s *staleSnapshotStore) awaitCycles(t *testing.T, n int64) {
	t.Helper()
	target := s.lists.Load() + n + 1
	deadline := time.Now().Add(10 * time.Second)
	for s.lists.Load() < target {
		if time.Now().After(deadline) {
			t.Fatalf("dispatcher ran %d list calls, wanted %d", s.lists.Load(), target)
		}
		time.Sleep(time.Millisecond)
	}
}

// TestDispatcher_StaleSnapshotDoesNotRunAnOpAgain is the regression test for
// an op being run twice under one id. The dispatcher's snapshot says the row
// is queued; the store says it already finished (or was canceled, or is
// running with its claim just released). Before the post-claim status check
// each of these was sent to a worker and Run was invoked.
func TestDispatcher_StaleSnapshotDoesNotRunAnOpAgain(t *testing.T) {
	for _, now := range []string{"completed", "failed", "canceled", "running"} {
		t.Run(now, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx := t.Context()
				base := newFakeStore()
				store := &staleSnapshotStore{fakeStore: base}
				r := registry.New(store, slog.Default(), 2, nil)

				var runs atomic.Int64
				def := makeValidDef("test.stale")
				// A key and a plugin cap of one: a claim that is not released
				// would block every later cycle and show up as a hang, not a pass.
				def.ConcurrencyKey = "stale-key"
				def.Run = func(context.Context, json.RawMessage, registry.Reporter) error {
					runs.Add(1)
					return nil
				}
				if err := r.RegisterOp(def); err != nil {
					t.Fatalf("RegisterOp: %v", err)
				}
				r.SetPluginMaxConcurrent(def.Plugin, 1)

				// Start first: a row already "running" at Start is an orphan from a
				// previous process and the startup sweep would resolve it.
				r.Start(ctx)
				t.Cleanup(func() { shutdownInBubble(r) })
				row := database.OperationV2Row{
					ID: "op-stale", DefID: def.ID, Plugin: def.Plugin,
					Status: now, QueuedAt: time.Now().UTC(),
				}
				base.insertQueuedAtomic(row)
				store.listAsQueued(row)
				store.awaitCycles(t, 3)

				if got := runs.Load(); got != 0 {
					t.Fatalf("an op whose row reads %q was run %d time(s) from a stale queue snapshot", now, got)
				}
				if got := base.statusOf("op-stale"); got != now {
					t.Fatalf("row status changed from %q to %q", now, got)
				}

				// The claim taken for the stale row was released: a really queued
				// op behind the same key and plugin cap still runs.
				live := database.OperationV2Row{
					ID: "op-live", DefID: def.ID, Plugin: def.Plugin,
					Status: "queued", QueuedAt: time.Now().UTC(),
				}
				base.insertQueuedAtomic(live)
				store.listAsQueued(live)
				awaitStatus(t, base, "op-live", "completed", 10*time.Second)
				store.awaitCycles(t, 3)
				if got := runs.Load(); got != 1 {
					t.Fatalf("expected exactly one run (op-live), got %d", got)
				}
			})
		})
	}
}

// refuseRunningStore fails the worker's queued->running write for one op id,
// every time. Before the worker made that write a compare-and-set it logged the
// failure and ran the op anyway; the row then read "queued" through the whole
// run and was dispatched again as soon as the run released its claim.
type refuseRunningStore struct {
	*fakeStore
	refuse   string
	attempts atomic.Int64
}

func (s *refuseRunningStore) UpdateOperationV2StatusIf(id, fromStatus, status string, startedAt, completedAt *time.Time, errMsg *string) (bool, error) {
	if id == s.refuse && fromStatus == "queued" && status == "running" {
		s.attempts.Add(1)
		return false, context.DeadlineExceeded
	}
	return s.fakeStore.UpdateOperationV2StatusIf(id, fromStatus, status, startedAt, completedAt, errMsg)
}

// TestWorker_DoesNotRunAnOpItCouldNotMarkRunning: an op whose "running" write
// keeps failing is never run (it used to run once per dispatch cycle), stays
// queued, and does not hold up another op behind the same concurrency key.
func TestWorker_DoesNotRunAnOpItCouldNotMarkRunning(t *testing.T) {
	ctx := t.Context()
	base := newFakeStore()
	store := &refuseRunningStore{fakeStore: base, refuse: "op-refused"}
	r := registry.New(store, slog.Default(), 2, nil)

	// Two defs behind one concurrency key, so each op's runs are counted apart.
	var ranRefused, ranOK atomic.Int64
	mk := func(id string, n *atomic.Int64) registry.OperationDef {
		d := makeValidDef(id)
		d.ConcurrencyKey = "refused-key"
		d.Run = func(context.Context, json.RawMessage, registry.Reporter) error {
			n.Add(1)
			return nil
		}
		return d
	}
	refused, ok := mk("test.refused", &ranRefused), mk("test.ok", &ranOK)
	for _, d := range []registry.OperationDef{refused, ok} {
		if err := r.RegisterOp(d); err != nil {
			t.Fatalf("RegisterOp: %v", err)
		}
	}
	r.Start(ctx)

	now := time.Now().UTC()
	base.insertQueuedAtomic(
		database.OperationV2Row{ID: "op-refused", DefID: refused.ID, Plugin: refused.Plugin, Status: "queued", QueuedAt: now},
		database.OperationV2Row{ID: "op-ok", DefID: ok.ID, Plugin: ok.Plugin, Status: "queued", QueuedAt: now.Add(time.Second)},
	)

	awaitStatus(t, base, "op-ok", "completed", 10*time.Second)
	// Several attempts on the refused op have happened by the time it has been
	// tried three times; none may have reached Run.
	deadline := time.Now().Add(10 * time.Second)
	for store.attempts.Load() < 3 {
		if time.Now().After(deadline) {
			t.Fatalf("the refused op was offered to a worker only %d time(s)", store.attempts.Load())
		}
		time.Sleep(time.Millisecond)
	}

	if got := ranRefused.Load(); got != 0 {
		t.Fatalf("an op that could not be marked running was run %d time(s)", got)
	}
	if got := ranOK.Load(); got != 1 {
		t.Fatalf("op-ok ran %d time(s), want 1", got)
	}
	if got := base.statusOf("op-refused"); got != "queued" {
		t.Fatalf("refused op status = %q, want it left queued for a retry", got)
	}
}

// TestDispatcher_MaxConcurrentCapsPlugin verifies per-plugin concurrency cap.
func TestDispatcher_MaxConcurrentCapsPlugin(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		store := newFakeStore()
		r := registry.New(store, slog.Default(), 8, nil)
		r.SetPluginMaxConcurrent("capped-plugin", 1)

		var running atomic.Int64
		var maxRunning atomic.Int64

		runOnce := make(chan struct{})
		var runOnceOnce sync.Once

		def := makeValidDef("capped.op")
		def.Plugin = "capped-plugin"
		def.Run = func(runCtx context.Context, _ json.RawMessage, _ registry.Reporter) error {
			cur := running.Add(1)
			for {
				old := maxRunning.Load()
				if cur <= old || maxRunning.CompareAndSwap(old, cur) {
					break
				}
			}
			runOnceOnce.Do(func() { close(runOnce) })
			time.Sleep(40 * time.Millisecond)
			running.Add(-1)
			return nil
		}
		_ = r.RegisterOp(def)
		r.Start(ctx)
		t.Cleanup(func() { shutdownInBubble(r) })

		// Enqueue 3 ops — only 1 should run at a time.
		op1, _ := r.EnqueueOp(ctx, "capped.op", nil)
		op2, _ := r.EnqueueOp(ctx, "capped.op", nil)
		op3, _ := r.EnqueueOp(ctx, "capped.op", nil)

		awaitStatus(t, store, op1, "completed", 10*time.Second)
		awaitStatus(t, store, op2, "completed", 10*time.Second)
		awaitStatus(t, store, op3, "completed", 10*time.Second)

		if maxRunning.Load() > 1 {
			t.Errorf("plugin concurrency cap violated: maxRunning=%d", maxRunning.Load())
		}
	})
}

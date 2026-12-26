// file: internal/operations/registry/reliability_fixes_test.go
// guid: 8f1c2a3b-4d5e-6f70-8192-a3b4c5d6e7f8

package registry_test

// Regression tests for the 2026-07-17 registry reliability cluster:
//
//   R-2: watchdog detects an op that hangs BEFORE its first UpdateProgress
//        (marking an op running never stamps last_progress_at, so the old
//        !IsZero() guard made hang-from-birth ops undetectable).
//   C-3: a genuinely abandoned op gets a terminal status so its row leaves
//        the active index, and the ConcurrencyKey enqueue-dedupe no longer
//        returns the zombie's ID for every future enqueue of the def.
//   C-1: Cancel of an op sitting in the buffered nextRun channel (stub
//        handle, nil cancel func) is no longer a silent no-op — the op is
//        marked canceled and never runs.

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// TestWatchdog_StuckBeforeFirstProgress verifies that an op that hangs before
// ever calling UpdateProgress is still detected as stuck: the watchdog falls
// back to the row's StartedAt when both the in-memory atomic clock and the DB
// last_progress_at are unset (R-2).
func TestWatchdog_StuckBeforeFirstProgress(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		store := newFakeStore()
		r := registry.NewWithOptions(store, slog.Default(), 2, registry.Options{
			WatchdogInterval: 50 * time.Millisecond,
		})

		canceled := make(chan struct{})
		def := makeValidDef("test.wdog-stuck-from-birth")
		def.ResumePolicy = registry.ResumeDrop
		def.ProgressTimeout = 100 * time.Millisecond
		def.Run = func(runCtx context.Context, _ json.RawMessage, _ registry.Reporter) error {
			// Hang immediately — never call UpdateProgress. Before the fix this op
			// was invisible to the watchdog forever ("silent for hours" class).
			<-runCtx.Done()
			close(canceled)
			return runCtx.Err()
		}
		_ = r.RegisterOp(def)
		r.Start(ctx)
		t.Cleanup(func() { shutdownInBubble(r) })

		opID, _ := r.EnqueueOp(ctx, "test.wdog-stuck-from-birth", nil)
		awaitStatus(t, store, opID, "running", 3*time.Second)

		// No backdating: StartedAt is stamped by the worker; after ProgressTimeout
		// (100ms) elapses the watchdog (50ms cycle) must cancel the run.
		select {
		case <-canceled:
		case <-time.After(3 * time.Second):
			t.Fatal("hang-from-birth op was not canceled within 3s")
		}
		awaitStatus(t, store, opID, "canceled", 3*time.Second)

		// Reclassified 2026-08-16: this op never calls UpdateProgress, which is now
		// its own strike kind. R-2's guarantee is unchanged and still asserted --
		// an op that hangs before its first report is detected and canceled rather
		// than being invisible forever -- but the strike now says which of the two
		// causes it was, because "never reported once" usually means the op is not
		// wired to its reporter rather than that its work is wedged. See
		// liveness_test.go and internal/operations/progress.go.
		if n := len(store.strikesOfKind(opID, "never_reported")); n == 0 {
			t.Error("expected at least 1 never_reported strike, got 0")
		}
	})
}

// TestAbandoned_StoppingRunAllowsReenqueue verifies that a subsequent enqueue
// of a ConcurrencyKey'd def whose previous run was genuinely abandoned
// (ctx-canceled, goroutine doesn't return within grace) creates a NEW op
// instead of returning the zombie's ID forever (C-3). Since 05-PR4 the zombie
// is v3 "stopping": its row reads "running" (in the active set) until the
// goroutine returns, so the dedupe must skip it by its handle (isZombie), not
// by its row. Since 05-PR3 (owner decision D6) the zombie keeps its
// ConcurrencyKey until its goroutine returns, so the new op stays queued until
// then and runs once it does; the zombie's own decided status ("canceled")
// lands at that moment. Mutation check: drop the isZombie skip in EnqueueOp
// and the re-enqueue returns op1.
func TestAbandoned_StoppingRunAllowsReenqueue(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		store := newFakeStore()
		r := registry.NewWithOptions(store, slog.Default(), 2, registry.Options{
			WatchdogInterval: 30 * time.Second, // keep the watchdog out of the way
			AbandonedCap:     10,
			AbandonGrace:     100 * time.Millisecond,
		})

		release := make(chan struct{})
		started := make(chan struct{})
		var calls atomic.Int32

		def := makeValidDef("test.abandoned-reenqueue")
		def.Plugin = "reenqueue-plugin"
		def.ConcurrencyKey = "reenqueue.key"
		def.ResumePolicy = registry.ResumeDrop
		def.Run = func(runCtx context.Context, _ json.RawMessage, _ registry.Reporter) error {
			if calls.Add(1) == 1 {
				close(started)
				<-release // ignore ctx — simulate a goroutine that won't die
				return nil
			}
			return nil
		}
		_ = r.RegisterOp(def)
		r.Start(ctx)
		t.Cleanup(func() { shutdownInBubble(r) })
		var releaseOnce sync.Once
		releaseRun := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseRun() // let the runaway goroutine drain at test end

		op1, _ := r.EnqueueOp(ctx, "test.abandoned-reenqueue", nil)
		select {
		case <-started:
		case <-time.After(5 * time.Second):
			t.Fatal("op1 did not start within 5s")
		}

		// Cancel op1; after AbandonGrace it is a zombie whose row still reads
		// "running" (v3 stopping).
		_ = r.Cancel(op1)
		deadline := time.Now().Add(5 * time.Second)
		for r.ZombieCount() == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if r.ZombieCount() != 1 {
			t.Fatal("op1 never became a zombie")
		}
		if got := store.statusOf(op1); got != "running" {
			t.Fatalf("op1 is %q while its goroutine lives, want running (v3 stopping)", got)
		}

		// Re-enqueue: the ConcurrencyKey dedupe must NOT return the zombie's ID.
		op2, err := r.EnqueueOp(ctx, "test.abandoned-reenqueue", nil)
		if err != nil {
			t.Fatalf("re-enqueue after abandonment failed: %v", err)
		}
		if op2 == op1 {
			t.Fatalf("re-enqueue returned the abandoned zombie's ID %s — op type silently disabled", op1)
		}
		// The zombie still holds the key: op2 waits rather than overlapping it.
		time.Sleep(300 * time.Millisecond) // several dispatch ticks
		if got := store.statusOf(op2); got != "queued" {
			t.Fatalf("op2 is %q while op1's goroutine is still running, want queued", got)
		}
		// Once the runaway goroutine returns, op1 gets the status decided at
		// abandonment -- a deliberate Cancel is "canceled" however slowly the Run
		// unwinds, never a resumable interrupted_* status -- the key is released
		// and op2 runs.
		releaseRun()
		awaitStatus(t, store, op1, "canceled", 5*time.Second)
		awaitStatus(t, store, op2, "completed", 5*time.Second)
	})
}

// TestCancel_OpQueuedInWorkerChannelNeverRuns verifies that canceling an op
// that has been claimed by the dispatcher but is still sitting in the buffered
// nextRun channel (workers saturated) marks it canceled and prevents its Run
// from ever being invoked (C-1 — previously a silent no-op: the stub handle
// has a nil cancel func and the queued-path DB cancel was never attempted).
func TestCancel_OpQueuedInWorkerChannelNeverRuns(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()

		store := newFakeStore()
		// Single worker so a long-running op saturates the pool.
		r := registry.NewWithOptions(store, slog.Default(), 1, registry.Options{
			WatchdogInterval: 30 * time.Second,
		})

		blockerStarted := make(chan struct{})
		releaseBlocker := make(chan struct{})
		blocker := makeValidDef("test.cancel-chan-blocker")
		blocker.Run = func(runCtx context.Context, _ json.RawMessage, _ registry.Reporter) error {
			close(blockerStarted)
			select {
			case <-releaseBlocker:
			case <-runCtx.Done():
			}
			return nil
		}
		_ = r.RegisterOp(blocker)

		var targetRan atomic.Bool
		target := makeValidDef("test.cancel-chan-target")
		target.Run = func(_ context.Context, _ json.RawMessage, _ registry.Reporter) error {
			targetRan.Store(true)
			return nil
		}
		_ = r.RegisterOp(target)
		r.Start(ctx)
		t.Cleanup(func() { shutdownInBubble(r) })

		// Saturate the sole worker.
		blockerID, _ := r.EnqueueOp(ctx, "test.cancel-chan-blocker", nil)
		select {
		case <-blockerStarted:
		case <-time.After(5 * time.Second):
			t.Fatal("blocker op did not start within 5s")
		}

		// Enqueue the target; the dispatcher (100ms ticker) claims it and parks it
		// in the nextRun channel behind the busy worker. Give it a few cycles.
		targetID, _ := r.EnqueueOp(ctx, "test.cancel-chan-target", nil)
		time.Sleep(400 * time.Millisecond)

		// Cancel while it sits in the channel.
		if err := r.Cancel(targetID); err != nil {
			t.Fatalf("Cancel returned error: %v", err)
		}
		awaitStatus(t, store, targetID, "canceled", 3*time.Second)

		// Free the worker; it will pick the target from the channel and must drop
		// it without invoking Run.
		close(releaseBlocker)
		awaitStatus(t, store, blockerID, "completed", 5*time.Second)

		// Give the worker time to (incorrectly) start the target if the fix were
		// absent, then assert it never ran and stayed canceled.
		time.Sleep(500 * time.Millisecond)
		if targetRan.Load() {
			t.Error("canceled-in-channel op's Run was invoked; cancel must prevent the run")
		}
		if got := store.statusOf(targetID); got != "canceled" {
			t.Errorf("expected target status to remain canceled, got %q", got)
		}
	})
}

// TestAbandoned_WatchdogKillIsNotResumable is the 2026-09-22 production shape:
// a ResumeRestart op (library.scan) went quiet inside a 14 GB copy, the
// watchdog cancelled it, and it took 87s to unwind -- past the abandon grace.
// The abandon path wrote interrupted_quiesced from the ResumePolicy alone, so a
// deliberately killed op was left to resume on the next boot. A watchdog kill
// must be "canceled" however slowly the run unwinds. Since 05-PR4 the status
// is decided at abandonment and written when the goroutine returns; until
// then the row reads "running" (v3 stopping).
func TestAbandoned_WatchdogKillIsNotResumable(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx := t.Context()
		store := newFakeStore()
		r := registry.NewWithOptions(store, slog.Default(), 2, registry.Options{
			WatchdogInterval: 50 * time.Millisecond,
			AbandonedCap:     10,
			AbandonGrace:     100 * time.Millisecond,
		})

		release := make(chan struct{})
		var releaseOnce sync.Once
		releaseRun := func() { releaseOnce.Do(func() { close(release) }) }
		defer releaseRun()
		def := makeValidDef("test.watchdog-abandoned")
		def.ResumePolicy = registry.ResumeRestart
		def.ProgressTimeout = 200 * time.Millisecond
		def.Run = func(_ context.Context, _ json.RawMessage, rep registry.Reporter) error {
			rep.UpdateProgress(1, 2, "one item, then silence")
			<-release // ignore ctx: a run that unwinds slower than the grace
			return nil
		}
		_ = r.RegisterOp(def)
		r.Start(ctx)
		t.Cleanup(func() { shutdownInBubble(r) })

		id, _ := r.EnqueueOp(ctx, def.ID, nil)
		deadline := time.Now().Add(5 * time.Second)
		for r.ZombieCount() == 0 && time.Now().Before(deadline) {
			time.Sleep(5 * time.Millisecond)
		}
		if r.ZombieCount() != 1 {
			t.Fatal("the watchdog-killed run never became a zombie")
		}
		if got := store.statusOf(id); got != "running" {
			t.Fatalf("status while the killed run unwinds = %q, want running (v3 stopping)", got)
		}
		releaseRun()
		awaitStatus(t, store, id, "canceled", 5*time.Second)
	})
}

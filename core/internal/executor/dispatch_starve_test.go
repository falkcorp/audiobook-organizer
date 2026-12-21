// file: core/internal/executor/dispatch_starve_test.go
// guid: 5c1e8f3a-2b7d-4e96-a0c4-9d3f6b2e7a18

package executor

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// Issue 5524 (prod 2026-12-20): a run that waits on a long chain of batches
// over the same write set must start at the next batch boundary. Each batch
// enqueues its successor at low priority as its last act, the way the books
// scan drains its queue; the waiting run is normal priority and was queued
// first, so dispatch order (priority, then enqueue time) puts it ahead of every
// successor.
func TestDispatch_ChainedBatchesDoNotOvertakeAWaitingRun(t *testing.T) {
	var batches atomic.Int32
	gate := make(chan struct{})
	var mergedAfter atomic.Int32
	mergedAfter.Store(-1)
	batch := func(rc *tasks.RC, _ noParams) (string, error) {
		n := batches.Add(1)
		if n == 1 {
			<-gate
		} else {
			time.Sleep(20 * time.Millisecond)
		}
		if n < 20 {
			if _, err := rc.Enqueue("gotham.batch", noParams{}, func(r *tasks.StartRequest) { r.Priority = tasks.PriorityLow }); err != nil {
				return "", err
			}
		}
		return "", nil
	}
	merge := func(rc *tasks.RC, _ noParams) (string, error) {
		mergedAfter.Store(batches.Load())
		return "", nil
	}
	h := newHarness(t, []tasks.Definition{
		taskDef("gotham.batch", batch, writesOf("lab")),
		taskDef("gotham.merge", merge, writesOf("lab")),
	}, func(o *Options) { o.Config = Config{DispatchTick: 10 * time.Millisecond, WatchdogInterval: time.Hour} })
	h.start("gotham.batch", tasks.StartRequest{Priority: tasks.PriorityLow})
	eventually(t, "the first batch to start", func() bool { return batches.Load() == 1 })
	m := h.start("gotham.merge", tasks.StartRequest{})
	h.stays(m, tasks.StateQueued, 50*time.Millisecond)
	close(gate)
	h.waitState(m, tasks.StateSucceeded)
	if got := mergedAfter.Load(); got != 1 {
		t.Fatalf("the waiting run started after %d batches, want right after the first", got)
	}
}

// The race behind issue 5524, made deterministic: an attempt that exits while
// a pass is under way still holds its write set for the rest of that pass, so
// a candidate gated after the exit cannot take the set ahead of one gated
// before it. The next pass sees the set free.
func TestDispatch_AnExitMidPassFreesTheWriteSetOnlyAtTheNextPass(t *testing.T) {
	started := make(chan tasks.RunID, 1)
	h := newHarness(t, []tasks.Definition{
		taskDef("gotham.batch", blockUntilCtx(started), writesOf("lab")),
		taskDef("gotham.successor", okBody, writesOf("lab")),
	}, func(o *Options) { o.Config = Config{DispatchTick: time.Hour, WatchdogInterval: time.Hour} })
	id := h.start("gotham.batch", tasks.StartRequest{})
	<-started

	d := h.e.defs["gotham.successor"]
	ws, err := h.e.writeSet(d, nil)
	if err != nil {
		t.Fatal(err)
	}
	c := candidate{rec: tasks.RunRecord{RunView: tasks.RunView{ID: "successor", Kind: "gotham.successor"}}, d: d}

	h.e.beginPass()
	h.e.mu.Lock()
	a := h.e.running[id]
	delete(h.e.running, id) // the batch exits mid-pass
	h.e.mu.Unlock()
	if reason, by, blocked := h.e.gate(c, ws); !blocked || reason != deferWriteSet || by.id != id {
		t.Fatalf("mid-pass gate = %q by %q blocked=%v, want %q by the exited batch %s", reason, by.id, blocked, deferWriteSet, id)
	}
	h.e.beginPass()
	if reason, _, blocked := h.e.gate(c, ws); blocked {
		t.Fatalf("next pass still blocked: %q", reason)
	}
	h.e.mu.Lock()
	h.e.running[id] = a // hand the attempt back so the harness can stop it
	h.e.mu.Unlock()
}

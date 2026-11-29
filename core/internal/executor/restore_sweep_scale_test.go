// file: core/internal/executor/restore_sweep_scale_test.go
// version: 0.1.0
// guid: 854c4ec9-f6a2-410a-a7a1-f92819231e33
// last-edited: 2026-11-28

package executor

import (
	"context"
	"encoding/json"
	"runtime"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
	"github.com/falkcorp/mediacore/tasks"
)

// sweepScaleRuns is the design target the restore sweep is sized for: a round
// number well above any library the product expects. It is a target, not a
// measurement of anything. Under -short the same test runs at a twentieth of it.
const sweepScaleRuns = 100_000

// TestSweepRestoredRuns_AtTheDesignTargetSize runs the whole restore sweep, and
// the index reconcile inside it, over sweepScaleRuns run records: 99 in 100
// terminal (each derives a kind, a state and a done entry), of which one in 100
// is a succeeded Preview nobody decided (retired by the sweep: its event pages are
// read and a reject event is written) and one in 100 a succeeded Preview that was
// decided (its pages are read and nothing is written), and one in 100 queued
// (each derives a queue, a kind and a state entry) and ended by the sweep. It
// times three passes (the archive as the writers left it, a repeat, and an
// archive whose index families are gone, which makes the reconcile write every
// entry) and logs the wall time and the heap the sweep added. It asserts the
// counts, and nothing about the time: the figure is for a reader of the log.
func TestSweepRestoredRuns_AtTheDesignTargetSize(t *testing.T) {
	n := sweepScaleRuns
	if testing.Short() {
		n /= 20
	}
	f := newSweepFx(t)
	ctx := context.Background()
	queued, undecided, decided := n/100, n/100, n/100
	for done := 0; done < n; {
		b := f.st.NewBatch()
		for range min(1000, n-done) {
			id, err := f.stores.Runs.NewID(ctx)
			if err != nil {
				t.Fatal(err)
			}
			rec := tasks.RunRecord{
				ID: id, Kind: "gotham.sweep", Mode: tasks.ModeLive, State: tasks.StateSucceeded, Actor: sweepPerson,
				Trigger: tasks.TriggerManual, Created: f.now.Add(-time.Hour), Finished: f.now.Add(-time.Minute),
				Priority: tasks.PriorityNormal, Params: json.RawMessage(`{}`),
			}
			switch {
			case done < queued:
				rec.State, rec.Finished = tasks.StateQueued, time.Time{}
			case done < queued+undecided+decided:
				rec.Mode = tasks.ModePreview
			}
			if err := f.stores.Runs.Insert(ctx, b, rec); err != nil {
				t.Fatal(err)
			}
			if done >= queued+undecided && done < queued+undecided+decided {
				if err := f.stores.Runs.AppendEvent(ctx, b, id, 1, tasks.RunEvent{Event: eventApprove, At: f.now}); err != nil {
					t.Fatal(err)
				}
			}
			done++
		}
		if err := b.Commit(ctx, storage.NoSync); err != nil {
			t.Fatal(err)
		}
		_ = b.Close()
	}

	peak := sampleHeap(t)
	timed := func(label string) map[string]int {
		start := time.Now()
		counts, err := SweepRestoredRuns(ctx, f.deps())
		if err != nil {
			t.Fatalf("%s: %v", label, err)
		}
		t.Logf("%s: %d runs in %s, the sweep added up to %d MiB of heap", label, n, time.Since(start).Round(time.Millisecond), peak.reset()>>20)
		return counts
	}

	first := timed("first sweep")
	if first[CountRunsInterrupted] != queued || first[CountPlansRetired] != undecided || first[CountIndexRemoved] != 0 || first[CountIndexAdded] != 0 {
		t.Errorf("first sweep counts: %v, want %d interrupted, %d plans retired and no index change", first, queued, undecided)
	}
	again := timed("repeat sweep")
	if len(again) != 0 {
		t.Errorf("a repeat sweep counted %v, want nothing", again)
	}

	// Drop every index family, then sweep: the reconcile writes all of them.
	for _, fam := range []func() []byte{taskstore.QueuePrefix, func() []byte { return taskstore.StateIndexPrefix("") }, taskstore.DoneIndexPrefix} {
		var ks [][]byte
		for kv, err := range f.ks.Scan(ctx, storage.ScanOptions{Start: fam(), End: keys.PrefixEnd(fam()), KeysOnly: true}) {
			if err != nil {
				t.Fatal(err)
			}
			ks = append(ks, append([]byte(nil), kv.Key...))
		}
		for i := 0; i < len(ks); i += 1000 {
			b := f.st.NewBatch()
			for _, k := range ks[i:min(i+1000, len(ks))] {
				if err := f.st.Delete(b, k); err != nil {
					t.Fatal(err)
				}
			}
			if err := b.Commit(ctx, storage.NoSync); err != nil {
				t.Fatal(err)
			}
			_ = b.Close()
		}
	}
	rebuilt := timed("sweep over an archive with no index entries")
	// state and done entries are 2 per run; the kind family was not dropped.
	if got, want := rebuilt[CountIndexAdded], 2*n; got != want {
		t.Errorf("rebuild added %d entries, want %d", got, want)
	}
}

// heapPeak samples the live heap while a sweep runs.
type heapPeak struct {
	mu            sync.Mutex
	base, highest uint64
	stop          chan struct{}
}

func sampleHeap(t *testing.T) *heapPeak {
	t.Helper()
	runtime.GC()
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	p := &heapPeak{base: m.HeapInuse, highest: m.HeapInuse, stop: make(chan struct{})}
	go func() {
		tick := time.NewTicker(20 * time.Millisecond)
		defer tick.Stop()
		for {
			select {
			case <-p.stop:
				return
			case <-tick.C:
				var m runtime.MemStats
				runtime.ReadMemStats(&m)
				p.mu.Lock()
				p.highest = max(p.highest, m.HeapInuse)
				p.mu.Unlock()
			}
		}
	}()
	t.Cleanup(func() { close(p.stop) })
	return p
}

// reset returns how far the heap rose above the base since the last reset and
// starts the next measurement from the current heap.
func (p *heapPeak) reset() uint64 {
	var m runtime.MemStats
	runtime.ReadMemStats(&m)
	p.mu.Lock()
	defer p.mu.Unlock()
	rise := uint64(0)
	if hi := max(p.highest, m.HeapInuse); hi > p.base {
		rise = hi - p.base
	}
	p.base, p.highest = m.HeapInuse, m.HeapInuse
	return rise
}

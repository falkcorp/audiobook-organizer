// file: core/internal/executor/restore_sweep_tally_test.go
// version: 0.1.0
// guid: d9c7a85e-6119-41be-8d0a-31daba4a6562
// last-edited: 2026-11-28

package executor

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// keyedDeps is deps with the restore run's key.
func (f *sweepFx) keyedDeps(runKey string) RestoreSweepDeps {
	d := f.deps()
	d.RunKey = runKey
	return d
}

// tallyKeys is every restoretally/ key in the store.
func (f *sweepFx) tallyKeys() []string {
	f.t.Helper()
	var out []string
	for kv, err := range f.st.Scan(context.Background(), taskstore.RestoreTallyPrefix(""), nil, 0) {
		if err != nil {
			f.t.Fatal(err)
		}
		out = append(out, string(kv.Key))
	}
	return out
}

// TestSweepRestoredRuns_AReRunReportsTheFirstCallsCounts: the second call of the
// hook (a crash between the tasks hook and the audit hook re-runs it) finds
// nothing left to end, and reports what the first call did, in total and per
// kind, instead of zero. The audit record of the restore is written from these
// counts, once.
func TestSweepRestoredRuns_AReRunReportsTheFirstCallsCounts(t *testing.T) {
	f := newSweepFx(t)
	ctx := context.Background()
	const runKey = "restore:alfred:seq:7"
	f.kind = "gotham.patrol"
	for range 3 {
		f.put(tasks.StateQueued, sweepPerson, "")
	}
	f.kind = "gotham.audit"
	f.put(tasks.StateRunning, sweepSystem, "")
	f.put(tasks.StateRunning, sweepPerson, "schedule")
	f.putMode(tasks.StateSucceeded, tasks.ModePreview, sweepPerson, "") // an undecided plan
	f.put(tasks.StateSucceeded, sweepPerson, "")                        // history: untouched
	var forged [][]byte
	for i := range 2*1000 + 17 { // more than two reconcile commits' worth
		forged = append(forged, taskstore.QueueKey(255, f.now.Add(time.Duration(i)*time.Second), fmt.Sprintf("01FORGED%019d", i)))
	}
	f.rawIndexSet(forged...)

	first, err := SweepRestoredRuns(ctx, f.keyedDeps(runKey))
	if err != nil {
		t.Fatal(err)
	}
	want := map[string]int{
		CountRunsInterrupted: 3, CountRunsInterrupted + ".gotham.patrol": 3,
		CountRunsDropped: 2, CountRunsDropped + ".gotham.audit": 2,
		CountPlansRetired: 1, CountPlansRetired + ".gotham.audit": 1,
		CountIndexRemoved: len(forged),
	}
	if !maps.Equal(first, want) {
		t.Fatalf("the first call = %v, want %v", first, want)
	}
	for i := range 2 {
		again, err := SweepRestoredRuns(ctx, f.keyedDeps(runKey))
		if err != nil || !maps.Equal(again, want) {
			t.Fatalf("re-run %d = %v, %v, want the first call's %v", i+1, again, err, want)
		}
	}
}

// failAfter is a run store whose Transition fails with a storage error once n
// transitions were accepted: a crash in the middle of the sweep.
type failAfter struct {
	tasks.RunStore
	left *atomic.Int64
}

func (r failAfter) Transition(ctx context.Context, b *storage.Batch, id tasks.RunID, want tasks.Expect, next tasks.RunRecord) error {
	if r.left.Add(-1) < 0 {
		return errors.New("the disk went away")
	}
	return r.RunStore.Transition(ctx, b, id, want, next)
}

// TestSweepRestoredRuns_ACrashMidSweepStillReportsTheTrueTotals: a sweep that
// dies after ending some of the runs, then runs again, reports every run exactly
// once: each run's tally is in the batch that ended it, so no run is counted
// twice and none is lost.
func TestSweepRestoredRuns_ACrashMidSweepStillReportsTheTrueTotals(t *testing.T) {
	f := newSweepFx(t)
	ctx := context.Background()
	const runKey = "restore:alfred:seq:8"
	const n = 40
	for range n {
		f.put(tasks.StateQueued, sweepPerson, "")
	}
	d := f.keyedDeps(runKey)
	left := &atomic.Int64{}
	left.Store(n / 2)
	d.Runs = failAfter{RunStore: d.Runs, left: left}
	if counts, err := SweepRestoredRuns(ctx, d); err == nil {
		t.Fatalf("a sweep whose writes fail midway = %v, nil, want its error", counts)
	}
	// The workers race to the failure and a cancelled one commits nothing, so how many
	// runs were ended is not fixed; what is fixed is that the tally holds exactly
	// one record for each run that was.
	ended := 0
	for r, err := range f.stores.Runs.List(ctx, tasks.RunQuery{}) {
		if err != nil {
			t.Fatal(err)
		}
		if r.State == tasks.StateInterruptedDropped {
			ended++
		}
	}
	if got := len(f.tallyKeys()); got != ended || ended == 0 || ended > n/2 {
		t.Fatalf("%d tally records after the crash for %d ended runs (at most %d were accepted), want one each", got, ended, n/2)
	}
	counts, err := SweepRestoredRuns(ctx, f.keyedDeps(runKey))
	if err != nil {
		t.Fatal(err)
	}
	if counts[CountRunsInterrupted] != n || counts[CountRunsInterrupted+".gotham.sweep"] != n {
		t.Fatalf("the re-run after the crash = %v, want all %d runs reported once", counts, n)
	}
	if got := len(f.tallyKeys()); got != n {
		t.Fatalf("%d tally records after the re-run, want %d", got, n)
	}
}

// TestSweepRestoredRuns_AnotherRestoresTallyIsNotThisRestoresCounts: the tally is
// read under this restore's key only. The records of an earlier restore, and any
// an archive carries under a key of its own, are not added to this restore's
// counts, and are removed.
func TestSweepRestoredRuns_AnotherRestoresTallyIsNotThisRestoresCounts(t *testing.T) {
	f := newSweepFx(t)
	ctx := context.Background()
	f.put(tasks.StateQueued, sweepPerson, "")
	if _, err := SweepRestoredRuns(ctx, f.keyedDeps("restore:old:seq:1")); err != nil {
		t.Fatal(err)
	}
	// An archive's planted record under a key it made up, claiming many runs.
	b := f.st.NewBatch()
	for i := range 50 {
		if err := f.st.Set(b, taskstore.RestoreTallyRunKey("restore:forged:seq:1", fmt.Sprintf("01FORGED%019d", i)),
			[]byte(`{"action":"ended","kind":"gotham.sweep"}`)); err != nil {
			t.Fatal(err)
		}
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()
	f.put(tasks.StateQueued, sweepPerson, "")
	f.put(tasks.StateRunning, sweepSystem, "")

	counts, err := SweepRestoredRuns(ctx, f.keyedDeps("restore:new:seq:2"))
	if err != nil {
		t.Fatal(err)
	}
	if counts[CountRunsInterrupted] != 1 || counts[CountRunsDropped] != 1 {
		t.Fatalf("counts = %v, want this restore's 1 interrupted and 1 dropped and nothing of the others", counts)
	}
	if got := len(f.tallyKeys()); got != 2 {
		t.Fatalf("%d tally records left, want this restore's 2 (the earlier restore's and the planted ones are removed)", got)
	}
}

// TestSweepRestoredRuns_AnEmptyRunKeyKeepsNoTally: a hook run with no key (the
// "never skip" reading) keeps nothing in the store and reports this call's own
// counts.
func TestSweepRestoredRuns_AnEmptyRunKeyKeepsNoTally(t *testing.T) {
	f := newSweepFx(t)
	ctx := context.Background()
	f.put(tasks.StateQueued, sweepPerson, "")
	counts, err := SweepRestoredRuns(ctx, f.deps())
	if err != nil || counts[CountRunsInterrupted] != 1 {
		t.Fatalf("counts = %v, %v, want 1 interrupted", counts, err)
	}
	if got := f.tallyKeys(); len(got) != 0 {
		t.Fatalf("a sweep with no run key left %d tally records", len(got))
	}
	again, err := SweepRestoredRuns(ctx, f.deps())
	if err != nil || len(again) != 0 {
		t.Fatalf("a re-run with no key = %v, %v, want no counts (it has nothing to report from)", again, err)
	}
}

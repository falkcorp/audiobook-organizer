// file: core/internal/executor/restore_sweep_test.go
// version: 0.1.0
// guid: a47c13e9-5b82-4d06-8f1a-d96e0b3c7254
// last-edited: 2026-11-28

package executor

import (
	"context"
	"encoding/json"
	"fmt"
	"iter"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// sweepFx is a task store the sweep walks, with the deps it is handed.
type sweepFx struct {
	t      *testing.T
	stores tasks.Stores
	ks     storage.Keyspace
	st     *taskstore.Store
	now    time.Time
}

func newSweepFx(t *testing.T) *sweepFx {
	t.Helper()
	stores, ks := bootStores(t, vfs.NewCrashableMem())
	return &sweepFx{t: t, stores: stores, ks: ks, st: taskstore.New(ks), now: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)}
}

func (f *sweepFx) deps() RestoreSweepDeps {
	return RestoreSweepDeps{
		Runs: f.stores.Runs, NewBatch: f.st.NewBatch, Now: func() time.Time { return f.now },
		IDs: func(ctx context.Context) iter.Seq2[string, error] { return f.st.IDs(ctx, taskstore.RunPrefix()) },
	}
}

func (f *sweepFx) put(state tasks.RunState, actor tasks.Actor, origin string) tasks.RunID {
	f.t.Helper()
	ctx := context.Background()
	id, err := f.stores.Runs.NewID(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	rec := tasks.RunRecord{
		RunView: tasks.RunView{ID: id, Kind: "gotham.sweep", Mode: tasks.ModeLive, State: state, Actor: actor, Trigger: tasks.TriggerManual,
			Created: f.now.Add(-time.Hour)},
		Priority: tasks.PriorityNormal, Params: json.RawMessage(`{}`), Origin: origin,
	}
	if state.Terminal() {
		rec.Finished = f.now.Add(-time.Minute)
	}
	b := f.st.NewBatch()
	defer func() { _ = b.Close() }()
	if err := f.stores.Runs.Insert(ctx, b, rec); err != nil {
		f.t.Fatalf("insert: %v", err)
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		f.t.Fatal(err)
	}
	return id
}

func (f *sweepFx) get(id tasks.RunID) tasks.RunRecord {
	f.t.Helper()
	r, err := f.stores.Runs.Get(context.Background(), id)
	if err != nil {
		f.t.Fatal(err)
	}
	return r
}

var (
	sweepPerson = tasks.Actor{UserID: "u-bruce", AuthMethod: "session"}
	sweepSystem = tasks.Actor{AuthMethod: "system", System: "gotham"}
)

// TestSweepRestoredRuns_ClassifiesByStoredOriginAndActor: a run with an origin
// or a system actor is dropped, any other is interrupted, in every non-terminal
// state; a terminal run is left alone; every ended run carries one restore event.
func TestSweepRestoredRuns_ClassifiesByStoredOriginAndActor(t *testing.T) {
	f := newSweepFx(t)
	live := []tasks.RunState{tasks.StateQueued, tasks.StateWaitingDeps, tasks.StateRunning, tasks.StateStopping,
		tasks.StateInterrupted, tasks.StateInterruptedQuiesced, tasks.StateAwaitingDecision}
	want := map[tasks.RunID]string{}
	for _, st := range live {
		want[f.put(st, sweepPerson, "")] = ReasonRestoreInterrupted
		want[f.put(st, sweepPerson, "schedule")] = ReasonRestoreDropped
		want[f.put(st, sweepPerson, "child:01PARENT")] = ReasonRestoreDropped
		want[f.put(st, sweepSystem, "")] = ReasonRestoreDropped
	}
	done := f.put(tasks.StateSucceeded, sweepPerson, "")

	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil {
		t.Fatal(err)
	}
	if counts[CountRunsInterrupted] != len(live) || counts[CountRunsDropped] != 3*len(live) {
		t.Errorf("counts = %v, want %d interrupted and %d dropped", counts, len(live), 3*len(live))
	}
	if counts[CountRunsInterrupted+".gotham.sweep"] != len(live) || counts[CountRunsDropped+".gotham.sweep"] != 3*len(live) {
		t.Errorf("per-kind counts = %v", counts)
	}
	for id, reason := range want {
		r := f.get(id)
		if r.State != tasks.StateInterruptedDropped || r.Reason != reason || !r.Finished.Equal(f.now) {
			t.Errorf("run %s is %s %q finished %s, want %s %q at %s", id, r.State, r.Reason, r.Finished, tasks.StateInterruptedDropped, reason, f.now)
		}
	}
	if r := f.get(done); r.State != tasks.StateSucceeded || r.Reason != "" {
		t.Errorf("a succeeded run was touched: %s %q", r.State, r.Reason)
	}

	// Idempotent: the run a crash re-runs finds nothing left.
	again, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil || len(again) != 0 {
		t.Errorf("a second sweep = %v, %v, want no counts", again, err)
	}
	for id := range want {
		n := 0
		for p, err := range f.stores.Runs.Pages(context.Background(), id, tasks.PageQuery{Page: tasks.PageEvents, Limit: 100}) {
			if err != nil {
				t.Fatal(err)
			}
			if p.Event.Event == "restore" {
				n++
			}
		}
		if n != 1 {
			t.Errorf("run %s has %d restore events, want 1", id, n)
		}
	}
}

// TestSweepRestoredRuns_ManyRunsAcrossTheWorkerPool: more runs than workers, every
// one ended exactly once and counted exactly once (run under -race, it also
// proves the counters and the batches are not shared between workers).
func TestSweepRestoredRuns_ManyRunsAcrossTheWorkerPool(t *testing.T) {
	f := newSweepFx(t)
	const n = 300
	ids := make([]tasks.RunID, 0, n)
	for i := range n {
		origin := ""
		if i%3 == 0 {
			origin = "outbox"
		}
		ids = append(ids, f.put(tasks.StateQueued, sweepPerson, origin))
	}
	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil {
		t.Fatal(err)
	}
	if got := counts[CountRunsInterrupted] + counts[CountRunsDropped]; got != n {
		t.Errorf("counted %d runs, want %d (%v)", got, n, counts)
	}
	for _, id := range ids {
		if r := f.get(id); r.State != tasks.StateInterruptedDropped {
			t.Fatalf("run %s is %s", id, r.State)
		}
	}
}

// TestSweepRestoredRuns_AnUndecodableRowIsCountedNotFatal: a run row the codec
// cannot read is counted and left as it is, the other runs are still ended, and
// the text the sweep recognises is the text tasks puts in that error today.
func TestSweepRestoredRuns_AnUndecodableRowIsCountedNotFatal(t *testing.T) {
	f := newSweepFx(t)
	ctx := context.Background()
	good := f.put(tasks.StateQueued, sweepPerson, "")
	badID := tasks.RunID("01BADROW0000000000000000AA")
	b := f.st.NewBatch()
	if _, _, err := f.st.ReadForUpdate(ctx, b, taskstore.RunKey(string(badID))); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Set(b, taskstore.RunKey(string(badID)), []byte("not a run record")); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()

	_, err := f.stores.Runs.Get(ctx, badID)
	if err == nil || !isUndecodable(err) {
		t.Fatalf("Get of a bad row = %v: the sweep's text %q no longer matches tasks' error", err, undecodableRunText)
	}
	counts, err := SweepRestoredRuns(ctx, f.deps())
	if err != nil {
		t.Fatalf("a bad row stopped the sweep: %v", err)
	}
	if counts[CountRunsUndecodable] != 1 || counts[CountRunsInterrupted] != 1 {
		t.Errorf("counts = %v, want one undecodable and one interrupted", counts)
	}
	if r := f.get(good); r.State != tasks.StateInterruptedDropped {
		t.Errorf("the good run is %s", r.State)
	}
}

// TestSweepRestoredRuns_AStorageFailureIsFatal: a listing that fails, and a run
// store that cannot be read, stop the sweep: the hooks fail and the boot does not
// serve, so the marker is never written.
func TestSweepRestoredRuns_AStorageFailureIsFatal(t *testing.T) {
	f := newSweepFx(t)
	f.put(tasks.StateQueued, sweepPerson, "")
	d := f.deps()
	d.IDs = func(context.Context) iter.Seq2[string, error] {
		return func(yield func(string, error) bool) { yield("", fmt.Errorf("disk gone")) }
	}
	if _, err := SweepRestoredRuns(context.Background(), d); err == nil {
		t.Error("a failing listing was swallowed")
	}
	if _, err := SweepRestoredRuns(context.Background(), RestoreSweepDeps{}); err == nil {
		t.Error("a sweep with no stores was accepted")
	}
}

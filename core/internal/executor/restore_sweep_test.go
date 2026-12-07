// file: core/internal/executor/restore_sweep_test.go
// version: 0.1.2
// guid: a47c13e9-5b82-4d06-8f1a-d96e0b3c7254
// last-edited: 2026-12-07

package executor

import (
	"cmp"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
	"github.com/falkcorp/mediacore/tasks"
)

// sweepFx is a task store the sweep walks, with the deps it is handed.
type sweepFx struct {
	t      *testing.T
	stores tasks.Stores
	ks     storage.Keyspace
	st     *taskstore.Store
	now    time.Time
	kind   tasks.Kind // the kind put gives a run; "" = gotham.sweep
}

func newSweepFx(t *testing.T) *sweepFx {
	t.Helper()
	stores, ks := bootStores(t, vfs.NewCrashableMem())
	return &sweepFx{t: t, stores: stores, ks: ks, st: taskstore.New(ks), now: time.Date(2026, 11, 28, 9, 0, 0, 0, time.UTC)}
}

func cmpOr(k, def tasks.Kind) tasks.Kind { return cmp.Or(k, def) }

func (f *sweepFx) deps() RestoreSweepDeps {
	return RestoreSweepDeps{Runs: f.stores.Runs, Store: f.st, Now: func() time.Time { return f.now }}
}

func (f *sweepFx) put(state tasks.RunState, actor tasks.Actor, origin string) tasks.RunID {
	f.t.Helper()
	return f.putMode(state, tasks.ModeLive, actor, origin)
}

// putMode is put with the run's mode.
func (f *sweepFx) putMode(state tasks.RunState, mode tasks.Mode, actor tasks.Actor, origin string) tasks.RunID {
	f.t.Helper()
	ctx := context.Background()
	id, err := f.stores.Runs.NewID(ctx)
	if err != nil {
		f.t.Fatal(err)
	}
	rec := tasks.RunRecord{
		ID: id, Kind: cmpOr(f.kind, "gotham.sweep"), Mode: mode, State: state, Actor: actor, Trigger: tasks.TriggerManual,
		Created:  f.now.Add(-time.Hour),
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
// cannot read is counted and left as it is, and the other runs are still ended.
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
	if !errors.Is(err, tasks.ErrRunMalformed) {
		t.Fatalf("Get of a bad row = %v, want tasks.ErrRunMalformed", err)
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
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if _, err := SweepRestoredRuns(ctx, f.deps()); err == nil {
		t.Error("a failing listing was swallowed")
	}
	d := f.deps()
	d.Runs = failingGet{RunStore: d.Runs}
	if _, err := SweepRestoredRuns(context.Background(), d); err == nil {
		t.Error("a run store that cannot be read was swallowed")
	}
	if _, err := SweepRestoredRuns(context.Background(), RestoreSweepDeps{}); err == nil {
		t.Error("a sweep with no stores was accepted")
	}
}

// failingGet is a run store whose reads fail with a storage error.
type failingGet struct{ tasks.RunStore }

func (failingGet) Get(context.Context, tasks.RunID) (tasks.RunRecord, error) {
	return tasks.RunRecord{}, fmt.Errorf("disk gone")
}

// rawSet writes value at key through a batch that records the guard
// precondition a run/ key needs, below the run store's own validation: it is
// how a row the store would refuse is put into the keyspace, as an archive can.
func (f *sweepFx) rawSet(key, value []byte) {
	f.t.Helper()
	ctx := context.Background()
	b := f.st.NewBatch()
	defer func() { _ = b.Close() }()
	if _, _, err := f.st.ReadForUpdate(ctx, b, key); err != nil {
		f.t.Fatal(err)
	}
	if err := f.st.Set(b, key, value); err != nil {
		f.t.Fatal(err)
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		f.t.Fatal(err)
	}
}

// rawIndexSet writes index keys (no guard) with a nil value, as a forged archive can.
func (f *sweepFx) rawIndexSet(keys ...[]byte) {
	f.t.Helper()
	b := f.st.NewBatch()
	defer func() { _ = b.Close() }()
	for _, k := range keys {
		if err := f.st.Set(b, k, nil); err != nil {
			f.t.Fatal(err)
		}
	}
	if err := b.Commit(context.Background(), storage.Sync); err != nil {
		f.t.Fatal(err)
	}
}

// rawRow is the stored bytes of a run row.
func (f *sweepFx) rawRow(id tasks.RunID) []byte {
	f.t.Helper()
	v, found, err := f.st.Get(context.Background(), taskstore.RunKey(string(id)))
	if err != nil || !found {
		f.t.Fatalf("raw row %s: %v %v", id, found, err)
	}
	return v
}

// forge returns row with its members edited: the codec's envelope is one tag
// byte and a JSON object.
func forge(t *testing.T, row []byte, edit func(m map[string]any)) []byte {
	t.Helper()
	var m map[string]any
	if err := json.Unmarshal(row[1:], &m); err != nil {
		t.Fatal(err)
	}
	edit(m)
	body, err := json.Marshal(m)
	if err != nil {
		t.Fatal(err)
	}
	return append([]byte{row[0]}, body...)
}

// indexKeys is every key of the queue and the three indexes, as strings.
func (f *sweepFx) indexKeys() map[string]bool {
	f.t.Helper()
	out := map[string]bool{}
	for _, prefix := range [][]byte{taskstore.QueuePrefix(), taskstore.StateIndexPrefix(""), taskstore.DoneIndexPrefix(),
		keys.Prefix(keys.Str("ix"), keys.Str("kind"))} {
		for kv, err := range f.st.Scan(context.Background(), prefix, nil, 0) {
			if err != nil {
				f.t.Fatal(err)
			}
			out[string(kv.Key)] = true
		}
	}
	return out
}

// TestSweepRestoredRuns_ARowThatCannotBeRewrittenIsCountedNotFatal: a row that
// decodes but that the store refuses to rewrite under its key (it names another
// run's ID, or no kind) and a key under run/ that is not a run key do not stop the
// sweep: each is counted with the undecodable rows, none of them keeps an index
// entry, and the run next to them is still ended.
func TestSweepRestoredRuns_ARowThatCannotBeRewrittenIsCountedNotFatal(t *testing.T) {
	f := newSweepFx(t)
	good := f.put(tasks.StateQueued, sweepPerson, "")
	donor := f.put(tasks.StateQueued, sweepPerson, "")
	other := f.put(tasks.StateQueued, sweepPerson, "") // the row the mismatched one is a copy of
	otherRow := f.rawRow(other)

	// A row stored at another run's key: its embedded ID is not the key's.
	mismatched := tasks.RunID("01MISMATCH00000000000000AA")
	f.rawSet(taskstore.RunKey(string(mismatched)), otherRow)
	f.rawIndexSet(taskstore.StateIndexKey("queued", string(mismatched)), taskstore.KindIndexKey("gotham.sweep", string(mismatched)),
		taskstore.QueueKey(255, f.now, string(mismatched)))
	// A queued row that names no kind.
	kindless := tasks.RunID("01KINDLESS00000000000000AA")
	f.rawSet(taskstore.RunKey(string(kindless)), forge(t, otherRow, func(m map[string]any) { m["ID"] = string(kindless); m["Kind"] = "" }))
	f.rawIndexSet(taskstore.StateIndexKey("queued", string(kindless)), taskstore.KindIndexKey("", string(kindless)),
		taskstore.QueueKey(255, f.now, string(kindless)))
	// A key under run/ that does not split into segments at all.
	f.rawSet(append(taskstore.RunPrefix(), 0xff, 0xff), otherRow)

	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil {
		t.Fatalf("an unrewritable row stopped the sweep: %v", err)
	}
	if counts[CountRunsUndecodable] != 3 || counts[CountRunsInterrupted] != 3 {
		t.Errorf("counts = %v, want 3 undecodable (mismatched ID, no kind, bad key) and 3 interrupted (good, donor, other)", counts)
	}
	for _, id := range []tasks.RunID{good, donor, other} {
		if r := f.get(id); r.State != tasks.StateInterruptedDropped {
			t.Errorf("run %s is %s", id, r.State)
		}
	}
	for k := range f.indexKeys() {
		if strings.Contains(k, string(mismatched)) || strings.Contains(k, string(kindless)) {
			t.Errorf("an unrewritable row kept the index entry %q", k)
		}
	}
	if counts[CountIndexRemoved] != 6 {
		t.Errorf("removed %d index entries, want the 6 forged for the two rows (%v)", counts[CountIndexRemoved], counts)
	}
}

// TestSweepRestoredRuns_ForgedIndexEntriesAreReconciledFromTheRows: index entries
// an archive carries that no row justifies are removed, and entries a row derives
// that the archive lacks are written, so the queue a dispatch pass reads is what
// the rows say. A thousand forged top-priority queue entries cannot fill a pass
// and starve a real run behind them.
func TestSweepRestoredRuns_ForgedIndexEntriesAreReconciledFromTheRows(t *testing.T) {
	f := newSweepFx(t)
	ctx := context.Background()
	done := f.put(tasks.StateSucceeded, sweepPerson, "")
	failed := f.put(tasks.StateFailed, sweepPerson, "")
	const forged = 1200 // above the dispatch pass limit
	var forgedKeys [][]byte
	for i := range forged {
		forgedKeys = append(forgedKeys, taskstore.QueueKey(255, f.now.Add(time.Duration(i)*time.Second), fmt.Sprintf("01FORGED%019d", i)))
	}
	// Queue and state entries that name terminal runs, a done entry at the wrong time,
	// a kind entry under the wrong kind.
	forgedKeys = append(forgedKeys,
		taskstore.QueueKey(255, f.now, string(done)),
		taskstore.StateIndexKey("running", string(done)),
		taskstore.DoneIndexKey(f.now.Add(time.Hour), string(done)),
		taskstore.KindIndexKey("gotham.elsewhere", string(failed)),
		taskstore.StateIndexKey("queued", "01NOROW00000000000000000AA"),
	)
	f.rawIndexSet(forgedKeys...)
	// An entry a row derives that the archive lacks.
	b := f.st.NewBatch()
	if err := f.st.Delete(b, taskstore.StateIndexKey("succeeded", string(done))); err != nil {
		t.Fatal(err)
	}
	if err := f.st.Delete(b, taskstore.DoneIndexKey(f.now.Add(-time.Minute), string(failed))); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()

	counts, err := SweepRestoredRuns(ctx, f.deps())
	if err != nil {
		t.Fatal(err)
	}
	if counts[CountIndexRemoved] != len(forgedKeys) || counts[CountIndexAdded] != 2 {
		t.Errorf("counts = %d removed, %d added, want %d and 2", counts[CountIndexRemoved], counts[CountIndexAdded], len(forgedKeys))
	}
	want := map[string]bool{}
	for _, r := range []tasks.RunRecord{f.get(done), f.get(failed)} {
		for _, k := range [][]byte{taskstore.KindIndexKey(string(r.Kind), string(r.ID)), taskstore.StateIndexKey(string(r.State), string(r.ID)),
			taskstore.DoneIndexKey(r.Finished, string(r.ID))} {
			want[string(k)] = true
		}
	}
	got := f.indexKeys()
	for k := range want {
		if !got[k] {
			t.Errorf("a derived key is missing after the sweep: %q", k)
		}
	}
	for k := range got {
		if !want[k] {
			t.Errorf("an entry no row justifies survived the sweep: %q", k)
		}
	}
	// A real run enqueued after the restore is the front of the queue.
	live := f.put(tasks.StateQueued, sweepPerson, "")
	for r, err := range f.stores.Runs.Queued(ctx) {
		if err != nil || r.ID != live {
			t.Fatalf("the queue's front = %v %v, want %s", r.ID, err, live)
		}
		break
	}
	// A second sweep has nothing to reconcile.
	if again, err := SweepRestoredRuns(ctx, f.deps()); err != nil || again[CountIndexRemoved] != 0 || again[CountIndexAdded] != 0 {
		t.Errorf("a second sweep reconciled again: %v, %v", again, err)
	}
}

// TestSweepRestoredRuns_AStoreTheRealWriterBuiltNeedsNoReconcile pins the sweep's
// copy of the store's derivation of a run's index keys (indexOf, tasks' runIndex):
// runs written in every state by the real store, and runs the sweep itself ends,
// leave nothing for the reconcile to change. A drift between the two copies shows
// here as removals and additions on a store the real writer built.
func TestSweepRestoredRuns_AStoreTheRealWriterBuiltNeedsNoReconcile(t *testing.T) {
	f := newSweepFx(t)
	for _, st := range []tasks.RunState{tasks.StateQueued, tasks.StateWaitingDeps, tasks.StateRunning, tasks.StateStopping,
		tasks.StateInterrupted, tasks.StateInterruptedQuiesced, tasks.StateAwaitingDecision, tasks.StateSucceeded, tasks.StateFailed,
		tasks.StateTimedOut, tasks.StateCanceled, tasks.StateInterruptedDropped} {
		f.put(st, sweepPerson, "")
	}
	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil {
		t.Fatal(err)
	}
	if counts[CountIndexRemoved] != 0 || counts[CountIndexAdded] != 0 {
		t.Errorf("a store the real writer built was reconciled: %v", counts)
	}
}

// TestSweepRestoredRuns_AKindOutsideTheGrammarNamesNoCountFamily: the per-kind
// count families take their name from the archive, so only a kind that parses
// names one; the run is still ended and counted in the family itself.
func TestSweepRestoredRuns_AKindOutsideTheGrammarNamesNoCountFamily(t *testing.T) {
	f := newSweepFx(t)
	id := f.put(tasks.StateQueued, sweepPerson, "")
	f.rawSet(taskstore.RunKey(string(id)), forge(t, f.rawRow(id), func(m map[string]any) { m["Kind"] = "Not A Kind\n<script>" }))
	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil {
		t.Fatal(err)
	}
	if counts[CountRunsInterrupted] != 1 {
		t.Errorf("counts = %v, want the run interrupted", counts)
	}
	for k := range counts {
		if strings.HasPrefix(k, CountRunsInterrupted+".") {
			t.Errorf("a per-kind family %q was named by a kind that does not parse", k)
		}
	}
	if r := f.get(id); r.State != tasks.StateInterruptedDropped {
		t.Errorf("the run is %s", r.State)
	}
}

// TestSweepRestoredRuns_RetiresEveryUndecidedPlan: a succeeded Preview run nobody
// decided carries a reject event and the restore reason as its listing reason,
// whatever its age; a plan already decided, and a Live run, are untouched; a
// second sweep adds no second event.
func TestSweepRestoredRuns_RetiresEveryUndecidedPlan(t *testing.T) {
	f := newSweepFx(t)
	ctx := context.Background()
	fresh := f.putMode(tasks.StateSucceeded, tasks.ModePreview, sweepPerson, "")
	decided := f.putMode(tasks.StateSucceeded, tasks.ModePreview, sweepPerson, "")
	approved := f.get(decided)
	b := f.st.NewBatch()
	if err := f.stores.Runs.AppendEvent(ctx, b, decided, approved.Seq.Event+1, tasks.RunEvent{Event: eventApprove, At: f.now}); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(ctx, storage.Sync); err != nil {
		t.Fatal(err)
	}
	_ = b.Close()
	live := f.put(tasks.StateSucceeded, sweepPerson, "")
	failedPlan := f.putMode(tasks.StateFailed, tasks.ModePreview, sweepPerson, "")

	counts, err := SweepRestoredRuns(ctx, f.deps())
	if err != nil {
		t.Fatal(err)
	}
	if counts[CountPlansRetired] != 1 || counts[CountPlansRetired+".gotham.sweep"] != 1 {
		t.Errorf("counts = %v, want exactly one plan retired", counts)
	}
	if got := f.get(fresh); got.State != tasks.StateSucceeded || got.Reason != "dropped by a restore; run the preview again" {
		t.Errorf("the plan is %s %q: the listing must say why it is no longer approvable", got.State, got.Reason)
	}
	for _, id := range []tasks.RunID{decided, live, failedPlan} {
		if got := f.get(id); got.Reason != "" {
			t.Errorf("run %s was given the reason %q", id, got.Reason)
		}
	}
	rejects := func(id tasks.RunID) (n int) {
		for p, err := range f.stores.Runs.Pages(ctx, id, tasks.PageQuery{Page: tasks.PageEvents, Limit: 100}) {
			if err != nil {
				t.Fatal(err)
			}
			if p.Event.Event == eventReject {
				n++
				if p.Event.Reason != ReasonRestorePlanDropped {
					t.Errorf("the reject event's reason is %q", p.Event.Reason)
				}
			}
		}
		return n
	}
	if rejects(fresh) != 1 || rejects(decided) != 0 || rejects(live) != 0 {
		t.Errorf("reject events: plan %d, decided plan %d, live run %d, want 1, 0, 0", rejects(fresh), rejects(decided), rejects(live))
	}
	if again, err := SweepRestoredRuns(ctx, f.deps()); err != nil || len(again) != 0 || rejects(fresh) != 1 {
		t.Errorf("a second sweep = %v, %v with %d reject events", again, err, rejects(fresh))
	}
}

// TestApprove_APlanTheRestoreSweptIsRefusedWithItsReason: a plan taken before a
// restore, whatever the archive it came back in, is not approvable after the
// sweep: the approval is refused with the reason the listing shows and starts
// nothing, while a plan taken after the restore is approved as ever.
func TestApprove_APlanTheRestoreSweptIsRefusedWithItsReason(t *testing.T) {
	log := &applyLog{}
	h := newHarness(t, []tasks.Definition{fixerDef(log)}, withPrincipal)
	gordon := asUser("gordon", scopeApprov, scopeRun, scopeArkManage)
	before := h.plan()

	if _, err := SweepRestoredRuns(context.Background(), RestoreSweepDeps{Runs: h.stores.Runs, Store: taskstore.New(h.ks)}); err != nil {
		t.Fatal(err)
	}
	err := h.x.Approve(gordon, before, tasks.ApproveRequest{Rows: inmates})
	if !isErr(err, tasks.ErrPlanRejected) || !strings.Contains(err.Error(), "dropped by a restore; run the preview again") {
		t.Fatalf("approve of a plan from before the restore: %v, want tasks.ErrPlanRejected naming the restore", err)
	}
	if got, gerr := h.stores.Runs.Get(context.Background(), before); gerr != nil || got.Reason != "dropped by a restore; run the preview again" {
		t.Errorf("the plan's listing reason = %q, %v", got.Reason, gerr)
	}
	if n := len(h.applyRuns(before)); n != 0 || len(log.got()) != 0 {
		t.Fatalf("%d apply runs and %v rows applied for a swept plan", n, log.got())
	}
	after := h.plan()
	if err := h.x.Approve(gordon, after, tasks.ApproveRequest{Rows: inmates}); err != nil {
		t.Fatalf("approve of a plan taken after the restore: %v", err)
	}
}

// TestCheckPlan_ARecordFinishedInTheFutureIsRefused: a plan whose Finished is
// ahead of the executor's clock has a negative age, which passes any MaxPlanAge;
// it is refused as an invalid plan instead.
func TestCheckPlan_ARecordFinishedInTheFutureIsRefused(t *testing.T) {
	var skew atomic.Int64
	log := &applyLog{}
	h := newHarness(t, []tasks.Definition{fixerDef(log)}, func(o *Options) {
		withPrincipal(o)
		o.Now = func() time.Time { return time.Now().Add(time.Duration(skew.Load())) }
	})
	gordon := asUser("gordon", scopeApprov, scopeRun, scopeArkManage)
	plan := h.plan()
	skew.Store(int64(-time.Hour)) // the clock now reads an hour before the plan finished
	if err := h.x.Approve(gordon, plan, tasks.ApproveRequest{Rows: inmates}); !isErr(err, tasks.ErrPlanInvalid) {
		t.Fatalf("approve of a plan that finished an hour from now: %v, want tasks.ErrPlanInvalid", err)
	}
	if n := len(h.applyRuns(plan)); n != 0 {
		t.Fatalf("%d apply runs of a plan from the future", n)
	}
}

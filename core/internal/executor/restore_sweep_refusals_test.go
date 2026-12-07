// file: core/internal/executor/restore_sweep_refusals_test.go
// version: 0.1.2
// guid: 9e4b1d7a-3c6f-4a82-b5d0-71f8e2a4c963
// last-edited: 2026-12-07

package executor

import (
	"context"
	"fmt"
	"iter"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/internal/taskstore"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/keys"
	"github.com/falkcorp/mediacore/tasks"
)

// planFx is a harness that took one plan (a succeeded Preview run) and whose
// executor is stopped, so the sweep runs on a quiet store as it does at boot.
func planFx(t *testing.T) (*harness, *sweepFx, tasks.RunID) {
	t.Helper()
	h := newHarness(t, []tasks.Definition{fixerDef(&applyLog{})}, withPrincipal)
	plan := h.plan()
	if err := h.x.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	f := &sweepFx{t: t, stores: h.stores, ks: h.ks, st: taskstore.New(h.ks), now: time.Now(), kind: relocate}
	return h, f, plan
}

// rawBlind writes value at a key that has no guard (a page, an index entry).
func (f *sweepFx) rawBlind(key, value []byte) {
	f.t.Helper()
	b := f.st.NewBatch()
	defer func() { _ = b.Close() }()
	if err := f.st.Set(b, key, value); err != nil {
		f.t.Fatal(err)
	}
	if err := b.Commit(context.Background(), storage.Sync); err != nil {
		f.t.Fatal(err)
	}
}

// events lists a run's event pages as seq to event name.
func (f *sweepFx) events(id tasks.RunID) map[uint64]string {
	f.t.Helper()
	out := map[uint64]string{}
	for p, err := range f.stores.Runs.Pages(context.Background(), id, tasks.PageQuery{Page: tasks.PageEvents, Limit: 1000}) {
		if err != nil {
			f.t.Fatalf("events of %s: %v", id, err)
		}
		out[p.Seq] = p.Event.Event
	}
	return out
}

// TestApprove_ARowPlantedUnderAnotherKeyIsNotApprovable (a): the archive carries
// a copy of an undecided plan's row under a second key, so that the copy is not
// the row the sweep retires. Every reader refuses it by name (it names a run
// other than its key's), so the approval through the second key fails; the
// approval through the real key fails as the restore's rule says; and no run
// applies either.
//
// The choice made: the readers refuse such a row (tasks.ErrRunMalformed from
// decodeRun, the one place every run read decodes), and checkPlan refuses a
// record that is not the run it asked for. The sweep does not quarantine
// (move or delete) what it cannot rewrite: the row is evidence an operator may
// need, a delete cannot be undone, and a refusal in the reader costs one
// comparison per read and covers a store the sweep never ran over as well.
func TestApprove_ARowPlantedUnderAnotherKeyIsNotApprovable(t *testing.T) {
	h, f, plan := planFx(t)
	planted := tasks.RunID("01PLANTED00000000000000AAAA")
	plantedRow := f.rawRow(plan)
	f.rawSet(taskstore.RunKey(string(planted)), plantedRow)
	f.rawIndexSet(taskstore.StateIndexKey("succeeded", string(planted)), taskstore.KindIndexKey(relocate, string(planted)))

	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil {
		t.Fatal(err)
	}
	if counts[CountRunsUndecodable] != 1 || counts[CountPlansRetired] != 1 {
		t.Errorf("counts = %v, want the planted row undecodable and the real plan retired", counts)
	}
	if _, err := h.stores.Runs.Get(context.Background(), planted); !isErr(err, tasks.ErrRunMalformed) {
		t.Errorf("Get of the planted row = %v, want ErrRunMalformed", err)
	}

	h2 := h.reboot([]tasks.Definition{fixerDef(&applyLog{})}, withPrincipal)
	gordon := asUser("gordon", scopeApprov, scopeRun, scopeArkManage)
	if err := h2.x.Approve(gordon, planted, tasks.ApproveRequest{Rows: inmates}); !isErr(err, tasks.ErrRunMalformed) {
		t.Fatalf("approve through the planted key: %v, want ErrRunMalformed", err)
	}
	if err := h2.x.Approve(gordon, plan, tasks.ApproveRequest{Rows: inmates}); !isErr(err, tasks.ErrPlanRejected) {
		t.Fatalf("approve through the real key: %v, want tasks.ErrPlanRejected", err)
	}
	// The listing yields the planted row as an error (as it does an undecodable one)
	// and goes on; no run names either plan.
	for r, err := range h2.stores.Runs.List(context.Background(), tasks.RunQuery{}) {
		if err != nil {
			if !isErr(err, tasks.ErrRunMalformed) {
				t.Fatalf("list: %v", err)
			}
			continue
		}
		if r.PlanRef == plan || r.PlanRef == planted {
			t.Fatalf("run %s applies a restored plan", r.ID)
		}
	}
	// The planted row is still there, unread and unrewritten.
	if string(f.rawRow(planted)) != string(plantedRow) {
		t.Fatal("the planted row was changed or removed")
	}
}

// lyingRuns serves the record of one run for any Get, as a RunStore that did
// not check the ID against the key would.
type lyingRuns struct {
	tasks.RunStore
	rec tasks.RunRecord
}

func (l lyingRuns) Get(context.Context, tasks.RunID) (tasks.RunRecord, error) { return l.rec, nil }

// TestCheckPlan_ARecordThatNamesAnotherRunIsRefused (a, the second layer): a run
// store that serves a stale, undecided plan for the key of a different run is
// not trusted: checkPlan refuses a record whose ID is not the plan it asked for.
func TestCheckPlan_ARecordThatNamesAnotherRunIsRefused(t *testing.T) {
	h := newHarness(t, []tasks.Definition{fixerDef(&applyLog{})}, withPrincipal)
	plan := h.plan()
	rec := h.get(plan)
	if err := h.x.Shutdown(context.Background()); err != nil {
		t.Fatal(err)
	}
	h2 := h.reboot([]tasks.Definition{fixerDef(&applyLog{})}, func(o *Options) {
		withPrincipal(o)
		o.NewBatch = taskstore.New(h.ks).NewBatch
		o.Stores.Runs = lyingRuns{RunStore: o.Stores.Runs, rec: rec}
	})
	err := h2.x.Approve(asUser("gordon", scopeApprov, scopeRun, scopeArkManage), "01SOMEOTHERRUN00000000000", tasks.ApproveRequest{Rows: inmates})
	if !isErr(err, tasks.ErrPlanInvalid) || !strings.Contains(err.Error(), "names run") {
		t.Fatalf("approve through a store that lies about the ID: %v, want tasks.ErrPlanInvalid naming the mismatch", err)
	}
}

// TestSweepRestoredRuns_APlanWhoseDecisionCannotBeReadIsCountedAndRefused (b):
// a succeeded Preview whose event pages do not decode cannot be told decided from
// undecided, so the sweep cannot retire it. It is counted with the unreadable
// rows, logged, left without index entries, and does not stop the sweep: the run
// beside it is still ended and the restore serves. It is inert because the
// approval reads the same pages before it does anything else, so the executor's
// own code refuses it with the read error; the cell restarts an executor over
// the store and asks.
func TestSweepRestoredRuns_APlanWhoseDecisionCannotBeReadIsCountedAndRefused(t *testing.T) {
	h, f, plan := planFx(t)
	queued := f.put(tasks.StateQueued, sweepPerson, "")
	f.rawBlind(taskstore.PageKey(string(plan), taskstore.PageEvents, taskstore.SeqSeg(900)), []byte("not an event"))

	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil {
		t.Fatalf("a plan whose pages do not read stopped the sweep: %v", err)
	}
	if counts[CountRunsUndecodable] != 1 || counts[CountPlansRetired] != 0 || counts[CountRunsInterrupted] != 1 {
		t.Errorf("counts = %v, want the plan counted undecodable, not retired, and the queued run interrupted", counts)
	}
	if r := f.get(queued); r.State != tasks.StateInterruptedDropped {
		t.Errorf("the run beside it is %s", r.State)
	}
	for k := range f.indexKeys() {
		if strings.Contains(k, string(plan)) {
			t.Errorf("the unread plan kept the index entry %q", k)
		}
	}
	h2 := h.reboot([]tasks.Definition{fixerDef(&applyLog{})}, withPrincipal)
	if err := h2.x.Approve(asUser("gordon", scopeApprov, scopeRun, scopeArkManage), plan, tasks.ApproveRequest{Rows: inmates}); !isErr(err, tasks.ErrRunMalformed) {
		t.Fatalf("approve of the plan whose decision cannot be read: %v, want ErrRunMalformed", err)
	}
}

// planWriteRefused is a run store whose writes to one run are refused as malformed,
// as the store's record validation refuses a row it will not rewrite. row refuses
// the row write (Transition), event refuses the event write (AppendEvent).
type planWriteRefused struct {
	tasks.RunStore
	id         tasks.RunID
	row, event bool
}

func (r planWriteRefused) Transition(ctx context.Context, b *storage.Batch, id tasks.RunID, want tasks.Expect, next tasks.RunRecord) error {
	if r.row && id == r.id {
		return fmt.Errorf("%w: the row write is refused", tasks.ErrRunMalformed)
	}
	return r.RunStore.Transition(ctx, b, id, want, next)
}

func (r planWriteRefused) AppendEvent(ctx context.Context, b *storage.Batch, id tasks.RunID, seq uint64, ev tasks.RunEvent) error {
	if r.event && id == r.id {
		return fmt.Errorf("%w: the event write is refused", tasks.ErrRunMalformed)
	}
	return r.RunStore.AppendEvent(ctx, b, id, seq, ev)
}

// TestSweepRestoredRuns_AZeroFinishPlanIsRetiredByItsEventAlone (b, refined): an
// archive can carry an undecided plan whose row the store's validation will not
// rewrite (a terminal run with no finish time). A boot that failed on it would
// fail on every restart, and the one remedy would be another restore, so the
// plan is ended another way: the reject event alone, written on its own page
// without the row. The sweep succeeds, the plan has its decision with the
// restore's reason, the row is as the archive had it, the plan is counted
// retired, and a second sweep finds it decided and changes nothing.
func TestSweepRestoredRuns_AZeroFinishPlanIsRetiredByItsEventAlone(t *testing.T) {
	_, f, plan := planFx(t)
	ctx := context.Background()
	f.rawSet(taskstore.RunKey(string(plan)), forge(t, f.rawRow(plan), func(m map[string]any) {
		m["Finished"] = "0001-01-01T00:00:00Z"
	}))
	row := string(f.rawRow(plan))

	counts, err := SweepRestoredRuns(ctx, f.deps())
	if err != nil {
		t.Fatalf("a plan whose row cannot be rewritten stopped the sweep: %v", err)
	}
	if counts[CountPlansRetired] != 1 || counts[CountRunsUndecodable] != 0 {
		t.Errorf("counts = %v, want the plan retired and nothing undecodable", counts)
	}
	ev, decided, err := planVerdict(ctx, f.stores.Runs, plan)
	if err != nil || !decided || ev.Event != eventReject || ev.Reason != ReasonRestorePlanDropped {
		t.Fatalf("the plan's verdict = %+v decided %v err %v, want the restore's reject", ev, decided, err)
	}
	if string(f.rawRow(plan)) != row {
		t.Error("the row the store refuses to rewrite was changed")
	}
	again, err := SweepRestoredRuns(ctx, f.deps())
	if err != nil || again[CountPlansRetired] != 0 {
		t.Errorf("a second sweep = %v, %v, want nothing more to retire", again, err)
	}
}

// TestSweepRestoredRuns_ARefusedRowWriteLeavesTheApprovalRefusedByTheReject (b,
// refined): the same fallback on a plan the age checks would let through (its
// finish time is now), so the approval's refusal can only come from the reject
// event: tasks.ErrPlanRejected naming the restore's reason, through an executor
// restarted over the store.
func TestSweepRestoredRuns_ARefusedRowWriteLeavesTheApprovalRefusedByTheReject(t *testing.T) {
	h, f, plan := planFx(t)
	d := f.deps()
	d.Runs = planWriteRefused{RunStore: d.Runs, id: plan, row: true}
	counts, err := SweepRestoredRuns(context.Background(), d)
	if err != nil || counts[CountPlansRetired] != 1 {
		t.Fatalf("sweep = %v, %v, want the plan retired by its event", counts, err)
	}
	h2 := h.reboot([]tasks.Definition{fixerDef(&applyLog{})}, withPrincipal)
	err = h2.x.Approve(asUser("gordon", scopeApprov, scopeRun, scopeArkManage), plan, tasks.ApproveRequest{Rows: inmates})
	if !isErr(err, tasks.ErrPlanRejected) || !strings.Contains(err.Error(), ReasonRestorePlanDropped) {
		t.Fatalf("approve of the plan whose row was refused: %v, want tasks.ErrPlanRejected with the restore's reason", err)
	}
}

// TestSweepRestoredRuns_TheBootFailsClosedWhenAnUndecidedPlanCannotBeRetired (b,
// refined): a plan nobody has decided is approvable by its state, so when the
// store refuses both writes that end it (the row, then the reject event on its
// own) the sweep returns the error naming the plan and the hook that runs it
// fails: the boot does not serve. Nothing was written for the plan.
func TestSweepRestoredRuns_TheBootFailsClosedWhenAnUndecidedPlanCannotBeRetired(t *testing.T) {
	_, f, plan := planFx(t)
	before := f.events(plan)
	d := f.deps()
	d.Runs = planWriteRefused{RunStore: d.Runs, id: plan, row: true, event: true}

	counts, err := SweepRestoredRuns(context.Background(), d)
	if err == nil || !strings.Contains(err.Error(), string(plan)) || !isErr(err, tasks.ErrRunMalformed) {
		t.Fatalf("a plan whose two writes are refused = %v (counts %v), want the sweep to fail naming it", err, counts)
	}
	if after := f.events(plan); !maps.Equal(before, after) {
		t.Errorf("the failed pass wrote events for the plan: before %v, after %v", before, after)
	}
}

// TestSweepRestoredRuns_AKeyBelowTheRunRowsIsNeverSweptAsARun (a): the run rows are
// found by their keys, and only run/<id> is a run row's key. An archive can carry
// run/<id>/<id>, whose last segment names a live run, and run/<x>/<id>, whose
// last segment names no row. Neither is a run: each is counted undecodable and
// left, the live run is swept once (an earlier version listed it twice, and the
// two workers' compare-and-set made the boot fail on some runs), and the sweep
// succeeds every time.
func TestSweepRestoredRuns_AKeyBelowTheRunRowsIsNeverSweptAsARun(t *testing.T) {
	for range 20 { // the double listing lost the race on some runs, not all
		f := newSweepFx(t)
		live := f.put(tasks.StateRunning, sweepPerson, "")
		row := f.rawRow(live)
		dup := keys.Join(keys.Str("run"), keys.Str(string(live)), keys.Str(string(live)))
		orphan := keys.Join(keys.Str("run"), keys.Str("joker"), keys.Str("01NOROW000000000000000AAAA"))
		f.rawSet(dup, row)
		f.rawSet(orphan, row)

		counts, err := SweepRestoredRuns(context.Background(), f.deps())
		if err != nil {
			t.Fatalf("a key below the run rows stopped the sweep: %v", err)
		}
		if counts[CountRunsUndecodable] != 2 || counts[CountRunsInterrupted] != 1 {
			t.Fatalf("counts = %v, want the two keys undecodable and the live run interrupted once", counts)
		}
		if r := f.get(live); r.State != tasks.StateInterruptedDropped {
			t.Fatalf("the live run is %s", r.State)
		}
		for _, k := range [][]byte{dup, orphan} {
			if v, found, err := f.st.Get(context.Background(), k); err != nil || !found || string(v) != string(row) {
				t.Fatalf("the planted key %q was changed or removed (found %v, err %v)", k, found, err)
			}
		}
	}
}

// TestSweepRestoredRuns_AnUnknownStateIsEndedNotRefused (b): a row in a state the
// store does not know is not terminal, so the sweep ends it like any run that
// was in flight, and the row the store rewrites is valid.
func TestSweepRestoredRuns_AnUnknownStateIsEndedNotRefused(t *testing.T) {
	f := newSweepFx(t)
	id := f.put(tasks.StateRunning, sweepPerson, "")
	f.rawSet(taskstore.RunKey(string(id)), forge(t, f.rawRow(id), func(m map[string]any) { m["State"] = "gotham_unknown" }))
	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil {
		t.Fatalf("an unknown state stopped the sweep: %v", err)
	}
	if r := f.get(id); r.State != tasks.StateInterruptedDropped || counts[CountRunsInterrupted] != 1 {
		t.Errorf("the run is %s, counts %v, want it ended and counted", r.State, counts)
	}
}

// TestSweepRestoredRuns_ACollidingEventSeqKeepsTheRunsHistory (b): a row whose
// event counter is behind the events it has (an archive can carry that) must not
// have the sweep's event overwrite one of them: the event goes one past the last
// the run has, the counter follows, the earlier events are intact, and the plan
// is retired / the run ended as for any other row.
func TestSweepRestoredRuns_ACollidingEventSeqKeepsTheRunsHistory(t *testing.T) {
	_, f, plan := planFx(t)
	queued := f.put(tasks.StateQueued, sweepPerson, "")
	// A queued run with an event at the seq the sweep would use.
	f.rawBlind(taskstore.PageKey(string(queued), taskstore.PageEvents, taskstore.SeqSeg(1)), mustEncodeEvent(t, "start"))
	before := f.events(plan)
	if len(before) == 0 {
		t.Fatal("the plan has no events to collide with")
	}
	// The plan's counter forged behind its events.
	f.rawSet(taskstore.RunKey(string(plan)), forge(t, f.rawRow(plan), func(m map[string]any) { m["Seq"] = map[string]any{"Event": 0} }))

	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil {
		t.Fatalf("a colliding seq stopped the sweep: %v", err)
	}
	if counts[CountPlansRetired] != 1 || counts[CountRunsInterrupted] != 1 || counts[CountRunsUndecodable] != 0 {
		t.Errorf("counts = %v, want the plan retired and the run ended, nothing undecodable", counts)
	}
	after := f.events(plan)
	var top uint64
	for seq, name := range before {
		top = max(top, seq)
		if after[seq] != name {
			t.Errorf("event %d of the plan was %q, is now %q", seq, name, after[seq])
		}
	}
	if after[top+1] != eventReject || len(after) != len(before)+1 {
		t.Errorf("the plan's events are %v, want the old ones and a reject at %d", after, top+1)
	}
	if got := f.get(plan).Seq.Event; got != top+1 {
		t.Errorf("the plan's event counter is %d, want %d", got, top+1)
	}
	ev := f.events(queued)
	if ev[1] != "start" || ev[2] != "restore" || len(ev) != 2 {
		t.Errorf("the queued run's events are %v, want its own at 1 and the restore's at 2", ev)
	}
}

func mustEncodeEvent(t *testing.T, name string) []byte {
	t.Helper()
	// A real event row: a throwaway run's, written by the store, read back raw.
	f := newSweepFx(t)
	id := f.put(tasks.StateQueued, sweepPerson, "")
	b := f.st.NewBatch()
	defer func() { _ = b.Close() }()
	if err := f.stores.Runs.AppendEvent(context.Background(), b, id, 1, tasks.RunEvent{Event: name, At: f.now}); err != nil {
		t.Fatal(err)
	}
	if err := b.Commit(context.Background(), storage.Sync); err != nil {
		t.Fatal(err)
	}
	v, found, err := f.st.Get(context.Background(), taskstore.PageKey(string(id), taskstore.PageEvents, taskstore.SeqSeg(1)))
	if err != nil || !found {
		t.Fatalf("raw event: %v %v", found, err)
	}
	return v
}

// failingTransition is a run store whose writes fail with a storage error.
type failingTransition struct{ tasks.RunStore }

func (failingTransition) Transition(context.Context, *storage.Batch, tasks.RunID, tasks.Expect, tasks.RunRecord) error {
	return fmt.Errorf("disk gone")
}

// TestSweepRestoredRuns_AStorageErrorOnAWriteIsStillFatal (b): the counted
// refusals are facts about a row. A failure of the store itself, here on the
// rewrite of an ordinary run, stops the sweep, so the hook fails and the boot
// does not serve.
func TestSweepRestoredRuns_AStorageErrorOnAWriteIsStillFatal(t *testing.T) {
	f := newSweepFx(t)
	f.put(tasks.StateQueued, sweepPerson, "")
	d := f.deps()
	d.Runs = failingTransition{RunStore: d.Runs}
	if _, err := SweepRestoredRuns(context.Background(), d); err == nil || !strings.Contains(err.Error(), "disk gone") {
		t.Fatalf("a failing write = %v, want the storage error", err)
	}
}

// TestSweepRestoredRuns_ANonTerminalRowWithUndecodablePagesIsInert: the rule for
// a run that was in flight is that it leaves the sweep unable to run or to be
// served as live, whatever its event pages hold. Here a queued run, a running
// run and a run awaiting a decision each carry an event page that does not
// decode, so the sweep cannot extend their history. Chosen: (i), the row write
// alone, guarded by the row's compare-and-set, which ends each (the same state,
// reason and finish time as any other restored run, no restore event). Not (ii),
// a quarantine key: it would need every reader, index, dispatcher and resume
// path taught to skip a new key family, and the row is the evidence an operator
// reads, in place. After the sweep and a restart of the executor over the store:
// no run is queued or unfinished, none was dispatched or resumed, none can be
// decided and none can be approved.
func TestSweepRestoredRuns_ANonTerminalRowWithUndecodablePagesIsInert(t *testing.T) {
	log := &applyLog{}
	h, f, _ := planFx(t)
	var live []tasks.RunID
	for _, st := range []tasks.RunState{tasks.StateQueued, tasks.StateRunning, tasks.StateAwaitingDecision} {
		id := f.put(st, sweepPerson, "")
		f.rawBlind(taskstore.PageKey(string(id), taskstore.PageEvents, taskstore.SeqSeg(900)), []byte("not an event"))
		live = append(live, id)
	}

	counts, err := SweepRestoredRuns(context.Background(), f.keyedDeps("restore:alfred:seq:3"))
	if err != nil {
		t.Fatalf("event pages that do not read stopped the sweep: %v", err)
	}
	if counts[CountRunsEndedNoEvent] != 3 || counts[CountRunsInterrupted] != 3 {
		t.Errorf("counts = %v, want 3 ended without their event and counted interrupted", counts)
	}
	// A re-run under the same key (the hook runs again after a crash) reports the
	// same counts: the row-only write staged each run's tally record like the
	// event-bearing one.
	if again, err := SweepRestoredRuns(context.Background(), f.keyedDeps("restore:alfred:seq:3")); err != nil ||
		again[CountRunsEndedNoEvent] != 3 || again[CountRunsInterrupted] != 3 {
		t.Errorf("a keyed re-run = %v, %v, want the first call's 3 and 3", again, err)
	}
	for _, id := range live {
		if r := f.get(id); r.State != tasks.StateInterruptedDropped || r.Reason != ReasonRestoreInterrupted || r.Finished.IsZero() {
			t.Errorf("run %s is %s %q finished %v, want interrupted_dropped with the restore reason", id, r.State, r.Reason, r.Finished)
		}
	}

	// A restart over the store: its resume sweep and dispatcher see what is there.
	h2 := h.reboot([]tasks.Definition{fixerDef(log)}, withPrincipal)
	time.Sleep(300 * time.Millisecond)
	gordon := asUser("gordon", scopeApprov, scopeRun, scopeArkManage)
	for _, id := range live {
		if r := h2.get(id); r.State != tasks.StateInterruptedDropped || r.Attempt != 0 {
			t.Errorf("run %s is %s attempt %d after the restart: dispatched or resumed", id, r.State, r.Attempt)
		}
		if err := h2.x.Decide(gordon, id, tasks.DecideResume); err == nil {
			t.Errorf("run %s could be decided after the sweep", id)
		}
		if err := h2.x.Approve(gordon, id, tasks.ApproveRequest{Rows: inmates}); err == nil {
			t.Errorf("run %s could be approved after the sweep", id)
		}
	}
	for _, seq := range []func() iter.Seq2[tasks.RunRecord, error]{
		func() iter.Seq2[tasks.RunRecord, error] { return h2.stores.Runs.Queued(context.Background()) },
		func() iter.Seq2[tasks.RunRecord, error] { return h2.stores.Runs.Unfinished(context.Background()) },
	} {
		for r, err := range seq() {
			if err != nil {
				t.Fatal(err)
			}
			if slices.Contains(live, r.ID) {
				t.Errorf("run %s is still in a dispatch or resume listing", r.ID)
			}
		}
	}
	if got := log.got(); len(got) != 0 {
		t.Errorf("rows applied for a swept run: %v", got)
	}
}

// refusingRowWrite is a run store that accepts the sweep's event-bearing move
// but refuses the row-only move with a validation refusal, as a store whose
// record validation rejected the ending would.
type refusingRowWrite struct {
	tasks.RunStore
}

func (r refusingRowWrite) Transition(context.Context, *storage.Batch, tasks.RunID, tasks.Expect, tasks.RunRecord) error {
	return fmt.Errorf("%w: refused", tasks.ErrRunMalformed)
}

// TestSweepRestoredRuns_TheBootFailsClosedWhenARunCannotBeNeutralised: when
// neither write that ends a run in flight is accepted (here the store refuses
// every move of the row as malformed), the sweep returns an error and so the
// hook fails and the boot does not serve. A run in flight is never counted and
// left.
func TestSweepRestoredRuns_TheBootFailsClosedWhenARunCannotBeNeutralised(t *testing.T) {
	f := newSweepFx(t)
	id := f.put(tasks.StateRunning, sweepPerson, "")
	d := f.deps()
	d.Runs = refusingRowWrite{RunStore: d.Runs}
	if _, err := SweepRestoredRuns(context.Background(), d); err == nil || !strings.Contains(err.Error(), string(id)) {
		t.Fatalf("a run that cannot be ended = %v, want the sweep to fail naming it", err)
	}
	if r := f.get(id); r.State != tasks.StateRunning {
		t.Fatalf("setup: the run is %s", r.State)
	}
}

// file: core/internal/executor/restore_sweep_refusals_test.go
// version: 0.1.0
// guid: 9e4b1d7a-3c6f-4a82-b5d0-71f8e2a4c963
// last-edited: 2026-11-28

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
	gordon := asUser("gordon", scopeApprov, scopeRun)
	if err := h2.x.Approve(gordon, planted, tasks.ApproveRequest{Rows: inmates}); !isErr(err, tasks.ErrRunMalformed) {
		t.Fatalf("approve through the planted key: %v, want ErrRunMalformed", err)
	}
	if err := h2.x.Approve(gordon, plan, tasks.ApproveRequest{Rows: inmates}); !isErr(err, ErrPlanRejected) {
		t.Fatalf("approve through the real key: %v, want ErrPlanRejected", err)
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
	err := h2.x.Approve(asUser("gordon", scopeApprov, scopeRun), "01SOMEOTHERRUN00000000000", tasks.ApproveRequest{Rows: inmates})
	if !isErr(err, ErrPlanInvalid) || !strings.Contains(err.Error(), "names run") {
		t.Fatalf("approve through a store that lies about the ID: %v, want ErrPlanInvalid naming the mismatch", err)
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
	if err := h2.x.Approve(asUser("gordon", scopeApprov, scopeRun), plan, tasks.ApproveRequest{Rows: inmates}); !isErr(err, tasks.ErrRunMalformed) {
		t.Fatalf("approve of the plan whose decision cannot be read: %v, want ErrRunMalformed", err)
	}
}

// TestSweepRestoredRuns_TheBootFailsClosedWhenAnUndecidedPlanCannotBeRetired (b,
// refined): a plan nobody has decided is approvable by its state, so the sweep
// has to retire it or the boot must not serve. Here the plan's row carries a zero
// finish time, which the store's record validation refuses to rewrite, so the
// reject event cannot be written: the sweep returns the error naming the plan,
// and the hook that runs it fails. Counting the plan and leaving it, which an
// earlier version did, left an approvable plan whose refusal rested on the finish
// time alone. The plan is still undecided afterwards (no event was written) and
// nothing else in the store was touched by the failed pass, whose batch for the
// plan is atomic.
func TestSweepRestoredRuns_TheBootFailsClosedWhenAnUndecidedPlanCannotBeRetired(t *testing.T) {
	_, f, plan := planFx(t)
	f.rawSet(taskstore.RunKey(string(plan)), forge(t, f.rawRow(plan), func(m map[string]any) {
		m["Finished"] = "0001-01-01T00:00:00Z"
	}))
	before := f.events(plan)

	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err == nil || !strings.Contains(err.Error(), string(plan)) || !isErr(err, tasks.ErrRunMalformed) {
		t.Fatalf("a plan whose retirement is refused = %v (counts %v), want the sweep to fail naming it", err, counts)
	}
	if after := f.events(plan); !maps.Equal(before, after) {
		t.Errorf("the failed pass wrote events for the plan: before %v, after %v", before, after)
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

	counts, err := SweepRestoredRuns(context.Background(), f.deps())
	if err != nil {
		t.Fatalf("event pages that do not read stopped the sweep: %v", err)
	}
	if counts[CountRunsEndedNoEvent] != 3 || counts[CountRunsInterrupted] != 3 {
		t.Errorf("counts = %v, want 3 ended without their event and counted interrupted", counts)
	}
	for _, id := range live {
		if r := f.get(id); r.State != tasks.StateInterruptedDropped || r.Reason != ReasonRestoreInterrupted || r.Finished.IsZero() {
			t.Errorf("run %s is %s %q finished %v, want interrupted_dropped with the restore reason", id, r.State, r.Reason, r.Finished)
		}
	}

	// A restart over the store: its resume sweep and dispatcher see what is there.
	h2 := h.reboot([]tasks.Definition{fixerDef(log)}, withPrincipal)
	time.Sleep(300 * time.Millisecond)
	gordon := asUser("gordon", scopeApprov, scopeRun)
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

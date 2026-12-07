// file: core/kernel/promise32_boot_test.go
// version: 0.1.1
// guid: c3a85e17-4b9d-4f20-8e61-72d0b9f4a5c8
// last-edited: 2026-12-06

package kernel

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// F5-18 promise 32: after a restore, no run that was not terminal resumes on
// the restored record's stored Actor or Origin. These cells drive a real
// identity restore boot (the swap host's staged restore, P0a through P4d), then
// P7 and the executor's start, and read the restored runs back. The cells named
// TestPromise32_* are pinned by name by internal/arch's
// TestTasksFlipRequiresPromise32Cells: deleting, renaming or skipping one fails
// the tasks flip's gate.

// p32SchedKey is the schedule key of the scheduled cell kind; p32Section is the
// gotham section that declares it, enabled and due at start.
const p32SchedKey = "modules.gotham.tasks.schedules.p32"

type p32Schedules struct {
	P32 tasks.ScheduleConfig `json:"p32"`
}

type p32Settings struct {
	Schedules p32Schedules `json:"schedules"`
}

var p32Section = config.Define("modules.gotham.tasks", p32Settings{
	Schedules: p32Schedules{P32: tasks.ScheduleConfig{Enabled: true, Every: dur(time.Hour)}},
})

const (
	p32Start   rbac.Permission = "gotham:patrol"
	p32Approve rbac.Permission = "gotham:vault"
)

// p32Ran counts the bodies each kind ran.
type p32Ran struct {
	mu sync.Mutex
	by map[tasks.Kind]int
}

func (r *p32Ran) add(k tasks.Kind) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.by == nil {
		r.by = map[tasks.Kind]int{}
	}
	r.by[k]++
}

func (r *p32Ran) get(k tasks.Kind) int {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.by[k]
}

func (r *p32Ran) total() int {
	r.mu.Lock()
	defer r.mu.Unlock()
	n := 0
	for _, c := range r.by {
		n += c
	}
	return n
}

func p32Common(kind tasks.Kind, resume tasks.ResumePolicy, edit ...func(*tasks.Common)) tasks.Common {
	c := tasks.Common{
		Title: "Restore cell " + string(kind), Effects: tasks.Writes(tasks.Res("gotham", "cells")),
		Perms: tasks.Permissions{Start: rbac.Need(p32Start), Manage: rbac.Need(p32Start)}, Resume: resume,
	}
	for _, e := range edit {
		e(&c)
	}
	return c
}

// p32Task is a task kind whose body counts itself.
func p32Task(kind tasks.Kind, resume tasks.ResumePolicy, ran *p32Ran, edit ...func(*tasks.Common)) tasks.Definition {
	return tasks.Task(kind, tasks.TaskSpec[struct{}, struct{}]{
		Common: p32Common(kind, resume, edit...),
		Run:    func(*tasks.RC, struct{}) (struct{}, error) { ran.add(kind); return struct{}{}, nil },
	})
}

// p32Fixer is a plan-and-approve kind: its Approve is the vault scope.
func p32Fixer(kind tasks.Kind, ran *p32Ran) tasks.Definition {
	rows := []string{"harley", "ivy"}
	return tasks.Fixer(kind, tasks.FixerSpec[struct{}, string]{
		Common: p32Common(kind, tasks.ResumeAsk, func(c *tasks.Common) {
			c.Perms.Approve = rbac.Need(p32Approve)
			c.Approval = &tasks.Approval{PlanRequired: true}
		}),
		Candidates: func(*tasks.RC, struct{}) (tasks.Source[string], error) {
			return tasks.Source[string]{Items: rows, Key: func(s string) string { return s }}, nil
		},
		Load: func(_ *tasks.RC, _ struct{}, id string) (string, bool, error) {
			return id, slices.Contains(rows, id), nil
		},
		Evaluate: func(_ *tasks.ItemRC, _ struct{}, c string) (tasks.Row, error) {
			return tasks.Row{ID: c, Proposed: map[string]string{"cell": "arkham-" + c}}, nil
		},
		Apply: func(_ *tasks.ItemRC, _ tasks.Writer, _ struct{}, row tasks.Row) error {
			ran.add(kind)
			return nil
		},
		Parallelism: tasks.Sequential("one cell block at a time"),
	})
}

// p32Fx is an identity host whose first boot registers the cells' kinds, with a
// restore staged over it from the host's own store (so the archive holds every
// run the cell inserted).
type p32Fx struct {
	t     *testing.T
	h     *swapHost
	c     Config
	first *Kernel
	ran   *p32Ran
}

func newP32Fx(t *testing.T, ran *p32Ran, defs ...tasks.Definition) *p32Fx {
	t.Helper()
	h, c := identityHost(t)
	ledger := make([]tasks.Kind, len(defs))
	for i, d := range defs {
		ledger[i] = d.Kind()
	}
	c.Modules = append(c.Modules, mod("gotham", func(r *module.Registrar) error {
		r.Resources("cells")
		r.Tasks(defs...)
		return r.Err()
	}).with(func(m *module.Manifest) {
		m.TaskLedger = ledger
		m.Permissions = gothamFixtureScopes()
		m.Settings = []module.SettingsSection{module.Settings(p32Section)}
	}))
	return &p32Fx{t: t, h: h, c: c, first: h.mustBoot(c), ran: ran}
}

var (
	p32Created = time.Date(2026, 11, 20, 8, 0, 0, 0, time.UTC)
	p32Person  = tasks.Actor{UserID: "u-bruce", AuthMethod: "session"}
	p32System  = tasks.Actor{AuthMethod: "system", System: "gotham"}
)

// p32Rec is the record of a run as it stood when the archive was taken.
func p32Rec(kind tasks.Kind, state tasks.RunState, actor tasks.Actor, origin string) tasks.RunRecord {
	rec := tasks.RunRecord{
		Kind: kind, Mode: tasks.ModeLive, State: state, Actor: actor, Trigger: tasks.TriggerManual, Created: p32Created,
		Priority: tasks.PriorityNormal, Params: json.RawMessage(`{}`), Origin: origin,
	}
	switch state {
	case tasks.StateRunning, tasks.StateStopping, tasks.StateInterrupted, tasks.StateInterruptedQuiesced, tasks.StateAwaitingDecision:
		rec.Attempt, rec.FenceEpoch, rec.Started = 1, 1, p32Created
	}
	if origin != "" {
		rec.Trigger = tasks.TriggerSchedule
	}
	if state.Terminal() {
		rec.Finished = p32Created.Add(time.Minute)
	}
	return rec
}

// insert writes rec into the host's live store through the run store, as the
// executor would have, and returns its ID: the run is in the archive taken next.
func (fx *p32Fx) insert(rec tasks.RunRecord) tasks.RunID {
	fx.t.Helper()
	ctx := fx.t.Context()
	runs := fx.first.tasks.stores.Runs
	id, err := runs.NewID(ctx)
	if err != nil {
		fx.t.Fatal(err)
	}
	rec.ID = id
	if err := fx.first.commitTaskBatch(ctx, func(b *storage.Batch) error { return runs.Insert(ctx, b, rec) }); err != nil {
		fx.t.Fatalf("insert %s: %v", rec.Kind, err)
	}
	return id
}

// restore archives the store as it is and restores it over itself with the
// swap host's staged identity restore, returning the booted kernel, the tasks
// not yet started (StartTasks is the caller's).
func (fx *p32Fx) restore(id string) *Kernel {
	fx.t.Helper()
	src := newArchiveSource()
	src.intentInstall = "live"
	stageArchive(fx.t, fx.h, fx.first, id, src)
	fx.h.close(fx.first)
	k, err := fx.h.boot(fx.c)
	if err != nil {
		fx.t.Fatalf("the restore boot did not serve: %v", err)
	}
	if !k.ident.p4d.Hooks.Ran {
		fx.t.Fatal("the restore hooks did not run")
	}
	return k
}

func p32Record(t *testing.T, k *Kernel, id tasks.RunID) tasks.RunRecord {
	t.Helper()
	rec, err := k.TaskRecord(t.Context(), id)
	if err != nil {
		t.Fatalf("read run %s: %v", id, err)
	}
	return rec
}

func p32Events(t *testing.T, k *Kernel, id tasks.RunID) []tasks.RunEvent {
	t.Helper()
	var out []tasks.RunEvent
	for p, err := range k.tasks.stores.Runs.Pages(t.Context(), id, tasks.PageQuery{Page: tasks.PageEvents, Limit: 1000}) {
		if err != nil {
			t.Fatal(err)
		}
		out = append(out, p.Event)
	}
	return out
}

// p32WantEnded fails unless the run is ended by the rule with the reason, never
// started, and its event trail names the restore.
func p32WantEnded(t *testing.T, k *Kernel, id tasks.RunID, reason string) {
	t.Helper()
	rec := p32Record(t, k, id)
	if rec.State != tasks.StateInterruptedDropped || rec.Reason != reason {
		t.Errorf("run %s (%s) is %s %q, want %s %q", id, rec.Kind, rec.State, rec.Reason, tasks.StateInterruptedDropped, reason)
	}
	for _, ev := range p32Events(t, k, id) {
		if ev.Event == "claim" {
			t.Errorf("run %s (%s) was claimed by an executor after the restore", id, rec.Kind)
		}
	}
}

// startAndSettle starts the executor and the scheduler of k and waits until a
// dispatch pass would long since have taken anything it was going to.
func startAndSettle(t *testing.T, k *Kernel) {
	t.Helper()
	if err := k.startTasks(t.Context()); err != nil {
		t.Fatalf("StartTasks: %v", err)
	}
	time.Sleep(300 * time.Millisecond)
}

// TestPromise32_NothingDispatchesBeforeTheSweep (condition 2): a restored
// queued run of a person's, a restored queued run of the schedule's own kind, a
// restored queued run the outbox relay started (Origin "outbox"), and a due
// schedule (OnStart fires the moment the scheduler starts). After the restore
// boot, before the executor starts, all three restored runs are already ended;
// once it starts, the schedule's own fire runs its kind once (a NEW run) and no
// restored run ever ran.
//
// What this cell does not cover: a pending outbox ROW. At this base the kernel
// does not register the relay kind or bind the executor to the outbox (F6-03
// does, see kernel/outbox.go), so no relay exists to be held back. The sweep is
// a P4d hook and the relay can only start at run step 5-6, so the order holds by
// phase; the relay's own start is represented by the outbox-origin run.
func TestPromise32_NothingDispatchesBeforeTheSweep(t *testing.T) {
	ran := &p32Ran{}
	const person, sched tasks.Kind = "gotham.p32.person", "gotham.p32.sched"
	fx := newP32Fx(t, ran,
		p32Task(person, tasks.ResumeContinue, ran),
		p32Task(sched, tasks.ResumeContinue, ran, func(c *tasks.Common) { c.Schedule = tasks.ScheduleFromConfig(p32SchedKey).OnStart().Live() }),
	)
	p := fx.insert(p32Rec(person, tasks.StateQueued, p32Person, ""))
	s := fx.insert(p32Rec(sched, tasks.StateQueued, p32System, "schedule"))
	o := fx.insert(p32Rec(person, tasks.StateQueued, p32System, "outbox"))
	k := fx.restore("r-p32-order")

	// Before StartTasks: nothing exists that could have dispatched, and both are ended.
	p32WantEnded(t, k, p, executor.ReasonRestoreInterrupted)
	p32WantEnded(t, k, s, executor.ReasonRestoreDropped)
	p32WantEnded(t, k, o, executor.ReasonRestoreDropped)
	if got := ran.total(); got != 0 {
		t.Fatalf("%d bodies ran before the executor started", got)
	}

	if err := k.startTasks(t.Context()); err != nil {
		t.Fatalf("StartTasks: %v", err)
	}
	// Wait for the schedule's own fire to reach its terminal row (the body counts
	// itself before the executor writes the row, so the count alone reads the row
	// mid-write under -race), then give a wrongly dispatched restored run time to
	// show itself.
	freshFire := func() tasks.RunState {
		for r, err := range k.tasks.stores.Runs.List(t.Context(), tasks.RunQuery{}) {
			if err != nil {
				t.Fatal(err)
			}
			if r.Kind == sched && r.ID != s {
				return r.State
			}
		}
		return ""
	}
	for deadline := time.Now().Add(10 * time.Second); freshFire() != tasks.StateSucceeded && time.Now().Before(deadline); {
		time.Sleep(10 * time.Millisecond)
	}
	time.Sleep(300 * time.Millisecond)
	if got := ran.get(person); got != 0 {
		t.Errorf("the restored person's run ran %d times on its stored actor", got)
	}
	if got := ran.get(sched); got != 1 {
		t.Errorf("the schedule's kind ran %d times, want 1 (its own fire, not the restored run)", got)
	}
	p32WantEnded(t, k, p, executor.ReasonRestoreInterrupted)
	p32WantEnded(t, k, s, executor.ReasonRestoreDropped)
	p32WantEnded(t, k, o, executor.ReasonRestoreDropped)
	var fresh int
	for r, err := range k.tasks.stores.Runs.List(t.Context(), tasks.RunQuery{}) {
		if err != nil {
			t.Fatal(err)
		}
		if r.Kind == sched && r.ID != s {
			fresh++
			if r.Origin != "schedule" || r.State != tasks.StateSucceeded {
				t.Errorf("the schedule's fire is %s origin %q, want succeeded from the schedule", r.State, r.Origin)
			}
		}
	}
	if fresh != 1 {
		t.Errorf("%d fresh runs of the scheduled kind, want 1", fresh)
	}
}

// TestPromise32_PersonRunsAreInterruptedVisiblyAndRestartably (condition 3): a
// person's non-terminal runs, in every state a run can be left in, come back
// ended with the reason "interrupted by a restore", listed, never resumed; the
// person starts a new run of the kind and it runs under the new identity; the
// restore result and the activity log carry the counts.
func TestPromise32_PersonRunsAreInterruptedVisiblyAndRestartably(t *testing.T) {
	ran := &p32Ran{}
	const person, other tasks.Kind = "gotham.p32.person", "gotham.p32.other"
	fx := newP32Fx(t, ran, p32Task(person, tasks.ResumeContinue, ran), p32Task(other, tasks.ResumeFromZero, ran))
	states := []tasks.RunState{
		tasks.StateQueued, tasks.StateWaitingDeps, tasks.StateRunning, tasks.StateStopping,
		tasks.StateInterrupted, tasks.StateInterruptedQuiesced, tasks.StateAwaitingDecision,
	}
	ids := map[tasks.RunID]tasks.RunState{}
	for _, st := range states {
		ids[fx.insert(p32Rec(person, st, p32Person, ""))] = st
	}
	ids[fx.insert(p32Rec(other, tasks.StateQueued, p32Person, ""))] = tasks.StateQueued
	done := fx.insert(p32Rec(person, tasks.StateSucceeded, p32Person, ""))
	k := fx.restore("r-p32-person")

	// The reasons are what the person reads: pin the text, not the constant.
	if executor.ReasonRestoreInterrupted != "interrupted by a restore" || executor.ReasonRestoreDropped != "dropped by a restore" {
		t.Fatalf("the restore reasons are %q and %q", executor.ReasonRestoreInterrupted, executor.ReasonRestoreDropped)
	}
	for id, was := range ids {
		t.Run("was "+string(was), func(t *testing.T) { p32WantEnded(t, k, id, executor.ReasonRestoreInterrupted) })
	}
	if rec := p32Record(t, k, done); rec.State != tasks.StateSucceeded || rec.Reason != "" {
		t.Errorf("a succeeded run was touched: %s %q", rec.State, rec.Reason)
	}

	// Counts: the restore result ...
	counts := k.ident.p4d.Hooks.Counts
	if got := counts[executor.CountRunsInterrupted]; got != len(ids) {
		t.Errorf("restore result %s = %d, want %d (counts %v)", executor.CountRunsInterrupted, got, len(ids), counts)
	}
	if got := counts[executor.CountRunsInterrupted+"."+string(person)]; got != len(states) {
		t.Errorf("restore result per-kind %s = %d, want %d", person, got, len(states))
	}
	if got := counts[executor.CountRunsDropped]; got != 0 {
		t.Errorf("restore result dropped = %d, want 0 (no system run was restored)", got)
	}
	// ... and the activity log's record of the restore.
	if got := p32AuditCount(t, k, executor.CountRunsInterrupted); got != len(ids) {
		t.Errorf("activity log %s = %d, want %d", executor.CountRunsInterrupted, got, len(ids))
	}

	// Visible: the person's run is in the client's listing with the reason.
	startAndSettle(t, k)
	cl := k.TaskClient()
	seen := 0
	for v, err := range cl.Runs(asAdmin(t.Context()), tasks.RunQuery{}) {
		if err != nil {
			t.Fatal(err)
		}
		if _, ok := ids[v.ID]; ok {
			seen++
			if v.Reason != executor.ReasonRestoreInterrupted || v.State != tasks.StateInterruptedDropped {
				t.Errorf("listed %s as %s %q", v.ID, v.State, v.Reason)
			}
		}
	}
	if seen != len(ids) {
		t.Errorf("the listing shows %d of %d interrupted runs", seen, len(ids))
	}
	if got := ran.total(); got != 0 {
		t.Fatalf("%d bodies ran for runs a restore interrupted", got)
	}

	// Restartable: a new run of the kind starts under the caller's own identity.
	who := asHolding(t.Context(), p32Start)
	ref, err := cl.Start(who, person, tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	if v := waitRun(t, cl, ref.ID); v.State != tasks.StateSucceeded || v.Actor.UserID != "bruce" {
		t.Errorf("the new run is %s by %+v, want succeeded under bruce", v.State, v.Actor)
	}
	if ref.ID == "" || ids[ref.ID] != "" {
		t.Errorf("the restart reused a restored run: %s", ref.ID)
	}
}

// p32AuditCount is the n of family in the activity log's core.restore.revoke
// record (audit's restore hook writes the hooks' accumulated counts there).
func p32AuditCount(t *testing.T, k *Kernel, family string) int {
	t.Helper()
	for rec, err := range k.audit.Query(t.Context(), audit.Filter{ActionPrefix: "core.restore.revoke", Limit: 10}) {
		if err != nil {
			t.Fatal(err)
		}
		list, _ := rec.Details["counts"].([]any)
		for _, e := range list {
			m, _ := e.(map[string]any)
			if m["family"] == family {
				switch n := m["n"].(type) {
				case float64:
					return int(n)
				case int:
					return n
				}
			}
		}
	}
	return -1
}

// TestPromise32_ARestoredAwaitingDecisionRunIsNotApprovable (condition 6): a
// plan run left awaiting_decision and a ResumeAsk run left awaiting_decision
// are ended by the sweep, so Approve of the plan and Decide(Resume) of the run
// are refused with the run's state, and nothing runs.
func TestPromise32_ARestoredAwaitingDecisionRunIsNotApprovable(t *testing.T) {
	ran := &p32Ran{}
	const fix, ask tasks.Kind = "gotham.p32.relocate", "gotham.p32.ask"
	fx := newP32Fx(t, ran, p32Fixer(fix, ran), p32Task(ask, tasks.ResumeAsk, ran))
	plan := p32Rec(fix, tasks.StateAwaitingDecision, p32Person, "")
	plan.Mode = tasks.ModePreview
	planID := fx.insert(plan)
	askID := fx.insert(p32Rec(ask, tasks.StateAwaitingDecision, p32Person, ""))
	k := fx.restore("r-p32-decision")
	p32WantEnded(t, k, planID, executor.ReasonRestoreInterrupted)
	p32WantEnded(t, k, askID, executor.ReasonRestoreInterrupted)
	startAndSettle(t, k)

	who := asHolding(t.Context(), p32Start, p32Approve)
	err := k.tasks.exec.Approve(who, planID, tasks.ApproveRequest{})
	if !errors.Is(err, executor.ErrPlanInvalid) || !strings.Contains(err.Error(), string(tasks.StateInterruptedDropped)) {
		t.Errorf("Approve of the restored plan = %v, want ErrPlanInvalid naming %s", err, tasks.StateInterruptedDropped)
	}
	for _, d := range []tasks.Decision{tasks.DecideResume, tasks.DecideFinish} {
		if err := k.TaskClient().Decide(who, askID, d); !errors.Is(err, executor.ErrNotAwaitingDecision) && !errors.Is(err, executor.ErrNotFinishable) {
			t.Errorf("Decide(%v) of the restored run = %v, want a refusal", d, err)
		}
	}
	if got := ran.total(); got != 0 {
		t.Errorf("%d bodies ran for a restored awaiting_decision run", got)
	}
	if p32Record(t, k, askID).State != tasks.StateInterruptedDropped {
		t.Errorf("a refused decision moved the run")
	}
}

// TestPromise32_EveryResumePolicyIsEndedAcrossARestore: one kind per Resume
// policy (Continue, FromZero, Ask and Drop), each with a person's and a
// system's run in a state that was live when the archive was taken (queued,
// running, and for Ask awaiting a decision). Every one is ended, and no body
// runs. The sweep takes no registry (RestoreSweepDeps) and so cannot tell a
// kind's policy: this pins that across the four values, for the kinds outside
// core that the kernel fixture cannot boot (plugins, maintenance, outbox).
func TestPromise32_EveryResumePolicyIsEndedAcrossARestore(t *testing.T) {
	ran := &p32Ran{}
	cases := []struct {
		kind   tasks.Kind
		policy tasks.ResumePolicy
		def    tasks.Definition
	}{
		{"gotham.p32.cont", tasks.ResumeContinue, p32Task("gotham.p32.cont", tasks.ResumeContinue, ran)},
		{"gotham.p32.zero", tasks.ResumeFromZero, p32Task("gotham.p32.zero", tasks.ResumeFromZero, ran)},
		{"gotham.p32.drop", tasks.ResumeDrop, p32Task("gotham.p32.drop", tasks.ResumeDrop, ran)},
		{"gotham.p32.ask", tasks.ResumeAsk, p32Fixer("gotham.p32.ask", ran)},
	}
	defs := make([]tasks.Definition, len(cases))
	for i, c := range cases {
		defs[i] = c.def
		if got := tasks.CommonOf(c.def).Resume; got != c.policy {
			t.Fatalf("kind %s resumes %v, the table says %v", c.kind, got, c.policy)
		}
	}
	fx := newP32Fx(t, ran, defs...)
	type seeded struct {
		id     tasks.RunID
		name   string
		reason string
	}
	var all []seeded
	for _, c := range cases {
		states := []tasks.RunState{tasks.StateQueued, tasks.StateRunning}
		if c.policy == tasks.ResumeAsk {
			states = append(states, tasks.StateAwaitingDecision)
		}
		for _, st := range states {
			all = append(all, seeded{fx.insert(p32Rec(c.kind, st, p32Person, "")), fmt.Sprintf("%v/%s/person", c.policy, st), executor.ReasonRestoreInterrupted})
			all = append(all, seeded{fx.insert(p32Rec(c.kind, st, p32System, "schedule")), fmt.Sprintf("%v/%s/system", c.policy, st), executor.ReasonRestoreDropped})
		}
	}
	k := fx.restore("r-p32-policies")
	for _, s := range all {
		t.Run(s.name, func(t *testing.T) { p32WantEnded(t, k, s.id, s.reason) })
	}
	if got := ran.total(); got != 0 {
		t.Fatalf("%d bodies ran before the executor started", got)
	}
	startAndSettle(t, k)
	for _, s := range all {
		p32WantEnded(t, k, s.id, s.reason)
	}
	// The cases' own scheduled kinds are not registered, so nothing else may run.
	if got := ran.total(); got != 0 {
		t.Errorf("%d restored bodies ran after the executor started", got)
	}
}

// TestPromise32_EveryKindIsEndedAcrossARestore: one subtest per kind core
// registers under the tasks flip, for each of the two origins a run can have:
// a person's and a system's, queued across the restore. Whatever the kind's
// Resume policy (the non-Drop kinds are the ones that could have resumed), the
// restored run is ended and its body never runs.
func TestPromise32_EveryKindIsEndedAcrossARestore(t *testing.T) {
	backends := &startRecorder{}
	h, c := identityHost(t)
	c.TasksBoot, c.Interim = true, InterimBackends{Holds: backends, Poll: backends, Export: backends}
	first := h.mustBoot(c)
	var kinds []tasks.Kind
	for _, d := range first.tasks.defs {
		kinds = append(kinds, d.Kind())
	}
	if len(kinds) == 0 {
		t.Fatal("core registered no kind under the tasks flip: the cell enumerates nothing")
	}
	type seeded struct {
		kind   tasks.Kind
		id     tasks.RunID
		system bool
	}
	var all []seeded
	nonDrop := 0
	for _, d := range first.tasks.defs {
		if tasks.CommonOf(d).Resume != tasks.ResumeDrop {
			nonDrop++
		}
		for _, system := range []bool{false, true} {
			run := p32Rec(d.Kind(), tasks.StateQueued, p32Person, "")
			if system {
				run = p32Rec(d.Kind(), tasks.StateQueued, tasks.Actor{AuthMethod: "system", System: "core"}, "schedule")
			}
			ctx := t.Context()
			id, err := first.tasks.stores.Runs.NewID(ctx)
			if err != nil {
				t.Fatal(err)
			}
			run.ID = id
			if err := first.commitTaskBatch(ctx, func(b *storage.Batch) error { return first.tasks.stores.Runs.Insert(ctx, b, run) }); err != nil {
				t.Fatalf("insert %s: %v", d.Kind(), err)
			}
			all = append(all, seeded{d.Kind(), id, system})
		}
	}
	if nonDrop == 0 {
		t.Fatal("no registered kind has a Resume other than Drop: the cell would prove nothing about them")
	}
	src := newArchiveSource()
	src.intentInstall = "live"
	stageArchive(t, h, first, "r-p32-kinds", src)
	h.close(first)
	k, err := h.boot(c)
	if err != nil {
		t.Fatalf("restore boot: %v", err)
	}
	startAndSettle(t, k)
	for _, s := range all {
		who, reason := "person", executor.ReasonRestoreInterrupted
		if s.system {
			who, reason = "system", executor.ReasonRestoreDropped
		}
		resume := tasks.CommonOf(first.tasks.defs[slices.IndexFunc(first.tasks.defs, func(d tasks.Definition) bool { return d.Kind() == s.kind })]).Resume
		t.Run(fmt.Sprintf("%s/%s/resume=%v", s.kind, who, resume), func(t *testing.T) {
			got := p32Record(t, k, s.id)
			if got.State != tasks.StateInterruptedDropped || got.Reason != reason {
				t.Errorf("%s run of %s is %s %q, want %s %q", who, s.kind, got.State, got.Reason, tasks.StateInterruptedDropped, reason)
			}
			if got.Started.After(p32Created) {
				t.Errorf("the restored run was started again at %s", got.Started)
			}
		})
	}
	backends.mu.Lock()
	ranBackends := len(backends.holds) + backends.polls + backends.export
	backends.mu.Unlock()
	if ranBackends != 0 {
		t.Errorf("an interim backend ran %d times for restored runs", ranBackends)
	}
}

// TestPromise32_APlainRestartStillResumesItsRuns is the control: the sweep is the
// restore hook's, so an ordinary restart (no restore staged) leaves a queued run
// of a person's to the dispatcher, which runs it. A sweep that ended runs on
// every boot would pass every other cell in this file and break the executor.
func TestPromise32_APlainRestartStillResumesItsRuns(t *testing.T) {
	ran := &p32Ran{}
	const person tasks.Kind = "gotham.p32.person"
	fx := newP32Fx(t, ran, p32Task(person, tasks.ResumeContinue, ran))
	id := fx.insert(p32Rec(person, tasks.StateQueued, p32Person, ""))
	fx.h.close(fx.first)
	k, err := fx.h.boot(fx.c)
	if err != nil {
		t.Fatalf("restart: %v", err)
	}
	startAndSettle(t, k)
	if got := ran.get(person); got != 1 {
		t.Errorf("the queued run ran %d times after a plain restart, want 1", got)
	}
	if rec := p32Record(t, k, id); rec.State != tasks.StateSucceeded || rec.Reason == executor.ReasonRestoreInterrupted {
		t.Errorf("the run is %s %q after a plain restart, want succeeded", rec.State, rec.Reason)
	}
}

// TestPromise32_ASecondRestoreReportsOnlyItsOwnCounts: the sweep's tally is kept
// under the restore's own key, so a second restore over the first one's store
// reports what it ended, not the first one's counts added to it. Restore 1 ends
// two person runs; restore 2, taken from the store restore 1 left, ends one
// person run and one system run, and its result and counts carry exactly those.
func TestPromise32_ASecondRestoreReportsOnlyItsOwnCounts(t *testing.T) {
	ran := &p32Ran{}
	const person, sched tasks.Kind = "gotham.p32.person", "gotham.p32.sched"
	fx := newP32Fx(t, ran, p32Task(person, tasks.ResumeContinue, ran), p32Task(sched, tasks.ResumeContinue, ran))
	fx.insert(p32Rec(person, tasks.StateQueued, p32Person, ""))
	fx.insert(p32Rec(person, tasks.StateQueued, p32Person, ""))
	k1 := fx.restore("r-p32-first")
	if got := k1.ident.p4d.Hooks.Counts[executor.CountRunsInterrupted]; got != 2 {
		t.Fatalf("restore 1 ended %d runs, want 2 (counts %v)", got, k1.ident.p4d.Hooks.Counts)
	}

	fx.first = k1
	fx.insert(p32Rec(person, tasks.StateQueued, p32Person, ""))
	fx.insert(p32Rec(sched, tasks.StateRunning, p32System, "schedule"))
	k2 := fx.restore("r-p32-second")
	want := map[string]int{
		executor.CountRunsInterrupted: 1, executor.CountRunsInterrupted + "." + string(person): 1,
		executor.CountRunsDropped: 1, executor.CountRunsDropped + "." + string(sched): 1,
	}
	got := map[string]int{} // the tasks hook's families: auth and audit add their own to the result
	for family, n := range k2.ident.p4d.Hooks.Counts {
		if strings.HasPrefix(family, "tasks_") {
			got[family] = n
		}
	}
	if !maps.Equal(got, want) {
		t.Errorf("restore 2's task counts = %v, want only its own %v", got, want)
	}
}

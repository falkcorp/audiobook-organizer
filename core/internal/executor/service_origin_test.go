// file: core/internal/executor/service_origin_test.go
// version: 1.0.1
// guid: 8e3b6d20-4f97-4c15-a2d8-5b1c9e7a0f46
// last-edited: 2026-12-07

package executor

import (
	"context"
	"errors"
	"strings"
	"sync"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// The rig is the AI batch poll's shape: a kind of core (core.poll) whose body
// stages a module's apply run through the "ai" service's stager. gotham's apply
// kinds ask for core:system.manage (AuthRequired), so gotham's system actor can
// not hold their Start:
//
//	gotham.ai.apply     SystemStart set; the service declares it
//	gotham.ai.noflag    the same Start, no flag; the service declares it
//	gotham.ai.other     SystemStart set; the service does NOT declare it
//	gotham.runner       a kind of gotham whose body is the same hook, to stage from a module's run
//	gotham.relocate     SystemStart set (a would-be child of the staged apply run)
const aiService = "ai"

type serviceRig struct {
	*harness
	mu    sync.Mutex
	hook  func(rc *tasks.RC) (tasks.RunRef, error)
	seen  []enqResult
	runID tasks.RunID // the run the hook ran in
}

func declaresApply(k tasks.Kind) bool { return k == "gotham.ai.apply" || k == "gotham.ai.noflag" }

func newServiceRig(t *testing.T) *serviceRig {
	t.Helper()
	r := &serviceRig{}
	unholdable := func(c *tasks.Common) {
		c.Perms.Start = rbac.AllOf("core:tasks.manage", "core:system.manage", "gotham:run")
	}
	flagged := func(c *tasks.Common) {
		unholdable(c)
		c.Perms.SystemStart = sysStartReason
	}
	holdable := func(c *tasks.Common) { c.Perms.Start = rbac.Need("gotham:run") }
	body := func(rc *tasks.RC, _ noParams) (string, error) {
		r.mu.Lock()
		f := r.hook
		r.runID = rc.RunID()
		r.mu.Unlock()
		if f != nil {
			ref, err := f(rc)
			r.mu.Lock()
			r.seen = append(r.seen, enqResult{ref, err})
			r.mu.Unlock()
		}
		return "closed", nil
	}
	r.harness = newHarness(t, []tasks.Definition{
		taskDef("core.poll", body, holdable),
		taskDef("gotham.runner", body, holdable),
		taskDef("gotham.ai.apply", okBody, flagged),
		taskDef("gotham.ai.noflag", okBody, unholdable),
		taskDef("gotham.ai.other", okBody, flagged),
		taskDef("gotham.relocate", okBody, flagged),
	}, func(o *Options) {
		withPrincipal(o)
		o.Catalog = catalogWith(t, "gotham:run", "arkham:run")
		o.Manifests = []Manifest{{Module: "gotham", Enabled: true}, {Module: "arkham", Enabled: true}}
	})
	return r
}

func (r *serviceRig) stager(t *testing.T, service string, declares func(tasks.Kind) bool) tasks.Stager {
	t.Helper()
	st, err := ServiceStager(r.x, service, declares)
	if err != nil {
		t.Fatal(err)
	}
	return st
}

// stageInto stages kind through st with ctx, in the batch a core service builds.
func (r *serviceRig) stageInto(ctx context.Context, st tasks.Stager, kind tasks.Kind) (tasks.RunRef, error) {
	var ref tasks.RunRef
	err := r.e.write(ctx, func(ctx context.Context, b *storage.Batch) error {
		var err error
		ref, err = st.StartIn(ctx, b, kind, tasks.StartRequest{Mode: tasks.ModeRequestLive})
		return err
	})
	return ref, err
}

// runHook runs kind as hook's host, started by a person who holds its Start, and
// returns what the hook's one call saw and the run's ID.
func (r *serviceRig) runHook(t *testing.T, host tasks.Kind, hook func(rc *tasks.RC) (tasks.RunRef, error)) (enqResult, tasks.RunID) {
	t.Helper()
	r.mu.Lock()
	r.hook, r.seen = hook, nil
	r.mu.Unlock()
	ref, err := r.x.Start(asUser("barbara", "gotham:run"), host, tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatalf("start of %s: %v", host, err)
	}
	r.waitState(ref.ID, tasks.StateSucceeded)
	r.mu.Lock()
	defer r.mu.Unlock()
	if len(r.seen) != 1 {
		t.Fatalf("hook of %s ran %d times, want once", host, len(r.seen))
	}
	return r.seen[0], ref.ID
}

// TestServiceStage_AdmittedFromACoreRun: the poll's stage of a kind its owner
// declared for the service goes through as the owner's system actor although that
// actor cannot hold Start, and the run records the service and the core run that
// staged it.
func TestServiceStage_AdmittedFromACoreRun(t *testing.T) {
	r := newServiceRig(t)
	st := r.stager(t, aiService, declaresApply)
	res, poll := r.runHook(t, "core.poll", func(rc *tasks.RC) (tasks.RunRef, error) {
		return r.stageInto(rc.Context(), st, "gotham.ai.apply")
	})
	if res.err != nil {
		t.Fatalf("the service's stage of a declared, flagged kind from a core run: %v, want started", res.err)
	}
	rec := r.get(res.ref.ID)
	want := recordedService + aiService + ":" + string(poll)
	if rec.Actor != gothamSystem || rec.Origin != want {
		t.Fatalf("staged run = actor %+v origin %q, want gotham's system actor and %q", rec.Actor, rec.Origin, want)
	}
}

// TestServiceStage_EachConditionIsNeeded: from a core run, the stage is refused
// for a flagged kind the service does not declare, for a declared kind with no
// flag, and by a service whose own declaration does not name the kind (the
// declaration is the service's: another service's stager does not carry it).
func TestServiceStage_EachConditionIsNeeded(t *testing.T) {
	r := newServiceRig(t)
	cells := []struct {
		name    string
		service string
		declare func(tasks.Kind) bool
		kind    tasks.Kind
	}{
		{"a flagged kind the service does not declare", aiService, declaresApply, "gotham.ai.other"},
		{"a declared kind with no flag", aiService, declaresApply, "gotham.ai.noflag"},
		{"a flagged kind another service declared", "acquire", func(k tasks.Kind) bool { return k == "gotham.ai.other" }, "gotham.ai.apply"},
		{"a service that declares nothing", "empty", func(tasks.Kind) bool { return false }, "gotham.ai.apply"},
	}
	for _, c := range cells {
		st := r.stager(t, c.service, c.declare)
		res, _ := r.runHook(t, "core.poll", func(rc *tasks.RC) (tasks.RunRef, error) {
			return r.stageInto(rc.Context(), st, c.kind)
		})
		if !errors.Is(res.err, tasks.ErrNotPermitted) {
			t.Errorf("%s: %v, want tasks.ErrNotPermitted", c.name, res.err)
		}
	}
}

// TestServiceStage_NeedsACoreRun: the stage carries its origin only when it is
// made from a run of core itself. Made outside any run, or from a run of the
// owning module, it has no origin and is judged on Start alone, so a module that
// somehow held the handle still could not use it.
func TestServiceStage_NeedsACoreRun(t *testing.T) {
	r := newServiceRig(t)
	st := r.stager(t, aiService, declaresApply)
	if _, err := r.stageInto(context.Background(), st, "gotham.ai.apply"); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("a stage made outside any run: %v, want tasks.ErrNotPermitted", err)
	}
	res, _ := r.runHook(t, "gotham.runner", func(rc *tasks.RC) (tasks.RunRef, error) {
		return r.stageInto(rc.Context(), st, "gotham.ai.apply")
	})
	if !errors.Is(res.err, tasks.ErrNotPermitted) {
		t.Errorf("a stage made from a run of gotham: %v, want tasks.ErrNotPermitted", res.err)
	}
	// A kind the system actor holds is refused from there too: the service's
	// origin is not claimed where it does not apply, and a system actor with no
	// origin is not started (the start rule, not the kind's flag, refuses it).
	if _, err := r.stageInto(context.Background(), st, "gotham.runner"); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("a holdable kind staged outside any run: %v, want tasks.ErrNotPermitted (system actor with no origin)", err)
	}
}

// TestServiceStage_OtherPathsGetNoOrigin: the declared apply kind is refused on
// every path but the service's own stager: Executor.StartIn, the module client, a
// request that claims the system actor, and a person or API key lacking Start.
func TestServiceStage_OtherPathsGetNoOrigin(t *testing.T) {
	r := newServiceRig(t)
	kind := tasks.Kind("gotham.ai.apply")
	for _, trig := range []tasks.Trigger{tasks.TriggerSchedule, tasks.TriggerOutbox, tasks.TriggerParent, tasks.TriggerManual, ""} {
		if _, err := r.stageInto(context.Background(), r.x, kind); !errors.Is(err, tasks.ErrNotPermitted) {
			t.Errorf("Executor.StartIn naming trigger %q: %v, want tasks.ErrNotPermitted", trig, err)
		}
	}
	mc, err := ModuleClient(r.x, "gotham")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mc.Start(context.Background(), kind, tasks.StartRequest{Mode: tasks.ModeRequestLive}); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("the module client's start: %v, want tasks.ErrNotPermitted", err)
	}
	claim := tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerParent, Actor: gothamSystem}
	if _, err := r.x.Start(context.Background(), kind, claim); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("Client.Start claiming the system actor: %v, want tasks.ErrNotPermitted", err)
	}
	for _, method := range []string{"session", "token"} {
		who := tasks.Actor{UserID: "gordon", AuthMethod: method}
		ctx := context.WithValue(context.Background(), callerKey{}, callerID{who, grants{"gotham:run": true}})
		if _, err := r.x.Start(ctx, kind, tasks.StartRequest{Mode: tasks.ModeRequestLive}); !errors.Is(err, tasks.ErrNotPermitted) {
			t.Errorf("a %s start lacking Start: %v, want tasks.ErrNotPermitted", method, err)
		}
	}
}

// TestServiceStage_ChildOfAStagedRunGetsNoExemption: the staged run's own
// Enqueue is judged on Start, not as a system origin's: a flagged child of the
// same module the system actor cannot hold is refused. The authority a service has
// to stage the one declared kind does not reach what that kind enqueues.
func TestServiceStage_ChildOfAStagedRunGetsNoExemption(t *testing.T) {
	r := newServiceRig(t)
	st := r.stager(t, aiService, declaresApply)
	var applyRun tasks.RunID
	r.runHook(t, "core.poll", func(rc *tasks.RC) (tasks.RunRef, error) {
		ref, err := r.stageInto(rc.Context(), st, "gotham.ai.apply")
		applyRun = ref.ID
		return ref, err
	})
	r.waitState(applyRun, tasks.StateSucceeded)
	if systemOrigin(r.get(applyRun).Origin) {
		t.Fatalf("origin %q of a service-staged run is read as a system origin", r.get(applyRun).Origin)
	}
	// The same shape, with the apply body enqueueing: drive it through the rule.
	d := r.e.defs["gotham.relocate"]
	parent := &def{module: "gotham"}
	if err := r.e.permitStart(d, gothamSystem, starter{parent: parent, parentOrigin: r.get(applyRun).Origin, parentRun: applyRun}); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("an enqueue by a service-staged run: %v, want tasks.ErrNotPermitted", err)
	}
}

// TestServiceStage_AdmitsOnlyItsOwnConditions asks admitsSystemStart one
// condition at a time, with no layer below it to cover a dropped guard.
func TestServiceStage_AdmitsOnlyItsOwnConditions(t *testing.T) {
	r := newServiceRig(t)
	apply, noflag := r.e.defs["gotham.ai.apply"], r.e.defs["gotham.ai.noflag"]
	arkham := tasks.Actor{AuthMethod: systemMethod, System: "arkham"}
	yes := func(tasks.Kind) bool { return true }
	no := func(tasks.Kind) bool { return false }
	svc := func(declares func(tasks.Kind) bool, run tasks.RunID) starter {
		return starter{origin: startOrigin{kind: originService, service: aiService, declares: declares, parentRun: run}}
	}
	for _, c := range []struct {
		name string
		d    *def
		a    tasks.Actor
		s    starter
		want bool
	}{
		{"declared, flagged, own module, core run", apply, gothamSystem, svc(yes, "r1"), true},
		{"declaration says no", apply, gothamSystem, svc(no, "r1"), false},
		{"no declaration at all", apply, gothamSystem, svc(nil, "r1"), false},
		{"no core run", apply, gothamSystem, svc(yes, ""), false},
		{"no flag", noflag, gothamSystem, svc(yes, "r1"), false},
		{"another module's actor", apply, arkham, svc(yes, "r1"), false},
	} {
		if got := c.s.admitsSystemStart(c.d, c.a); got != c.want {
			t.Errorf("%s: admitsSystemStart = %v, want %v", c.name, got, c.want)
		}
	}
}

// TestCheckServiceStart is P7's question for a service's declared kinds.
func TestCheckServiceStart(t *testing.T) {
	r := newServiceRig(t)
	for _, c := range []struct {
		name string
		kind tasks.Kind
		want error
	}{
		{"declared and flagged", "gotham.ai.apply", nil},
		{"declared with no flag", "gotham.ai.noflag", tasks.ErrNotPermitted},
		{"flagged but not declared", "gotham.ai.other", tasks.ErrNotPermitted},
		{"unregistered", "gotham.missing", ErrUnknownKind},
	} {
		err := CheckServiceStart(r.x, aiService, declaresApply, c.kind)
		switch {
		case c.want == nil && err != nil:
			t.Errorf("%s: %v, want nil", c.name, err)
		case c.want != nil && !errors.Is(err, c.want):
			t.Errorf("%s: %v, want %v", c.name, err, c.want)
		}
	}
}

// TestServiceStager_RefusesWhatItCannotRecord: a stager needs a name that fits
// the recorded origin ("service:<name>:<run>") and a declaration, and an executor
// of this package.
func TestServiceStager_RefusesWhatItCannotRecord(t *testing.T) {
	r := newServiceRig(t)
	for _, name := range []string{"", "a:b"} {
		if _, err := ServiceStager(r.x, name, declaresApply); err == nil {
			t.Errorf("ServiceStager(%q) succeeded", name)
		}
	}
	if _, err := ServiceStager(r.x, aiService, nil); err == nil {
		t.Error("a stager with no declaration was built")
	}
	if _, err := ServiceStager(nil, aiService, declaresApply); err == nil {
		t.Error("a stager over a foreign executor was built")
	}
}

// TestForgedSystemActorIsJudgedOnStartAlone: with no principal in ctx,
// Client.Start acts as req.Actor as given, so module code can name its own
// module's system actor. That names an actor, not an origin: the origin is a
// field of the starter that only a minted handle fills, so the start of a flagged
// kind its system actor cannot hold is refused on every trigger it claims, and so
// is a start of a kind the actor does hold: Start admits a system actor only
// through its module's checker (a ModuleClient) or an origin, and a forged Actor
// brings neither.
func TestForgedSystemActorIsJudgedOnStartAlone(t *testing.T) {
	r := newServiceRig(t)
	for _, kind := range []tasks.Kind{"gotham.ai.apply", "gotham.ai.other", "gotham.relocate"} {
		for _, trig := range []tasks.Trigger{tasks.TriggerSchedule, tasks.TriggerWindow, tasks.TriggerOutbox, tasks.TriggerParent, tasks.TriggerManual, ""} {
			req := tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: trig, Actor: gothamSystem}
			if _, err := r.x.Start(context.Background(), kind, req); !errors.Is(err, tasks.ErrNotPermitted) {
				t.Errorf("Client.Start of flagged %s naming the system actor and Trigger %q: %v, want tasks.ErrNotPermitted", kind, trig, err)
			}
		}
	}
	req := tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerSchedule, Actor: gothamSystem}
	if _, err := r.x.Start(context.Background(), "gotham.runner", req); !errors.Is(err, tasks.ErrNotPermitted) || !strings.Contains(err.Error(), "no origin") {
		t.Errorf("Client.Start of a kind the system actor holds, naming it: %v, want tasks.ErrNotPermitted (system actor with no origin)", err)
	}
}

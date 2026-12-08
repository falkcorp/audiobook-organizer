// file: core/internal/executor/route_test.go
// version: 1.0.1
// guid: 6f2c8a41-3d95-4e70-b8a6-1e4d9c7b2f53
// last-edited: 2026-12-07

package executor

import (
	"context"
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// Cells of F5-18 RouteStarts as the floor's second lander (design
// task-start-app-corequirement v1.5.1, sections 4.1 step 2, 4.4, 4.7, 6.4):
// gotham.sweep is floored on gotham:watch and declares the route arm "alley"
// (Req gotham:alley); gotham.patrol declares the arm "rooftop" (Req
// AllOf(gotham:roof, gotham:watch)) and enqueues gotham.sweep.

const (
	armAlley   = "alley"
	armRooftop = "rooftop"
)

func routeRig(t *testing.T) *harness {
	t.Helper()
	return floorRig(t, func(o *Options) {
		o.Catalog = catalogWith(t, "gotham:run", floorScope, "gotham:signal", "gotham:cape", "gotham:alley", "gotham:roof")
		for i, d := range o.Definitions {
			switch d.Kind() {
			case "gotham.sweep":
				o.Definitions[i] = taskDef("gotham.sweep", okBody, func(c *tasks.Common) {
					c.Perms.Start = rbac.Need("gotham:run")
					c.Perms.RouteStarts = map[string]tasks.RouteStart{armAlley: {Route: "POST /alley", Req: rbac.Need("gotham:alley")}}
				})
			case "gotham.patrol":
				o.Definitions[i] = taskDef("gotham.patrol", okBody, func(c *tasks.Common) {
					c.Perms.Start = rbac.Need("gotham:run")
					c.Enqueues = []tasks.Kind{"gotham.sweep"}
					c.Perms.RouteStarts = map[string]tasks.RouteStart{armRooftop: {Route: "POST /rooftop", Req: rbac.AllOf("gotham:roof", floorScope)}}
				})
			}
		}
	})
}

func gothamClient(t *testing.T, h *harness) tasks.Client {
	t.Helper()
	mc, err := ModuleClient(h.x, "gotham")
	if err != nil {
		t.Fatal(err)
	}
	return mc
}

// C25: a start through a declared arm, by a holder of the arm's Req who lacks
// both Start and the floor, is admitted and records route:<name>; an arm the
// kind does not declare is refused; the arm's Req is still asked.
func TestRouteStart_ArmReplacesStartAndSkipsTheFloor(t *testing.T) {
	h := routeRig(t)
	mc := gothamClient(t, h)
	live := tasks.StartRequest{Mode: tasks.ModeRequestLive, Route: armAlley}
	ref, err := mc.Start(asUser("alfred", "gotham:alley"), "gotham.sweep", live)
	if err != nil {
		t.Fatalf("route start by the arm's Req holder: %v, want admitted (no Start, no floor asked)", err)
	}
	if rec, err := h.stores.Runs.Get(context.Background(), ref.ID); err != nil || rec.Origin != recordedRoute+armAlley {
		t.Errorf("recorded origin = %q (%v), want %q", rec.Origin, err, recordedRoute+armAlley)
	}
	if _, err := mc.Start(asUser("alfred", "gotham:run", floorScope), "gotham.sweep", live); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("route start without the arm's Req: %v, want tasks.ErrNotPermitted (the arm replaces Start)", err)
	}
	undeclared := live
	undeclared.Route = "sewer"
	if _, err := mc.Start(asUser("alfred", "gotham:alley", "gotham:run", floorScope), "gotham.sweep", undeclared); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("start naming an undeclared arm: %v, want refused", err)
	}
	// The same person on the generic path is judged on Start plus the floor.
	if _, err := h.x.Start(asUser("alfred", "gotham:alley"), "gotham.sweep", tasks.StartRequest{Mode: tasks.ModeRequestLive}); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("generic start by the arm holder: %v, want refused", err)
	}
}

// An arm is honoured only on the kind's own module client serving a request.
func TestRouteStart_OnlyTheOwnModuleClientNamesAnArm(t *testing.T) {
	h := routeRig(t)
	live := tasks.StartRequest{Mode: tasks.ModeRequestLive, Route: armAlley}
	if _, err := h.x.Start(asUser("alfred", "gotham:alley"), "gotham.sweep", live); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("arm named on the executor's own Start (the HTTP route's path): %v, want refused", err)
	}
	other, err := ModuleClient(h.x, "wayne")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := other.Start(asUser("alfred", "gotham:alley"), "gotham.sweep", live); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("arm named on another module's client: %v, want refused", err)
	}
	sched, err := ScheduleStager(h.x)
	if err != nil {
		t.Fatal(err)
	}
	b := h.ks.NewIndexedBatch()
	defer func() { _ = b.Close() }()
	if _, err := sched.StartIn(context.Background(), b, "gotham.sweep", live); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("arm named on the scheduler's StartIn: %v, want refused", err)
	}
	// The module's own system actor (no request) has no route to stand for: the
	// arm is dropped and the start is judged as without it (here: the floor,
	// which gotham's system grants do not hold).
	_, err = gothamClient(t, h).Start(context.Background(), "gotham.sweep", live)
	asFloorErr(t, err)
}

// Step 2 on permitFloor itself: a declared arm skips, an undeclared one is
// refused even if permitStart were bypassed.
func TestRouteStart_FloorStep2(t *testing.T) {
	h := routeRig(t)
	d := h.e.defs["gotham.sweep"]
	person := tasks.Actor{UserID: "alfred", AuthMethod: "session"}
	who := grants{"gotham:alley": true}
	if err := h.e.permitFloor(d, person, starter{who: who, origin: startOrigin{kind: originRoute, route: armAlley}}); err != nil {
		t.Errorf("declared arm: %v, want the floor skipped", err)
	}
	asFloorErr(t, h.e.permitFloor(d, person, starter{who: who, origin: startOrigin{kind: originRoute, route: "sewer"}}))
}

// C12c, C24 part 3: a route parent's floored child is covered by the arm's Req
// on the PARENT's kind alone; an arm the parent's kind does not declare covers
// nothing (never the person-parent rule).
func TestRouteStart_RouteParentCoversByTheArm(t *testing.T) {
	h := routeRig(t)
	d := h.e.defs["gotham.sweep"]
	patrol := h.e.defs["gotham.patrol"]
	person := tasks.Actor{UserID: "alfred", AuthMethod: "session"}
	if err := h.e.permitFloor(d, person, starter{parent: patrol, parentOrigin: recordedRoute + armRooftop}); err != nil {
		t.Errorf("child of a rooftop parent (arm Req names gotham:watch): %v, want covered", err)
	}
	// Stale arm: the parent's kind no longer declares it.
	fe := asFloorErr(t, h.e.permitFloor(d, person, starter{parent: patrol, parentOrigin: recordedRoute + "chimney"}))
	if fe.Parent != "gotham.patrol" {
		t.Errorf("stale-arm refusal = %+v, want parent gotham.patrol", fe)
	}
	// An arm whose Req lacks the floor scope does not cover the child, even
	// though the person rule (Start plus floor) would have.
	narrow := *patrol
	narrow.c.Perms.RouteStarts = map[string]tasks.RouteStart{armRooftop: {Route: "POST /rooftop", Req: rbac.Need("gotham:roof")}}
	narrow.c.Perms.Start = rbac.AllOf("gotham:run", floorScope)
	if fe := asFloorErr(t, h.e.permitFloor(d, person, starter{parent: &narrow, parentOrigin: recordedRoute + armRooftop})); fe.Missing != floorScope {
		t.Errorf("Missing = %s, want %s", fe.Missing, floorScope)
	}
	// The same parent without a route origin is a person's parent: Start covers.
	if err := h.e.permitFloor(d, person, starter{parent: &narrow}); err != nil {
		t.Errorf("person-parent rule: %v, want covered", err)
	}
}

// C29 (mirror cell, now armed): tasks.Permissions has RouteStarts, so a route
// origin on a floored kind must skip the floor through step 2. A build that
// drops step 2 fails here, not skips.
func TestRouteStart_MirrorCell(t *testing.T) {
	h := routeRig(t)
	mc := gothamClient(t, h)
	if _, err := mc.Start(asUser("alfred", "gotham:alley"), "gotham.sweep", tasks.StartRequest{Mode: tasks.ModeRequestLive, Route: armAlley}); err != nil {
		t.Fatalf("route start of a floored kind: %v (step 2 missing?)", err)
	}
}

// C26: Executor.Approve refuses an accept of a plan whose recorded origin is
// route:<name>, even when the approver holds Start, Approve, Manage and any
// arm Req. Reject is not judged.
func TestRouteStart_ApproveRefusesARouteStartedPlan(t *testing.T) {
	log := &applyLog{}
	h := newHarness(t, []tasks.Definition{fixerDef(log)}, withPrincipal)
	plan := h.plan()
	ctx := context.Background()
	cur, err := h.stores.Runs.Get(ctx, plan)
	if err != nil {
		t.Fatal(err)
	}
	next := cur
	next.Origin = recordedRoute + "arkham-gate"
	if err := h.e.write(ctx, func(ctx context.Context, b *storage.Batch) error {
		return h.stores.Runs.Transition(ctx, b, plan, tasks.Expect{State: cur.State, Attempt: cur.Attempt, FenceEpoch: cur.FenceEpoch}, next)
	}); err != nil {
		t.Fatal(err)
	}
	approver := asUser("gordon", scopeApprov, scopeRun, scopeArkManage)
	if err := h.x.Approve(approver, plan, tasks.ApproveRequest{}); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Fatalf("approve of a route-started plan: %v, want tasks.ErrNotPermitted", err)
	}
	if got := h.applyRuns(plan); len(got) != 0 {
		t.Errorf("apply runs = %d, want none", len(got))
	}
	if err := h.x.Approve(approver, plan, tasks.ApproveRequest{Reject: true}); err != nil {
		t.Errorf("reject of a route-started plan: %v, want accepted", err)
	}
}

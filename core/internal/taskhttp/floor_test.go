// file: core/internal/taskhttp/floor_test.go
// version: 1.0.0
// guid: 2d8b5e19-7f46-4a3c-9b02-6e1d4c8f3a75
// last-edited: 2026-12-06

package taskhttp

import (
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// The task routes' shape of the app's start floor (design
// task-start-app-corequirement v1.5.1, sections 4.3 and 5). The executor
// enforces it; these cells pin the answer.

const (
	scopeWatch  = rbac.Permission("batcave:watch")
	scopeArkham = rbac.Permission("arkham:watch")
)

func floorRig(t *testing.T) *rig {
	return newRig(t, func(d *Deps) {
		d.StartCoRequirements = map[tasks.Kind]rbac.Requirement{
			kindScan:     rbac.AllOf(scopeWatch),
			kindRelocate: rbac.AllOf(scopeArkham),
		}
	})
}

func scanReq(as *auth.Principal) req {
	return req{method: "POST", path: "/definitions/" + string(kindScan) + "/runs", body: `{"mode":"live"}`, as: as}
}

// C5a, C5b: startRun short of the floor answers 403 naming the floor scope (not
// Start's), queues a Denied record, and never reaches the executor.
func TestStartFloor_StartRunNamesTheFloorScope(t *testing.T) {
	g := floorRig(t)
	rec := g.do(scanReq(session("lucius", scopeRun)))
	wantProblem(t, rec, http.StatusForbidden, "permission_denied")
	if !strings.Contains(rec.Body.String(), `"required_permission":"`+string(scopeWatch)+`"`) {
		t.Fatalf("refusal does not name the floor scope: %s", rec.Body.String())
	}
	if len(g.client.starts) != 0 {
		t.Fatalf("a floor refusal reached Start")
	}
	if len(g.aud.emitted) != 1 {
		t.Fatalf("emitted = %d, want 1 Denied", len(g.aud.emitted))
	}
	e := g.aud.emitted[0]
	if e.Action != "core.task.start" || e.Outcome != audit.Denied || e.Reason != "co_requirement_not_held" ||
		e.Permission != string(scopeWatch) || e.Target.Kind != "task_definition" || e.Target.ID != string(kindScan) {
		t.Fatalf("denial = %+v", e)
	}
	if rec := g.do(scanReq(session("lucius", scopeRun, scopeWatch))); rec.Code != http.StatusAccepted {
		t.Fatalf("Start and the floor held = %d, want 202\n%s", rec.Code, rec.Body.String())
	}
}

// C5c, C6: short of Start, the answer is Start's, with its own Denied record
// (ruling Q6), whether or not the floor is held.
func TestStartFloor_StartRunShortOfStartGetsStartsAnswer(t *testing.T) {
	g := floorRig(t)
	rec := g.do(scanReq(session("lucius", scopeWatch)))
	wantProblem(t, rec, http.StatusForbidden, "permission_denied")
	if !strings.Contains(rec.Body.String(), `"required_permission":"`+string(scopeRun)+`"`) {
		t.Fatalf("refusal does not name Start's scope: %s", rec.Body.String())
	}
	if len(g.aud.emitted) != 1 || g.aud.emitted[0].Reason != "permission_denied" || g.aud.emitted[0].Permission != string(scopeRun) {
		t.Fatalf("denial = %+v, want one naming %s", g.aud.emitted, scopeRun)
	}
}

// C17b: the auth-disabled principal short of the floor is told to turn
// authentication on, with no scope named.
func TestStartFloor_AuthOffAnswer(t *testing.T) {
	g := floorRig(t)
	rec := g.do(scanReq(who("lucius", auth.MethodAuthDisabled, scopeRun)))
	wantProblem(t, rec, http.StatusForbidden, "interactive_required")
	if strings.Contains(rec.Body.String(), "required_permission") {
		t.Fatalf("auth-off answer names a scope: %s", rec.Body.String())
	}
}

// C7a, C8: accepting a plan needs the floor (it starts the apply run); a
// rejection is a decision and does not.
func TestStartFloor_ApproveAcceptNeedsTheFloorRejectDoesNot(t *testing.T) {
	g := floorRig(t)
	planRun(g, "run-plan")
	rec := g.do(approveReq("run-plan", `{"rows":["cell-7"]}`, session("lucius", scopeApprove, scopeArkhamManage)))
	wantProblem(t, rec, http.StatusForbidden, "permission_denied")
	if !strings.Contains(rec.Body.String(), string(scopeArkham)) || len(g.appr.calls) != 0 {
		t.Fatalf("accept without the floor: %s (calls %d)", rec.Body.String(), len(g.appr.calls))
	}
	if len(g.aud.emitted) != 1 || g.aud.emitted[0].Reason != "co_requirement_not_held" {
		t.Fatalf("denial = %+v", g.aud.emitted)
	}
	g2 := floorRig(t)
	planRun(g2, "run-plan")
	if rec := g2.do(approveReq("run-plan", `{"reject": true}`, session("lucius", scopeApprove, scopeArkhamManage))); rec.Code != http.StatusOK {
		t.Fatalf("reject without the floor = %d, want 200\n%s", rec.Code, rec.Body.String())
	}
}

// C9: can_start and can_approve report false without the floor.
func TestStartFloor_DefinitionViewReportsTheFloor(t *testing.T) {
	g := floorRig(t)
	get := func(kind tasks.Kind, as *auth.Principal) definitionDTO {
		rec := g.do(req{method: "GET", path: "/definitions/" + string(kind), as: as})
		if rec.Code != http.StatusOK {
			t.Fatalf("GET %s = %d\n%s", kind, rec.Code, rec.Body.String())
		}
		var d definitionDTO
		if err := json.Unmarshal(rec.Body.Bytes(), &d); err != nil {
			t.Fatalf("decode %s: %v", rec.Body.String(), err)
		}
		return d
	}
	if d := get(kindScan, session("lucius", scopeRun, scopeSee)); d.CanStart {
		t.Errorf("can_start without the floor")
	}
	if d := get(kindScan, session("lucius", scopeRun, scopeSee, scopeWatch)); !d.CanStart {
		t.Errorf("can_start false with Start and the floor")
	}
	if d := get(kindRelocate, session("lucius", scopeView, scopeRun, scopeApprove, scopeArkhamManage)); d.CanApprove {
		t.Errorf("can_approve without the floor")
	}
	if d := get(kindRelocate, session("lucius", scopeView, scopeRun, scopeApprove, scopeArkhamManage, scopeArkham)); !d.CanApprove {
		t.Errorf("can_approve false with the floor")
	}
}

// mapError: a floor refusal from the executor keeps its scope (it is checked
// before ErrNotPermitted, which it unwraps to).
func TestStartFloor_MapErrorKeepsTheScope(t *testing.T) {
	p, ok := mapError(&tasks.StartCoRequirementError{Kind: kindScan, Need: rbac.AllOf(scopeWatch), Missing: scopeWatch})
	if !ok || p.Status != 403 || p.Code != "permission_denied" || p.Required != string(scopeWatch) {
		t.Fatalf("mapError = %+v", p)
	}
}

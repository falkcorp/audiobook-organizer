// file: core/internal/executor/floor_test.go
// version: 1.0.1
// guid: 1c7e4a93-8d25-4b6f-9e30-5a2f8c1d7b46
// last-edited: 2026-12-07

package executor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// Cells of the app's start floor (design task-start-app-corequirement v1.5.1,
// section 9), on Batman fixtures: gotham.sweep is floored on gotham:watch,
// gotham.patrol is not, both start under gotham:run.

const floorScope rbac.Permission = "gotham:watch"

func floorRig(t *testing.T, edits ...func(*Options)) *harness {
	t.Helper()
	run := func(c *tasks.Common) { c.Perms.Start = rbac.Need("gotham:run") }
	return newHarness(t, []tasks.Definition{
		taskDef("gotham.sweep", okBody, run),
		taskDef("gotham.patrol", okBody, run),
		taskDef("gotham.beacon", okBody, func(c *tasks.Common) { c.Perms.Start = rbac.AllOf("gotham:run", "gotham:signal") }),
	}, func(o *Options) {
		o.Catalog = catalogWith(t, "gotham:run", floorScope, "gotham:signal", "gotham:cape")
		o.StartCoRequirements = map[tasks.Kind]rbac.Requirement{
			"gotham.sweep":  rbac.AllOf(floorScope),
			"gotham.beacon": rbac.AllOf("gotham:cape"),
		}
		for _, e := range edits {
			e(o)
		}
	})
}

func asFloorErr(t *testing.T, err error) *tasks.StartCoRequirementError {
	t.Helper()
	var fe *tasks.StartCoRequirementError
	if !errors.As(err, &fe) {
		t.Fatalf("err = %v, want a *tasks.StartCoRequirementError", err)
	}
	if !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("the floor refusal does not unwrap to tasks.ErrNotPermitted: %v", err)
	}
	return fe
}

// C1, C2, C3: a person (session or API key) needs Start AND the floor, judged
// apart; the unfloored kind needs Start alone.
func TestStartFloor_PersonNeedsStartAndFloor(t *testing.T) {
	h := floorRig(t)
	live := tasks.StartRequest{Mode: tasks.ModeRequestLive}
	_, err := h.x.Start(asUser("bruce", "gotham:run"), "gotham.sweep", live)
	if fe := asFloorErr(t, err); fe.Missing != floorScope || fe.Kind != "gotham.sweep" {
		t.Errorf("refusal = %+v, want kind gotham.sweep missing %s", fe, floorScope)
	}
	if _, err := h.x.Start(asUser("bruce", "gotham:run", floorScope), "gotham.sweep", live); err != nil {
		t.Errorf("Start with Start and the floor: %v, want started", err)
	}
	if _, err := h.x.Start(asUser("bruce", "gotham:run"), "gotham.patrol", live); err != nil {
		t.Errorf("Start of the unfloored kind: %v, want started", err)
	}
	if _, err := h.x.Start(asUser("bruce", floorScope), "gotham.sweep", live); err == nil || errors.As(err, new(*tasks.StartCoRequirementError)) {
		t.Errorf("Start short of Start: %v, want Start's own refusal, not the floor's", err)
	}
}

// C4 / step 4: a module's own client outside a request is judged against that
// module's system grants: gotham's system actor holds what gotham's kinds' Starts
// name, which is not the floor here.
func TestStartFloor_ModuleClientOutsideARequestIsJudgedOnItsGrants(t *testing.T) {
	h := floorRig(t)
	mc, err := ModuleClient(h.x, "gotham")
	if err != nil {
		t.Fatal(err)
	}
	_, err = mc.Start(context.Background(), "gotham.sweep", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	asFloorErr(t, err)

	// When a gotham kind names the floor scope in its Start, the module's system
	// actor holds it, and the same start passes (P4b flips the day that happens).
	h2 := floorRig(t, func(o *Options) {
		o.Definitions = append(o.Definitions, taskDef("gotham.tower", okBody, func(c *tasks.Common) { c.Perms.Start = rbac.Need(floorScope) }))
	})
	mc2, err := ModuleClient(h2.x, "gotham")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := mc2.Start(context.Background(), "gotham.sweep", tasks.StartRequest{Mode: tasks.ModeRequestLive}); err != nil {
		t.Errorf("module client start when the module holds the floor: %v, want started", err)
	}
}

// C22c, C23d: the steps that Start now refuses first (R1, R2) are pinned on
// permitFloor itself, so dropping one is seen.
func TestStartFloor_DirectSteps(t *testing.T) {
	h := floorRig(t)
	d := h.e.defs["gotham.sweep"]
	system := tasks.Actor{AuthMethod: systemMethod, System: "gotham"}
	person := tasks.Actor{UserID: "bruce", AuthMethod: "session"}

	t.Run("4' a system actor with no checker and no origin", func(t *testing.T) {
		fe := asFloorErr(t, h.e.permitFloor(d, system, starter{}))
		if fe.Missing != floorScope {
			t.Errorf("Missing = %s, want %s", fe.Missing, floorScope)
		}
	})
	t.Run("6 a person with no checker", func(t *testing.T) {
		asFloorErr(t, h.e.permitFloor(d, person, starter{}))
	})
	t.Run("3 before 6: a person's child covered by its parent", func(t *testing.T) {
		parent := h.e.defs["gotham.patrol"]
		withFloor := *parent
		withFloor.c.Perms.Start = rbac.AllOf("gotham:run", floorScope)
		if err := h.e.permitFloor(d, person, starter{parent: &withFloor}); err != nil {
			t.Errorf("child covered by the parent's Start: %v, want admitted", err)
		}
		fe := asFloorErr(t, h.e.permitFloor(d, person, starter{parent: parent}))
		if fe.Parent != "gotham.patrol" || fe.Missing != floorScope {
			t.Errorf("uncovered child refusal = %+v, want parent gotham.patrol missing %s", fe, floorScope)
		}
	})
	t.Run("the floor is never keyed on Actor.System", func(t *testing.T) {
		// A forged {system, gotham} with a person's checker is not a skip either.
		asFloorErr(t, h.e.permitFloor(d, system, starter{who: grants{"gotham:run": true}}))
	})
}

// C11a-e, C28: the minted origins skip the floor; a string alone never does.
func TestStartFloor_MintedOriginsSkip(t *testing.T) {
	h := floorRig(t)
	d := h.e.defs["gotham.sweep"]
	system := tasks.Actor{AuthMethod: systemMethod, System: "gotham"}
	declared := func(k tasks.Kind) bool { return k == "gotham.sweep" }
	none := func(tasks.Kind) bool { return false }
	for name, s := range map[string]starter{
		"schedule":         {origin: startOrigin{kind: originSchedule}},
		"outbox":           {origin: startOrigin{kind: originOutbox}},
		"relay-nudge":      {origin: startOrigin{kind: originRelayNudge}},
		"debounce flush":   {origin: startOrigin{kind: originDebounce}},
		"declared service": {origin: startOrigin{kind: originService, service: "oracle", declares: declared, parentRun: "r1"}},
		"system child":     {parent: h.e.defs["gotham.patrol"], parentOrigin: recordedSchedule, parentRun: "r1"},
	} {
		if err := h.e.permitFloor(d, system, s); err != nil {
			t.Errorf("%s: %v, want the floor skipped", name, err)
		}
	}
	for name, s := range map[string]starter{
		"undeclared service": {origin: startOrigin{kind: originService, service: "oracle", declares: none, parentRun: "r1"}},
		"service off a run":  {origin: startOrigin{kind: originService, service: "oracle", declares: declared}},
		"window member":      {origin: startOrigin{kind: originWindowMember, parentRun: "r1"}},
		"plain StartIn":      {},
	} {
		if err := h.e.permitFloor(d, system, s); !errors.As(err, new(*tasks.StartCoRequirementError)) {
			t.Errorf("%s: %v, want the floor refusal (step 4')", name, err)
		}
	}
}

// C12a, C24 part 2, C28, C11f: an rc.Enqueue's floor is covered by what its
// parent was admitted on, read from the parent's origin and actor, never from a
// stored system spelling on a person's run.
func TestStartFloor_ChildCoverage(t *testing.T) {
	h := floorRig(t)
	d := h.e.defs["gotham.sweep"]
	person := tasks.Actor{UserID: "bruce", AuthMethod: "session"}
	system := tasks.Actor{AuthMethod: systemMethod, System: "gotham"}
	patrol := h.e.defs["gotham.patrol"]

	// A person's run whose stored origin says schedule (seeded past the importer)
	// is still a person's parent: not covered, so refused.
	if err := h.e.permitFloor(d, person, starter{parent: patrol, parentOrigin: recordedSchedule}); !errors.As(err, new(*tasks.StartCoRequirementError)) {
		t.Errorf("person's child under a stored schedule origin: %v, want refused", err)
	}
	// A relay-nudge parent confers nothing.
	if err := h.e.permitFloor(d, system, starter{parent: patrol, parentOrigin: recordedRelayNudge}); !errors.As(err, new(*tasks.StartCoRequirementError)) {
		t.Errorf("relay-nudge parent: %v, want refused", err)
	}
	// A service-staged parent: judged on the actor's module grants (none here).
	if err := h.e.permitFloor(d, system, starter{parent: patrol, parentOrigin: recordedService + "oracle:r1"}); !errors.As(err, new(*tasks.StartCoRequirementError)) {
		t.Errorf("service parent: %v, want refused on gotham's grants", err)
	}
	// The parent's own floor counts toward coverage (C27's shape): beacon is
	// floored on gotham:cape, so a child floored on gotham:cape is covered.
	h.e.floors["gotham.patrol"] = rbac.AllOf("gotham:cape")
	defer delete(h.e.floors, "gotham.patrol")
	if err := h.e.permitFloor(h.e.defs["gotham.patrol"], person, starter{parent: h.e.defs["gotham.beacon"]}); err != nil {
		t.Errorf("child floored on the parent's floor scope: %v, want admitted", err)
	}
}

// C10: a window started by a person also needs each member's floor (defence in
// depth: P7 keeps floors off scheduled kinds, so no member carries one).
func TestStartFloor_WindowMembersFloor(t *testing.T) {
	h := floorRig(t, func(o *Options) {
		o.Definitions = append(o.Definitions, taskDef(string(tasks.WindowNightly), okBody, func(c *tasks.Common) { c.Perms.Start = rbac.Need("core:tasks.manage") }))
		o.WindowMembers = func(string) []tasks.Kind { return []tasks.Kind{"gotham.sweep"} }
	})
	d := h.e.defs[tasks.WindowNightly]
	_, err := h.e.permitWindow(d, starter{who: grants{"core:tasks.manage": true, "gotham:run": true}})
	if fe := asFloorErr(t, err); fe.Kind != "gotham.sweep" {
		t.Errorf("refusal names %s, want the member gotham.sweep", fe.Kind)
	}
	if _, err := h.e.permitWindow(d, starter{who: grants{"core:tasks.manage": true, "gotham:run": true, floorScope: true}}); err != nil {
		t.Errorf("window with the member's floor: %v, want admitted", err)
	}
}

// C13a: cancel never reads the floor (it lives outside Perms).
func TestStartFloor_CancelIgnoresTheFloor(t *testing.T) {
	h := floorRig(t)
	id := h.start("gotham.sweep", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err := h.x.Cancel(asUser("bruce", "gotham:run"), id); err != nil && strings.Contains(err.Error(), "co-requirement") {
		t.Errorf("cancel judged the floor: %v", err)
	}
}

// New refuses a floor it cannot apply (the kernel filtered the map already).
func TestStartFloor_NewRefusesABadMap(t *testing.T) {
	for name, m := range map[string]map[tasks.Kind]rbac.Requirement{
		"unknown kind": {"gotham.nowhere": rbac.AllOf(floorScope)},
		"AnyOf":        {"gotham.sweep": rbac.AnyOf(floorScope)},
		"zero":         {"gotham.sweep": {}},
	} {
		o := Options{Definitions: []tasks.Definition{taskDef("gotham.sweep", okBody)}, StartCoRequirements: m, InstrumentsOff: true, Logger: quietLogger()}
		if _, err := New(o); err == nil {
			t.Errorf("%s: New accepted it", name)
		}
	}
}

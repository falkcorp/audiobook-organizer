// file: core/kernel/start_corequirements_test.go
// version: 1.2.0
// guid: 0e6c3a85-9b17-4d42-a8f3-1d5b7e2c9f40
// last-edited: 2026-12-06

package kernel

import (
	"errors"
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

func robinSignal() testModule {
	return mod("robin", func(r *module.Registrar) error {
		r.Tasks(tasks.Task("robin.signal", tasks.TaskSpec[struct{}, struct{}]{
			Title: "Signal", Effects: tasks.ReadOnly(), Perms: tasks.Permissions{Start: rbac.Need("robin:signal"), Manage: rbac.Need("robin:signal")},
			Resume: tasks.ResumeFromZero, Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil },
		}))
		return r.Err()
	}).with(func(m *module.Manifest) {
		m.TaskLedger = []tasks.Kind{"robin.signal"}
		m.Permissions = []rbac.PermissionSpec{{Name: "robin:signal", Title: "Signal"}, {Name: "robin:cape", Title: "Cape"}}
	})
}

// C14a (ruling Q1): completeness is always armed. A boot that registers a kind
// with no table, or with a table that leaves it out, fails naming it; a row
// for it, a floor of a declared app scope included, boots, and the executor
// then holds the floor.
func TestStartCoRequirements_CompletenessAndFloorsReachTheExecutor(t *testing.T) {
	g, _ := patroller(nil)
	c, _ := taskConfig(t, g, robinSignal())
	c.TaskStartCoRequirements = []tasks.StartCoRequirement{} // no table (a nil one takes the test default)
	_, err := newK(t, c)
	if !errors.Is(err, tasks.ErrStartCoRequirementMissing) || !strings.Contains(err.Error(), "robin.signal") {
		t.Fatalf("New with no row for robin.signal = %v, want ErrStartCoRequirementMissing naming it", err)
	}
	if !hasKind(err, module.ProblemStartCoRequirement) {
		t.Fatalf("New = %v, want a ProblemStartCoRequirement", err)
	}

	c2, _ := taskConfig(t, g, robinSignal())
	rows := noneRows(c2.Modules)
	rows = slices.DeleteFunc(rows, func(r tasks.StartCoRequirement) bool { return r.Kind == "robin.signal" })
	c2.TaskStartCoRequirements = append(rows, tasks.StartCoRequirement{Kind: "robin.signal", Need: rbac.AllOf("robin:cape")})
	k := mustNew(t, c2)
	if f := k.startFloors(k.taskDefinitions()); f["robin.signal"].String() != rbac.AllOf("robin:cape").String() {
		t.Fatalf("startFloors = %v, want robin.signal floored on robin:cape", f)
	}
}

// C14b: a row naming a kind nobody knows is refused at boot.
func TestStartCoRequirements_UnknownKindRefused(t *testing.T) {
	g, _ := patroller(nil)
	c, _ := taskConfig(t, g, robinSignal())
	c.TaskStartCoRequirements = append(noneRows(c.Modules), tasks.StartCoRequirement{Kind: "joker.gas", None: "x"})
	if _, err := newK(t, c); !errors.Is(err, tasks.ErrStartCoRequirementKind) {
		t.Fatalf("New = %v, want ErrStartCoRequirementKind", err)
	}
}

// C14c: the app's one table serves a boot with a module disabled. A row of the
// disabled module's kind, and a floor naming its declared scope, are accepted
// (its names stay reserved, 06 §6.5.1 P1); the floor names a scope of no
// enabled module, so no one holds it (fail closed). A row in a disabled
// module's namespace still has to be well formed.
func TestStartCoRequirements_DisabledModuleRowsStayReserved(t *testing.T) {
	g, _ := patroller(nil)
	off := func(m *module.Manifest) { m.DefaultEnabled = false }
	c, _ := taskConfig(t, g, robinSignal().with(off))
	notRobin := func(rows []tasks.StartCoRequirement) []tasks.StartCoRequirement {
		return slices.DeleteFunc(rows, func(r tasks.StartCoRequirement) bool { return r.Kind.Module() == "robin" })
	}
	c.TaskStartCoRequirements = append(notRobin(noneRows(c.Modules)),
		tasks.StartCoRequirement{Kind: "robin.signal", Need: rbac.AllOf("robin:cape")},
		tasks.StartCoRequirement{Kind: "robin.later", None: "a kind the disabled module would register"})
	k := mustNew(t, c)
	if f := k.startFloors(k.taskDefinitions()); len(f) != 0 {
		t.Fatalf("startFloors = %v, want none: robin registers nothing", f)
	}

	c2, _ := taskConfig(t, g, robinSignal().with(off))
	c2.TaskStartCoRequirements = append(notRobin(noneRows(c2.Modules)), tasks.StartCoRequirement{Kind: "robin.signal", Need: rbac.AllOf("robin:mask")})
	if _, err := newK(t, c2); !errors.Is(err, tasks.ErrStartCoRequirementUnregistered) {
		t.Fatalf("New with a floor on an undeclared scope = %v, want ErrStartCoRequirementUnregistered", err)
	}
}

// A RouteStarts arm replaces Start for its starts, so its Req is held to
// Start's namespace rule: a scope of another module is refused at P7.
func TestRouteStarts_ArmReqNamespace(t *testing.T) {
	g, _ := patroller(nil)
	robin := mod("robin", func(r *module.Registrar) error {
		r.Tasks(tasks.Task("robin.signal", tasks.TaskSpec[struct{}, struct{}]{
			Title: "Signal", Effects: tasks.ReadOnly(),
			Perms: tasks.Permissions{Start: rbac.Need("robin:signal"), Manage: rbac.Need("robin:signal"),
				RouteStarts: map[string]tasks.RouteStart{"beacon": {Route: "POST /beacon", Req: rbac.Need("joker:gas")}}},
			Resume: tasks.ResumeFromZero, Run: func(*tasks.RC, struct{}) (struct{}, error) { return struct{}{}, nil },
		}))
		return r.Err()
	}).with(func(m *module.Manifest) {
		m.TaskLedger = []tasks.Kind{"robin.signal"}
		m.Permissions = []rbac.PermissionSpec{{Name: "robin:signal", Title: "Signal"}}
	})
	c, _ := taskConfig(t, g, robin)
	c.TaskStartCoRequirements = noneRows(c.Modules)
	_, err := newK(t, c)
	if !hasKind(err, module.ProblemPermissionNamespace) || !strings.Contains(err.Error(), "route arm") {
		t.Fatalf("New = %v, want a ProblemPermissionNamespace naming the route arm", err)
	}
}

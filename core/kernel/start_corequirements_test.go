// file: core/kernel/start_corequirements_test.go
// version: 1.0.0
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

func robinSignal() module.Module {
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

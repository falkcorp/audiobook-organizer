// file: core/tasks/corequirement_test.go
// version: 1.0.0
// guid: 9a3d6f28-4c71-4e05-b8a2-7f1e5c0d9b63
// last-edited: 2026-12-06

package tasks_test

import (
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

func coCatalog(t *testing.T) *rbac.Catalog {
	t.Helper()
	cat, err := rbac.NewCatalog(append(rbac.CoreScopes(),
		rbac.PermissionSpec{Name: "gotham:watch", Title: "watch", Description: "fixture"},
		rbac.PermissionSpec{Name: "gotham:vault", Title: "vault", Description: "fixture", AuthRequired: true},
		rbac.PermissionSpec{Name: "gotham:secret", Title: "secret", Description: "fixture", Sensitive: true},
	)...)
	if err != nil {
		t.Fatal(err)
	}
	return cat
}

// C14a-d, C15: each refused shape is refused with its sentinel; a clean table
// passes; completeness fires for a nil table.
func TestCheckStartCoRequirements(t *testing.T) {
	cat := coCatalog(t)
	known := func(k tasks.Kind) bool { return k == "gotham.sweep" || k == "gotham.patrol" || k == "gotham.timer" }
	reg := []tasks.Kind{"gotham.sweep", "gotham.patrol", "gotham.timer", tasks.WindowNightly}
	sched := func(k tasks.Kind) bool { return k == "gotham.timer" }
	good := []tasks.StartCoRequirement{
		{Kind: "gotham.sweep", Need: rbac.AllOf("gotham:watch")},
		{Kind: "gotham.patrol", None: "reviewed"},
		{Kind: "gotham.timer", None: "scheduled"},
	}
	if errs := tasks.CheckStartCoRequirements(good, known, reg, sched, cat); len(errs) != 0 {
		t.Fatalf("clean table: %v", errs)
	}
	if errs := tasks.CheckStartCoRequirements(good, known, reg, sched, nil); !has(errs, tasks.ErrStartCoRequirementUnregistered) {
		t.Errorf("no catalog: %v", errs)
	}
	with := func(r tasks.StartCoRequirement) []tasks.StartCoRequirement {
		return append([]tasks.StartCoRequirement{r}, good[1:]...)
	}
	for name, c := range map[string]struct {
		rows []tasks.StartCoRequirement
		want error
	}{
		"nil table":       {nil, tasks.ErrStartCoRequirementMissing},
		"missing row":     {good[:2], tasks.ErrStartCoRequirementMissing},
		"unknown kind":    {append(good, tasks.StartCoRequirement{Kind: "joker.gas", None: "x"}), tasks.ErrStartCoRequirementKind},
		"window kind":     {append(good, tasks.StartCoRequirement{Kind: tasks.WindowNightly, None: "x"}), tasks.ErrStartCoRequirementKind},
		"duplicate":       {append(good, good[1]), tasks.ErrStartCoRequirementDuplicate},
		"both":            {with(tasks.StartCoRequirement{Kind: "gotham.sweep", Need: rbac.AllOf("gotham:watch"), None: "x"}), tasks.ErrStartCoRequirementShape},
		"neither":         {with(tasks.StartCoRequirement{Kind: "gotham.sweep"}), tasks.ErrStartCoRequirementShape},
		"AnyOf":           {with(tasks.StartCoRequirement{Kind: "gotham.sweep", Need: rbac.AnyOf("gotham:watch")}), tasks.ErrStartCoRequirementShape},
		"Public":          {with(tasks.StartCoRequirement{Kind: "gotham.sweep", Need: rbac.Public}), tasks.ErrStartCoRequirementScope},
		"core:admin":      {with(tasks.StartCoRequirement{Kind: "gotham.sweep", Need: rbac.AllOf(rbac.CoreAdmin)}), tasks.ErrStartCoRequirementScope},
		"core scope":      {with(tasks.StartCoRequirement{Kind: "gotham.sweep", Need: rbac.AllOf("core:tasks.manage")}), tasks.ErrStartCoRequirementScope},
		"unregistered":    {with(tasks.StartCoRequirement{Kind: "gotham.sweep", Need: rbac.AllOf("gotham:nope")}), tasks.ErrStartCoRequirementUnregistered},
		"sensitive":       {with(tasks.StartCoRequirement{Kind: "gotham.sweep", Need: rbac.AllOf("gotham:secret")}), tasks.ErrStartCoRequirementRestricted},
		"floor+schedule":  {append([]tasks.StartCoRequirement{good[0], good[1]}, tasks.StartCoRequirement{Kind: "gotham.timer", Need: rbac.AllOf("gotham:watch")}), tasks.ErrStartCoRequirementSchedule},
		"authrequired ok": {with(tasks.StartCoRequirement{Kind: "gotham.sweep", Need: rbac.AllOf("gotham:vault")}), nil},
	} {
		errs := tasks.CheckStartCoRequirements(c.rows, known, reg, sched, cat)
		if c.want == nil {
			if len(errs) != 0 {
				t.Errorf("%s: %v, want none", name, errs)
			}
			continue
		}
		if !has(errs, c.want) {
			t.Errorf("%s: %v, want %v", name, errs, c.want)
		}
	}
}

func has(errs []error, target error) bool {
	for _, e := range errs {
		if errors.Is(e, target) {
			return true
		}
	}
	return false
}

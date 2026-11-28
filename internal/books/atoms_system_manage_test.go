// file: internal/books/atoms_system_manage_test.go
// version: 0.1.0
// guid: 9c1e5a47-2b83-4d60-8f19-a6d37e0b4c52
// last-edited: 2026-11-28

package books

import (
	"slices"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
)

// TestAtomTable_SystemManageIsOnlyInSettingsManage: core:system.manage is held
// through HEAD's settings.manage atom and no other path. Core's diagnostics
// export starts under core:system.manage alone (F5-18 S4), which is HEAD's
// diagnostics.export (settings.manage) only while this holds: a second atom, an
// implication, a default grant or a seed role that carried the scope would let
// someone start the export who could not at HEAD. Each path is checked over the
// catalog books composes with core's.
func TestAtomTable_SystemManageIsOnlyInSettingsManage(t *testing.T) {
	const scope rbac.Permission = "core:system.manage"
	var rows []string
	for _, a := range AtomTable() {
		if slices.Contains(a.Scopes, scope) {
			rows = append(rows, a.Name)
		}
	}
	if !slices.Equal(rows, []string{"settings.manage"}) {
		t.Errorf("atoms naming %s = %v, want [settings.manage]", scope, rows)
	}

	decl, err := buildIdentityDecl()
	if err != nil {
		t.Fatal(err)
	}
	spec, ok := decl.catalog.Lookup(scope)
	if !ok {
		t.Fatalf("%s is not in the composed catalog", scope)
	}
	if len(spec.DefaultGrants) != 0 {
		t.Errorf("%s is a default grant of %v", scope, spec.DefaultGrants)
	}
	for s := range decl.catalog.All() {
		if s.Name == scope {
			continue
		}
		if slices.Contains(decl.catalog.Expand(s.Name), scope) {
			t.Errorf("%s implies %s", s.Name, scope)
		}
	}
	for _, seed := range decl.seeds {
		held := false
		for _, p := range seed.Permissions {
			if slices.Contains(decl.catalog.Expand(p), scope) {
				held = true
			}
		}
		// admin's {core:admin} implies every scope by rule, not by a grant of this one.
		if held && seed.ID != "admin" {
			t.Errorf("seed role %s holds %s: %v", seed.ID, scope, seed.Permissions)
		}
	}
}

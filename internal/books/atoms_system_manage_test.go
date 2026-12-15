// file: internal/books/atoms_system_manage_test.go
// guid: 9c1e5a47-2b83-4d60-8f19-a6d37e0b4c52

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
	// The seed roles: editor and viewer get the catalog's DefaultGrants (core's
	// seed), books' own roles their declared sets. admin's {core:admin} implies
	// every scope by rule, not by a grant of this one, so it is not checked.
	seeds := map[string][]rbac.Permission{}
	for s := range decl.catalog.All() {
		for _, role := range s.DefaultGrants {
			seeds[string(role)] = append(seeds[string(role)], s.Name)
		}
	}
	for _, r := range booksRoles() {
		seeds[string(r.Name)] = r.Permissions
	}
	for id, perms := range seeds {
		for _, p := range perms {
			if slices.Contains(decl.catalog.Expand(p), scope) {
				t.Errorf("seed role %s holds %s: %v", id, scope, perms)
				break
			}
		}
	}
}

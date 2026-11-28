// file: internal/books/cutover/identity_settings_managers_test.go
// version: 1.0.0
// guid: 2d6f9a14-8c37-4b50-a1e8-5c0b73d9f426
// last-edited: 2026-11-28

package cutover

import (
	"slices"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/rbac"
)

// Who holds core:system.manage after the identity cutover. Core's diagnostics
// export and the module parents' children start under it, and HEAD gates the same
// surfaces with the settings.manage atom, so the cutover is a narrowing for a
// settings manager only if the atom's native scopes (core:system.manage among them)
// reach every account that held the atom. The path, in the order the rows travel:
//
//   - a HEAD role row lists atom names; M3's verdictOf maps them through the atom
//     table (scopesOf: the union of each atom's scopes) and rbac.WithAmbient to the
//     custom role's permissions, so a role that lists settings.manage holds all
//     eight of that row's scopes, core:system.manage included;
//   - the seed roles' rows are deleted and core's seed supplies them: admin is
//     {core:admin}, which implies every scope by rule, editor and viewer are the
//     catalog's DefaultGrants, and the catalog refuses a DefaultGrant of an
//     AuthRequired or a *:settings.manage scope (rbac ErrRestrictedGrant), so those
//     two never held the atom at HEAD and do not hold it now;
//   - a key's scopes are its atoms' scopes intersected with its owner's set
//     (KeyScoper.Scopes), so a key of a settings manager that names the atom, or
//     names none, holds core:system.manage, and one whose owner never held the atom
//     does not.
//
// The catalog marks core:system.manage AuthRequired and not Sensitive: a key or a
// delegated session holds it as an interactive session does, and only the
// auth-disabled principal drops it (its checker drops the AuthRequired members of
// an AllOf and requires the rest), which is the same whether the rule was HEAD's
// or core's.
const (
	smRoleOnly = "01M7SM0000000000000000R001" // settings.manage alone
	smRolePlus = "01M7SM0000000000000000R002" // settings.manage and library.view
	smRoleLib  = "01M7SM0000000000000000R003" // library.view alone
	smLucius   = "01M7SM0000000000000000U001"
	smLuke     = "01M7SM0000000000000000U002"
	smTim      = "01M7SM0000000000000000U003"
	smKeyOwn   = "01M7SM0000000000000000K001" // renee.montoya's, naming settings.manage
	smKeyEmpty = "01M7SM0000000000000000K002" // renee.montoya's, naming nothing
	smKeyOut   = "01M7SM0000000000000000K003" // stephanie.brown's, naming settings.manage
)

func headRoleRow(id, name string, atoms ...string) []seedRow {
	return []seedRow{
		{"role:" + id, map[string]any{"id": id, "name": name, "permissions": atoms,
			"created_at": "2026-11-10T11:00:00Z", "updated_at": "2026-11-10T11:00:00Z", "version": 1}},
		{"idx:role:name:" + strings.ToLower(name), id},
	}
}

// TestIdentityCutover_SettingsManagersKeepSystemManage: every account that held
// the settings.manage atom at HEAD holds core:system.manage and the rest of the
// atom's scopes after M3, and no account that did not hold it gains the scope.
func TestIdentityCutover_SettingsManagersKeepSystemManage(t *testing.T) {
	const sysManage = "core:system.manage"
	var atom []string // the settings.manage row's scopes, from the table M3 runs over
	for _, a := range idAtoms() {
		if a.Name == "settings.manage" {
			atom = scopeStrings(a.Scopes)
		}
	}
	if !slices.Contains(atom, sysManage) {
		t.Fatalf("the settings.manage row %v does not name %s", atom, sysManage)
	}
	r := newIDRig(t, "overlay", idRows(rowsOf(
		headRoleRow(smRoleOnly, "Gotham Operator", "settings.manage"),
		headRoleRow(smRolePlus, "Gotham Operator Plus", "settings.manage", "library.view"),
		headRoleRow(smRoleLib, "Gotham Reader", "library.view"),
		headUserRows(smLucius, "renee.montoya", []string{smRoleOnly}, "active"),
		headUserRows(smLuke, "harvey.bullock", []string{smRolePlus}, "active"),
		headUserRows(smTim, "stephanie.brown", []string{smRoleLib}, "active"),
		headKeyRows(smKeyOwn, smLucius, "wayne-enterprises-sm-a", []string{"settings.manage"}, "active"),
		headKeyRows(smKeyEmpty, smLucius, "wayne-enterprises-sm-b", nil, "active"),
		headKeyRows(smKeyOut, smTim, "wayne-enterprises-sm-c", []string{"settings.manage"}, "active"),
	)...))
	snap, err := r.run(t)
	if err != nil {
		t.Fatalf("M3: %v\n%s", err, r.logs.String())
	}

	// held: the account's native role set holds the scope (its custom roles'
	// permissions, or core:admin from the admin seed).
	held := func(roles []rbac.RoleName, scope rbac.Permission) bool {
		for _, name := range roles {
			if name == "admin" {
				return true
			}
			if role, ok := snap.Roles[string(name)]; ok && slices.Contains(role.Added, scope) {
				return true
			}
		}
		return false
	}
	// holdsAtom: the HEAD rule, by the account's HEAD role IDs.
	headHolders := map[string]bool{uAdmin: true, smLucius: true, smLuke: true, smTim: false, uDick: false, uTalia: false}
	for id, headHolds := range headHolders {
		u := snap.Users[id].User
		if got := held(u.Roles, sysManage); got != headHolds {
			t.Errorf("user %s (roles %v): holds %s after M3 = %v, held settings.manage at HEAD = %v", u.Username, u.Roles, sysManage, got, headHolds)
		}
	}

	// A role that lists the atom holds the whole row and nothing of core:admin.
	for _, id := range []string{smRoleOnly, smRolePlus} {
		role := snap.Roles[string(nativeRoleName(id))]
		for _, s := range atom {
			if !slices.Contains(scopeStrings(role.Added), s) {
				t.Errorf("role %s lacks %s of the settings.manage row", role.Name, s)
			}
		}
		if rbac.GrantsAdmin(role.Added) {
			t.Errorf("role %s grants core:admin", role.Name)
		}
	}
	if got, want := scopeStrings(snap.Roles[string(nativeRoleName(smRoleOnly))].Added), withAmbientScopes(atom...); !slices.Equal(got, want) {
		t.Errorf("a settings.manage-only role holds %v, want exactly the row and the ambient scopes %v", got, want)
	}
	if role := snap.Roles[string(nativeRoleName(smRoleLib))]; slices.Contains(role.Added, sysManage) {
		t.Errorf("a library.view role holds %s: %v", sysManage, role.Added)
	}

	// Keys: the atom, or the owner's whole set, under an owner who held it; the
	// atom under an owner who did not hold it is the ambient scopes alone.
	for _, c := range []struct {
		id, why string
		want    []string
	}{
		{smKeyOwn, "a settings manager's key naming the atom", withAmbientScopes(atom...)},
		{smKeyEmpty, "a settings manager's key naming no atom: the owner's whole set", withAmbientScopes(atom...)},
		{smKeyOut, "a key naming the atom under an owner who never held it", withAmbientScopes()},
	} {
		if got := scopeStrings(snap.Keys[c.id].Key.Scopes); !slices.Equal(got, c.want) {
			t.Errorf("key %s: %s\n got %v\nwant %v", c.id, c.why, got, c.want)
		}
	}
}

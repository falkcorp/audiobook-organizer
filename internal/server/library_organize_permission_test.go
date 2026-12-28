// file: internal/server/library_organize_permission_test.go
// guid: 7e41c5a2-93d0-4b8e-a6f7-0c2d58b1e394

package server

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// library.organize moves files across the whole library. Until 2026-12-03 its
// def declared scan.trigger, which is only the start route's blanket floor, so
// a role that could start a scan could also reorganize the library. These tests
// write the expected permission out in full (not derived from the def) so they
// fail if the def regresses.

// seededRolePermissions is the permission set auth.SeedRoles gives each seed
// role, read by running the real seeding against a recording store, so this
// test follows the seed source instead of repeating its lists.
type seedRecorder struct {
	database.RoleStore
	roles map[string][]auth.Permission
}

func (r *seedRecorder) GetRoleByID(string) (*database.Role, error) { return nil, nil }
func (r *seedRecorder) CreateRole(role *database.Role) (*database.Role, error) {
	r.roles[role.ID] = role.Permissions
	return role, nil
}

func seededRolePermissions(t *testing.T) map[string][]auth.Permission {
	t.Helper()
	rec := &seedRecorder{roles: map[string][]auth.Permission{}}
	_, _, err := auth.SeedRoles(rec)
	require.NoError(t, err)
	return rec.roles
}

// The seeded admin and editor roles hold what an organize needs: the change
// narrowed custom roles that hold scan.trigger without library.organize, not
// the seeded ones. The viewer and fp-worker roles never could start one.
func TestLibraryOrganize_SeededRolesFollowTheSeed(t *testing.T) {
	organize := []auth.Permission{auth.PermScanTrigger, auth.PermLibraryOrganize}
	roles := seededRolePermissions(t)
	for role, want := range map[string]bool{
		auth.SeedRoleAdmin: true, auth.SeedRoleEditor: true, auth.SeedRoleViewer: false, auth.SeedRoleFPWorker: false,
	} {
		perms, ok := roles[role]
		require.True(t, ok, "%s is not seeded", role)
		holdsAll := true
		for _, p := range organize {
			holdsAll = holdsAll && slices.Contains(perms, p)
		}
		require.Equal(t, want, holdsAll, "%s may start an organize", role)
	}
}

// The native kind carries the same requirements as route scopes, and its
// module's system actor (which the scheduler starts it as) holds the union of
// its own kinds' Perms.Start by construction (core/tasks/client.go, SEC2-15),
// so the scheduled start needs no grant.
func TestLibraryOrganizeNativeKind_StartRequiresOrganizeScope(t *testing.T) {
	defs := t7ServerDefs(t, t7TestDeps(t))

	// Both scopes: books:scan is the floor every scan-family kind keeps, and
	// books:organize is the addition. Declaring only library.organize on the
	// def would have replaced the floor instead of adding to it.
	org := tasks.CommonOf(t7ByKind(t, defs, tasks.Kind("books.library.organize"))).Perms.Start
	require.ElementsMatch(t, []string{"books:scan", "books:organize"}, scopeNames(org.Permissions()))

	// library.scan keeps its own, lower requirement: only organize was tightened.
	scan := tasks.CommonOf(t7ByKind(t, defs, tasks.Kind("books.library.scan"))).Perms.Start
	require.NotContains(t, scopeNames(scan.Permissions()), "books:organize")
	require.Contains(t, scopeNames(scan.Permissions()), "books:scan")
}

func scopeNames(ps []rbac.Permission) []string {
	out := make([]string, 0, len(ps))
	for _, p := range ps {
		out = append(out, string(p))
	}
	return out
}

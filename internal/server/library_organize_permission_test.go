// file: internal/server/library_organize_permission_test.go
// guid: 7e41c5a2-93d0-4b8e-a6f7-0c2d58b1e394

package server

import (
	"context"
	"log/slog"
	"slices"
	"testing"

	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbmocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// library.organize moves files across the whole library. Until 2026-12-03 its
// def declared scan.trigger, which is only the start route's blanket floor, so
// a role that could start a scan could also reorganize the library. These tests
// write the expected permission out in full (not derived from the def) so they
// fail if the def regresses.

func organizeTestRegistry(t *testing.T) *opsregistry.Registry {
	t.Helper()
	m := dbmocks.NewMockStore(t)
	m.EXPECT().UpsertOpDefinitionV2(mock.Anything).Return(nil).Maybe()
	m.EXPECT().ListActiveOperationsV2().Return(nil, nil).Maybe()
	reg := opsregistry.New(m, slog.New(slog.DiscardHandler), 1, nil)
	// registration never dereferences the Server (see maintenance_job_op_test.go)
	require.NoError(t, (&Server{}).RegisterLibraryOrganizeOp(reg))
	return reg
}

func TestLibraryOrganizeDefRequiresLibraryOrganize(t *testing.T) {
	def, ok := organizeTestRegistry(t).Def("library.organize")
	require.True(t, ok)
	// Both, in this order: scan.trigger keeps the native kind's books:scan floor
	// (t7StartRequirement derives the requirement from this list), and
	// library.organize is what makes it refuse a scan-only caller.
	require.Equal(t, []auth.Permission{auth.PermScanTrigger, auth.PermLibraryOrganize}, def.Permissions)
}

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
	def, ok := organizeTestRegistry(t).Def("library.organize")
	require.True(t, ok)
	roles := seededRolePermissions(t)
	for role, want := range map[string]bool{
		auth.SeedRoleAdmin: true, auth.SeedRoleEditor: true, auth.SeedRoleViewer: false, auth.SeedRoleFPWorker: false,
	} {
		perms, ok := roles[role]
		require.True(t, ok, "%s is not seeded", role)
		holdsAll := true
		for _, p := range def.Permissions {
			holdsAll = holdsAll && slices.Contains(perms, p)
		}
		require.Equal(t, want, holdsAll, "%s may start an organize", role)
	}
}

// A system-initiated run (the library_organize schedule's TriggerFn,
// internal/scheduler/tasks.go) enqueues with context.Background(): no user, no
// permission set. Def permissions are enforced by the HTTP handlers, not by
// EnqueueOp, so it must still enqueue. This runs the REAL registry's EnqueueOp
// against the real def; nothing is stubbed above the store.
func TestLibraryOrganizeEnqueue_SystemRunIsNotPermissionGated(t *testing.T) {
	m := dbmocks.NewMockStore(t)
	m.EXPECT().UpsertOpDefinitionV2(mock.Anything).Return(nil).Maybe()
	m.EXPECT().ListActiveOperationsV2().Return(nil, nil).Maybe()
	var inserted int
	m.EXPECT().InsertOperationV2(mock.Anything).RunAndReturn(func(database.OperationV2Row) error {
		inserted++
		return nil
	}).Maybe()
	reg := opsregistry.New(m, slog.New(slog.DiscardHandler), 1, nil)
	require.NoError(t, (&Server{}).RegisterLibraryOrganizeOp(reg))

	id, err := reg.EnqueueOp(context.Background(), "library.organize", libraryOrganizeParams{})
	require.NoError(t, err, "a run with no principal behind it (the schedule) must not be refused")
	require.NotEmpty(t, id)
	require.Equal(t, 1, inserted)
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

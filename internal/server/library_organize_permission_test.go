// file: internal/server/library_organize_permission_test.go
// version: 1.0.0
// guid: 7e41c5a2-93d0-4b8e-a6f7-0c2d58b1e394
// last-edited: 2026-12-03

package server

import (
	"context"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbmocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opsv3"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// library.organize moves files across the whole library. Until 2026-12-03 its
// def declared scan.trigger, which is only the start route's blanket floor, so
// a role that could start a scan could also reorganize the library. These tests
// write the expected permission out in full (not derived from the def) so they
// fail if the def regresses, and drive the real start handler against the real
// def so they fail if the enforcement is bypassed.

// enqueueSpy is the real registry (so Def returns the real registered def, with
// its real Permissions) whose EnqueueOp records the call instead of running an
// organize against a test server.
type enqueueSpy struct {
	*opsregistry.Registry
	mu     sync.Mutex
	queued []string
}

func (s *enqueueSpy) EnqueueOp(_ context.Context, defID string, _ any, _ ...opsregistry.EnqueueOption) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.queued = append(s.queued, defID)
	return "op-organize-1", nil
}

func (s *enqueueSpy) enqueued() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.queued...)
}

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

// startLibraryOrganize drives POST /operations/v2 {def_id: library.organize}
// through the real handler as a caller holding perms.
func startLibraryOrganize(t *testing.T, spy *enqueueSpy, perms ...auth.Permission) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/operations/v2", strings.NewReader(`{"def_id":"library.organize"}`))
	req.Header.Set("Content-Type", "application/json")
	c.Request = req.WithContext(auth.WithPermissions(req.Context(), perms))
	handlers.NewOperationsV2Handler(nil, spy, nil, true).TriggerOperationV2(c)
	return w
}

func TestLibraryOrganizeStart_ScanTriggerAloneIsRefused(t *testing.T) {
	spy := &enqueueSpy{Registry: organizeTestRegistry(t)}
	w := startLibraryOrganize(t, spy, auth.PermScanTrigger)

	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "permission denied: library.organize")
	require.Empty(t, spy.enqueued(), "a refused caller must not enqueue the organize")
}

func TestLibraryOrganizeStart_LibraryOrganizeHolderRuns(t *testing.T) {
	spy := &enqueueSpy{Registry: organizeTestRegistry(t)}
	w := startLibraryOrganize(t, spy, auth.PermScanTrigger, auth.PermLibraryOrganize)

	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "op-organize-1")
	require.Equal(t, []string{"library.organize"}, spy.enqueued())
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

// The seeded admin and editor roles keep starting an organize: the change
// narrows custom roles that hold scan.trigger without library.organize, not
// the seeded ones. The viewer and fp-worker roles never could.
func TestLibraryOrganizeStart_SeededRolesFollowTheSeed(t *testing.T) {
	roles := seededRolePermissions(t)
	require.Contains(t, roles, auth.SeedRoleAdmin)
	require.Contains(t, roles, auth.SeedRoleEditor)
	require.Contains(t, roles, auth.SeedRoleViewer)
	require.Contains(t, roles, auth.SeedRoleFPWorker)

	for role, perms := range roles {
		wantRuns := slices.Contains(perms, auth.PermScanTrigger) && slices.Contains(perms, auth.PermLibraryOrganize)
		t.Run(role, func(t *testing.T) {
			spy := &enqueueSpy{Registry: organizeTestRegistry(t)}
			w := startLibraryOrganize(t, spy, perms...)
			if wantRuns {
				require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
			} else {
				require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
				require.Empty(t, spy.enqueued())
			}
		})
	}
	// Non-vacuous: the two roles an organize is meant for must be among those that run.
	for _, role := range []string{auth.SeedRoleAdmin, auth.SeedRoleEditor} {
		require.True(t, slices.Contains(roles[role], auth.PermLibraryOrganize), "%s lost library.organize", role)
		require.True(t, slices.Contains(roles[role], auth.PermScanTrigger), "%s lost scan.trigger", role)
	}
}

// v3 StartRun (POST /api/v3/ops/defs/:id/runs) judges the same declared
// permissions through its own handler. The route's floor is scan.trigger, so a
// scan-only caller reaches the handler and must be refused there. The registry
// behind it is the real one and the catalog is the server's own opsV3Defs, so
// the permissions are the ones the v3 adapter hands the handler.
func startLibraryOrganizeV3(t *testing.T, spy *enqueueSpy, perms ...auth.Permission) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	h := opsv3.New(opsv3.Deps{Defs: &opsV3Defs{reg: spy.Registry}, Enqueuer: spy})
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	req := httptest.NewRequest(http.MethodPost, "/ops/defs/library.organize/runs", strings.NewReader(`{"mode":"live"}`))
	req.Header.Set("Content-Type", "application/json")
	ctx := auth.WithPermissions(req.Context(), perms)
	ctx = auth.WithUser(ctx, &database.User{ID: "u-bruce", Username: "bruce"})
	c.Request = req.WithContext(ctx)
	c.Params = gin.Params{{Key: "id", Value: "library.organize"}}
	h.StartRun(c)
	return w
}

func TestLibraryOrganizeStartV3_ScanTriggerAloneIsRefused(t *testing.T) {
	spy := &enqueueSpy{Registry: organizeTestRegistry(t)}
	w := startLibraryOrganizeV3(t, spy, auth.PermScanTrigger)

	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	require.Contains(t, w.Body.String(), "permission denied: library.organize")
	require.Empty(t, spy.enqueued(), "a refused caller must not enqueue the organize")
}

func TestLibraryOrganizeStartV3_LibraryOrganizeHolderRuns(t *testing.T) {
	spy := &enqueueSpy{Registry: organizeTestRegistry(t)}
	w := startLibraryOrganizeV3(t, spy, auth.PermScanTrigger, auth.PermLibraryOrganize)

	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Equal(t, []string{"library.organize"}, spy.enqueued())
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

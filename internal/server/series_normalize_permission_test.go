// file: internal/server/series_normalize_permission_test.go
// version: 1.0.0
// guid: 5d2e8a14-7b30-4c96-a1f5-9e03b6c7d482
// last-edited: 2026-12-04

package server

import (
	"context"
	"net/http"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
)

// dedup.series-normalize reorganizes every book whose series it changes, so
// every run moves files, while library.edit_metadata does not grant
// file-mutation rights. The definition therefore declares library.organize too,
// and every caller-driven start reads that one declaration. These drive the
// real router (v2 start, retry and finish, v3 start) and the native kind's
// definition, with a custom role that holds library.edit_metadata and
// scan.trigger but not library.organize, the role the permission review found
// able to reorganize books on disk. Not parallel: the fixture swaps the
// process-wide config.

func seriesNormalizeSession(t *testing.T, f *credGuardFixture, name string, perms ...auth.Permission) string {
	t.Helper()
	role, err := f.store.CreateRole(&database.Role{ID: "synthetic-" + name, Name: "synthetic-" + name, Permissions: perms})
	require.NoError(t, err)
	u, err := f.store.CreateUser("synthetic-"+name, name+"@example.test", "bcrypt", "x", []string{role.ID}, "active")
	require.NoError(t, err)
	return f.sessionFor(t, u.ID)
}

func TestSeriesNormalize_StartRoutesNeedOrganize(t *testing.T) {
	f := setupCredGuardServerIdleRegistry(t)

	tagEditor := seriesNormalizeSession(t, f, "tag-editor",
		auth.PermLibraryView, auth.PermScanTrigger, auth.PermLibraryEditMetadata)
	organizer := seriesNormalizeSession(t, f, "organizer",
		auth.PermLibraryView, auth.PermScanTrigger, auth.PermLibraryEditMetadata, auth.PermLibraryOrganize)
	seededEditor := func() string {
		u, err := f.store.CreateUser("synthetic-seeded-editor", "seeded-editor@example.test", "bcrypt", "x", []string{auth.SeedRoleEditor}, "active")
		require.NoError(t, err)
		return f.sessionFor(t, u.ID)
	}()

	queued := func() int {
		rows, err := f.store.ListOperationsV2Since(time.Time{}, 500)
		require.NoError(t, err)
		return len(rows)
	}
	const canonical = "dedup.series-normalize"
	const former = "maintenance.series-normalize"
	type route struct {
		name  string
		start func(token, id string) (int, string)
	}
	post := func(token, path, body string) (int, string) {
		w := postJSONAs(f.srv, token, path, body)
		return w.Code, w.Body.String()
	}
	routes := []route{
		{"POST /api/v1/operations/v2", func(token, id string) (int, string) {
			return post(token, "/api/v1/operations/v2", `{"def_id":"`+id+`"}`)
		}},
		{"POST /api/v3/ops/runs", func(token, id string) (int, string) {
			return post(token, "/api/v3/ops/runs", `{"def":"`+id+`","mode":"live"}`)
		}},
		{"POST /api/v3/ops/defs/:id/runs", func(token, id string) (int, string) {
			return post(token, "/api/v3/ops/defs/"+id+"/runs", `{"mode":"live"}`)
		}},
	}

	// The custom role is refused on every route, by the canonical id and by the
	// former id the registry still resolves, and nothing is queued.
	before := queued()
	for _, r := range routes {
		for _, id := range []string{canonical, former} {
			code, body := r.start(tagEditor, id)
			assert.Equal(t, http.StatusForbidden, code, "%s %s by edit_metadata + scan.trigger: %s", r.name, id, body)
			assert.Contains(t, body, "permission denied: library.organize", "%s %s", r.name, id)
		}
	}
	require.Equal(t, before, queued(), "a refused start queued a run")

	// A holder of library.organize starts it on every route, as do the seeded
	// roles that hold it (editor, admin): no seeded role loses the start.
	want := before
	for _, r := range routes {
		for who, token := range map[string]string{"organizer": organizer, "seeded editor": seededEditor, "admin": f.sessionToken} {
			// A queued run of the same def may fold the next start into itself
			// (dedupe), so each start names its own route's check only: the
			// status is what is asserted, the queue is counted once below.
			code, body := r.start(token, canonical)
			assert.Equal(t, http.StatusAccepted, code, "%s by %s: %s", r.name, who, body)
		}
	}
	assert.Greater(t, queued(), want, "the allowed starts queued a run")

	// A retry replays the old run, and finish re-queues a waiting one: the same
	// refusal. Their own route gate is settings.manage, so the roles below hold
	// it and differ only in library.organize.
	tagManager := seriesNormalizeSession(t, f, "tag-manager",
		auth.PermLibraryView, auth.PermScanTrigger, auth.PermLibraryEditMetadata, auth.PermSettingsManage)
	organizeManager := seriesNormalizeSession(t, f, "organize-manager",
		auth.PermLibraryView, auth.PermScanTrigger, auth.PermLibraryEditMetadata, auth.PermSettingsManage, auth.PermLibraryOrganize)
	now := time.Now().UTC()
	require.NoError(t, f.store.InsertOperationV2(database.OperationV2Row{
		ID: "op-sn-failed", DefID: canonical, Plugin: "dedup", Status: "failed", QueuedAt: now,
	}))
	require.NoError(t, f.store.InsertOperationV2(database.OperationV2Row{
		ID: "op-sn-asking", DefID: canonical, Plugin: "dedup", Status: "interrupted_ask", QueuedAt: now,
	}))
	count := queued()
	code, body := post(tagManager, "/api/v1/operations/v2/op-sn-failed/retry", `{}`)
	assert.Equal(t, http.StatusForbidden, code, "retry by edit_metadata + settings.manage: %s", body)
	assert.Contains(t, body, "permission denied: library.organize")
	code, body = post(tagManager, "/api/v1/operations/v2/op-sn-asking/finish", `{}`)
	assert.Equal(t, http.StatusForbidden, code, "finish by edit_metadata + settings.manage: %s", body)
	assert.Contains(t, body, "permission denied: library.organize")
	asking, err := f.store.GetOperationV2("op-sn-asking")
	require.NoError(t, err)
	assert.Equal(t, "interrupted_ask", asking.Status, "a refused finish re-queued the run")
	assert.Equal(t, count, queued(), "a refused retry queued a run")

	code, body = post(organizeManager, "/api/v1/operations/v2/op-sn-failed/retry", `{}`)
	assert.Equal(t, http.StatusAccepted, code, "retry by an organizer: %s", body)
}

// A run enqueued with no principal (the scheduler's series_normalize task, the
// maintenance window) is not asked for any permission: the check is in the
// routes, not in EnqueueOp.
func TestSeriesNormalize_SystemEnqueueIsNotAsked(t *testing.T) {
	f := setupCredGuardServerIdleRegistry(t)
	require.NotNil(t, f.srv.opRegistry)
	id, err := f.srv.opRegistry.EnqueueOp(context.Background(), "dedup.series-normalize", dedup.SeriesNormalizeParams{})
	require.NoError(t, err)
	require.NotEmpty(t, id)
}

// The native kind takes its Start requirement from the definition's
// permissions, so the core task API's generic start (and its decide route,
// which asks Approve and otherwise Start) refuses a caller holding the edit
// scope alone and allows one who also holds the organize scope. It is not
// OwnerRouteOnly: an organizer may still start it there.
func TestSeriesNormalize_NativeKindStartNeedsOrganizeScope(t *testing.T) {
	defs := t7ServerDefs(t, t7TestDeps(t))
	c := tasks.CommonOf(t7ByKind(t, defs, t7KindFor(dedupSeriesNormalizeOpID)))

	editsOnly := grantedScopes{"books:edit": true, "books:view": true, "books:scan": true, "core:tasks.view": true}
	organizes := grantedScopes{"books:edit": true, "books:view": true, "books:scan": true, "core:tasks.view": true, "books:organize": true}

	assert.False(t, editsOnly.satisfies(c.Perms.Start), "a caller holding the edit scope alone must not start it")
	assert.True(t, organizes.satisfies(c.Perms.Start), "a caller who also holds the organize scope must")
	assert.Empty(t, c.Perms.OwnerRouteOnly, "an organizer starts it through the task API too")
}

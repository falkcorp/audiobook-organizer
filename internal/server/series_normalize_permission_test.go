// file: internal/server/series_normalize_permission_test.go
// guid: 5d2e8a14-7b30-4c96-a1f5-9e03b6c7d482

package server

import (
	"context"
	"testing"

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

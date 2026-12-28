// file: internal/server/purge_preview_cancel_test.go
// guid: b815dc28-323d-4d1c-9334-dc7047bce5da

package server

import (
	"github.com/falkcorp/mediacore/tasks"
	"net/http"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// libraryDeleteSession is exactPermGoneSession for library.delete that also
// returns the user's id (the actor a preview op is stored under).
func (f *credGuardFixture) libraryDeleteSession(t *testing.T, name string) (userID, token string) {
	t.Helper()
	role, err := f.store.CreateRole(&database.Role{
		ID: "synthetic-" + name, Name: "synthetic-" + name, Permissions: []string{auth.PermLibraryDelete},
	})
	require.NoError(t, err)
	u, err := f.store.CreateUser("synthetic-"+name, name+"@example.test", "bcrypt", "x", []string{role.ID}, "active")
	require.NoError(t, err)
	return u.ID, f.sessionFor(t, u.ID)
}

// N-3. DELETE /audiobooks/purge-soft-deleted/preview/:id takes library.delete
// alone; what it then agrees to cancel is TestCancelPurgePreviewOnCore's.
func TestCancelPurgePreviewRoute_TakesLibraryDelete(t *testing.T) {
	f := setupCredGuardServer(t)
	_, tok := f.libraryDeleteSession(t, "preview-owner")
	onlyOrganize := f.exactPermGoneSession(t, "preview-organize", auth.PermLibraryOrganize)
	f.srv.taskClient = func() tasks.Client { return &purgeRunsClient{} }
	const path = "/api/v1/audiobooks/purge-soft-deleted/preview/gone"

	w := f.do(t, onlyOrganize, http.MethodDelete, path, nil)
	assert.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	w = f.do(t, tok, http.MethodDelete, path, nil)
	assert.Equal(t, http.StatusNotFound, w.Code, "past the permission: %s", w.Body.String())
}

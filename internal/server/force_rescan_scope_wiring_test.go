// file: internal/server/force_rescan_scope_wiring_test.go
// version: 1.1.0
// guid: 4c1e7a93-5b20-4d68-8f3a-9e0d2b6c1f57
// last-edited: 2026-12-03

package server

import (
	"fmt"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// TestForceRescan_WiredToTheScansScope pins the wiring: the route reaches a
// handler that asks the server's real scan service whether a scan would walk
// the book's folder. A handler left without the check answers 500 for both
// books, and one that skips it flags both.
func TestForceRescan_WiredToTheScansScope(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	rootDir := config.Snapshot().RootDir
	require.NotEmpty(t, rootDir)
	store := database.GetGlobalStore()

	inLibrary, err := store.CreateBook(&database.Book{
		Title: "Batman Year One", Format: "m4b", FilePath: filepath.Join(rootDir, "Gotham", "year-one.m4b"),
	})
	require.NoError(t, err)
	inDownloads, err := store.CreateBook(&database.Book{
		Title: "Hush", Format: "m4b", FilePath: filepath.Join(t.TempDir(), "incomplete", "hush.m4b"),
	})
	require.NoError(t, err)

	// A moved book keeps a stale recorded path while its file row is in the
	// library: the scan lists the file row's folder, so the book is flagged.
	stale, err := store.CreateBook(&database.Book{
		Title: "Knightfall", Format: "m4b", FilePath: filepath.Join(t.TempDir(), "incomplete", "knightfall.m4b"),
	})
	require.NoError(t, err)
	require.NoError(t, store.CreateBookFile(&database.BookFile{
		BookID: stale.ID, FilePath: filepath.Join(rootDir, "Gotham", "knightfall.m4b"),
	}))

	post := func(id string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodPost, fmt.Sprintf("/api/v1/audiobooks/%s/force-rescan", id), nil)
		w := httptest.NewRecorder()
		server.router.ServeHTTP(w, req)
		return w
	}

	w := post(inLibrary.ID)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	got, err := store.GetBookByID(inLibrary.ID)
	require.NoError(t, err)
	require.NotNil(t, got.NeedsRescan)
	assert.True(t, *got.NeedsRescan, "a book under the library root is flagged")

	w = post(inDownloads.ID)
	require.Equal(t, http.StatusConflict, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "OUTSIDE_SCAN_SCOPE")
	got, err = store.GetBookByID(inDownloads.ID)
	require.NoError(t, err)
	assert.True(t, got.NeedsRescan == nil || !*got.NeedsRescan, "a book in a download folder is not flagged")

	w = post(stale.ID)
	require.Equal(t, http.StatusOK, w.Code, "a stale recorded path with a file row in the library is flagged: %s", w.Body.String())
	got, err = store.GetBookByID(stale.ID)
	require.NoError(t, err)
	require.NotNil(t, got.NeedsRescan)
	assert.True(t, *got.NeedsRescan)
}

// file: internal/server/server_import_paths_and_blocklist_test.go
// guid: 2f4a6b8c-0d1e-2f3a-4b5c-6d7e8f9a0b1c

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/gin-gonic/gin"

	"context"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbmocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

func TestListAuthorsAndSeries_ReturnsEmptyArrayWhenNil(t *testing.T) {
	store := dbmocks.NewMockStore(t)
	store.EXPECT().SetRootDir(mock.Anything).Return()
	// Authors endpoint: GetAllAuthors + GetAllAuthorBookCounts + GetAllAuthorAliases
	store.EXPECT().GetAllAuthors().Return(([]database.Author)(nil), nil).Maybe()
	store.EXPECT().GetAllAuthorBookCounts().Return(map[int]int{}, nil).Maybe()
	store.EXPECT().GetAllAuthorFileCounts().Return(map[int]int{}, nil).Maybe()
	store.EXPECT().GetAllAuthorAliases().Return([]database.AuthorAlias{}, nil).Maybe()
	// Series endpoint: GetAllSeries + GetAllSeriesBookCounts + GetAllSeriesFileCounts + GetAllAuthors (for author names)
	store.EXPECT().GetAllSeries().Return(([]database.Series)(nil), nil).Maybe()
	store.EXPECT().GetAllSeriesBookCounts().Return(map[int]int{}, nil).Maybe()
	store.EXPECT().GetAllSeriesFileCounts().Return(map[int]int{}, nil).Maybe()

	server, cleanup := setupTestServerWithStore(t, store)
	defer cleanup()

	// Authors
	req := httptest.NewRequest(http.MethodGet, "/api/v1/authors", nil)
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var authorsResp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &authorsResp))
	authorsResp = authorsResp["data"].(map[string]any)
	items, ok := authorsResp["items"].([]any)
	require.True(t, ok)
	assert.Len(t, items, 0)

	// Series
	req = httptest.NewRequest(http.MethodGet, "/api/v1/series", nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var seriesResp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &seriesResp))
	seriesResp = seriesResp["data"].(map[string]any)
	items, ok = seriesResp["items"].([]any)
	require.True(t, ok)
	assert.Len(t, items, 0)
}

func TestImportPaths_ListNilAndRemoveInvalidID(t *testing.T) {
	// Phase 2: filesystemH captures the store at wireHandlers time, so we must
	// inject the mock store before constructing the server via setupTestServerWithStore.
	mockStore := dbmocks.NewMockStore(t)
	mockStore.EXPECT().SetRootDir(mock.Anything).Return()
	roots.InstallForTest(t)
	// Suppress any store calls made during server construction / route registration.
	mockStore.EXPECT().GetDashboardStats().Return(nil, fmt.Errorf("no stats")).Maybe()
	mockStore.EXPECT().CountBooksByPathPrefix(mock.Anything).Return(0, nil).Maybe()

	server, cleanup := setupTestServerWithStore(t, mockStore)
	defer cleanup()

	// listImportPaths should return [] not null.
	req := httptest.NewRequest(http.MethodGet, "/api/v1/import-paths", nil)
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	var listResp struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &listResp))
	paths, ok := listResp.Data["import_paths"].([]any)
	require.True(t, ok)
	assert.Len(t, paths, 0)

	// removeImportPath invalid id
	req = httptest.NewRequest(http.MethodDelete, "/api/v1/import-paths/not-an-int", nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)
}

// TestAddImportPath_Returns201 verifies the happy-path through the real router:
// creating an import path returns 201 Created and hands back the id of the
// folder scan that was actually enqueued.
//
// Until 2026-08-22 this test made CreateOperation return an error so the handler
// short-circuited before enqueuing, which made it a 201-only smoke test that
// never reached the registry. AddImportPath no longer mints a v1 row at all, so
// the enqueue always runs and InsertOperationV2 is the write to intercept.
// Capturing the row here is what proves the def id and the id contract end to
// end; handlers.TestAddImportPath_* cover the same seam at unit grain.
func TestAddImportPath_Returns201(t *testing.T) {
	origCfg := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(origCfg) })
	config.SetForTest(func(c *config.Config) {
		c.AutoOrganize = false
		libroot.SetForTest(t, "")
	})

	importDir := t.TempDir()

	store := dbmocks.NewMockStore(t)
	store.EXPECT().SetRootDir(mock.Anything).Return()

	var enqueued database.OperationV2Row
	store.EXPECT().InsertOperationV2(mock.Anything).
		RunAndReturn(func(row database.OperationV2Row) error {
			enqueued = row
			return nil
		}).Once()

	server, cleanup := setupTestServerWithStore(t, store)
	defer cleanup()
	// The import path is books' import root (R19): the add writes
	// core.library.roots and the root's rootscan row, not the store.
	tr := asRootsAdmin(t, server)

	body := bytes.NewBufferString(`{"path":"` + importDir + `","name":"Test Import"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/import-paths", body)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)

	require.Equal(t, http.StatusCreated, w.Code)
	require.Equal(t, "library.folder-auto-scan", enqueued.DefID)

	// The id in the body must be the one the registry keyed the row under. The
	// client polls it via /operations/v2, so a different id can never resolve.
	// httputil.RespondWithCreated wraps the payload in a {"data": …} envelope.
	var resp struct {
		Data struct {
			ScanOperationID string `json:"scan_operation_id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	require.Equal(t, enqueued.ID, resp.Data.ScanOperationID,
		"scan_operation_id must be the enqueued op id, not a separately minted one")

	added, err := tr.ByPath(context.Background(), importDir)
	require.NoError(t, err, "the import path is registered as books' import root")
	require.Equal(t, "Test Import", added.Name)
}

// TestAddImportPath_RejectsTraversal verifies that a request path containing
// traversal sequences is rejected with 400 before any store write or directory
// scan. Guards against go/path-injection at the AddImportPath entry point: the
// test fails if the unvalidated path reaches books' roots or the registry.
func TestAddImportPath_RejectsTraversal(t *testing.T) {
	origCfg := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(origCfg) })
	config.SetForTest(func(c *config.Config) {
		c.AutoOrganize = false
		libroot.SetForTest(t, "")
	})

	store := dbmocks.NewMockStore(t)
	store.EXPECT().SetRootDir(mock.Anything).Return()
	tr := roots.InstallForTest(t)
	// No InsertOperationV2 expectation: mockery fails the test if the handler
	// reaches the registry despite the traversal path.

	server, cleanup := setupTestServerWithStore(t, store)
	defer cleanup()

	body := bytes.NewBufferString(`{"path":"/mnt/books/../../etc","name":"Evil"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/import-paths", body)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)

	require.Equal(t, http.StatusBadRequest, w.Code)
	listed, err := tr.List(context.Background())
	require.NoError(t, err)
	require.Empty(t, listed, "no import root was registered")
}

func TestBlockedHashes_CRUD(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()

	store := dbmocks.NewMockStore(t)
	origStore := server.store
	server.store = store
	t.Cleanup(func() { server.store = origStore })

	// addBlockedHash invalid hash length
	bad := bytes.NewBufferString(`{"hash":"abc","reason":"nope"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/blocked-hashes", bad)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusBadRequest, w.Code)

	// listBlockedHashes and removeBlockedHash
	hashes := []database.DoNotImport{{Hash: "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef", Reason: "test"}}
	store.EXPECT().GetAllBlockedHashes().Return(hashes, nil)
	store.EXPECT().RemoveBlockedHash(hashes[0].Hash).Return(nil)

	req = httptest.NewRequest(http.MethodGet, "/api/v1/blocked-hashes", nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)

	req = httptest.NewRequest(http.MethodDelete, "/api/v1/blocked-hashes/"+hashes[0].Hash, nil)
	w = httptest.NewRecorder()
	server.router.ServeHTTP(w, req)
	require.Equal(t, http.StatusOK, w.Code)
}

// asRootsAdmin installs a test import-root service and makes server's
// import-path routes write core.library.roots as an interactive admin. These
// tests run with auth off, where no request is an admin and config refuses
// the admin-protected key (05-config 1.3.7; TestAddImportPath_AuthOffIsRefused).
func asRootsAdmin(t *testing.T, s *Server) *roots.TestRoots {
	t.Helper()
	tr := roots.InstallForTest(t)
	prev := s.configActor
	s.configActor = func(*gin.Context) config.Actor { return roots.TestActor }
	t.Cleanup(func() { s.configActor = prev })
	return tr
}

// TestAddImportPath_AuthOffIsRefused: core.library.roots is protect admin,
// and with auth off no request is an interactive admin (HEAD's auth-off
// exemption ended at F3), so adding an import path is refused 403 and nothing
// is registered.
func TestAddImportPath_AuthOffIsRefused(t *testing.T) {
	server, cleanup := setupTestServer(t)
	defer cleanup()
	tr := roots.InstallForTest(t)

	body := bytes.NewBufferString(`{"path":"` + t.TempDir() + `","name":"Batcave"}`)
	req := httptest.NewRequest(http.MethodPost, "/api/v1/import-paths", body)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	server.router.ServeHTTP(w, req)

	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
	listed, err := tr.List(context.Background())
	require.NoError(t, err)
	require.Empty(t, listed)
}

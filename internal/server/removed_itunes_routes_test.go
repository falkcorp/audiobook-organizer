// file: internal/server/removed_itunes_routes_test.go
// guid: 3f8c2a6e-91d4-4b57-a0e3-7c5d1b9f4e28

package server

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
)

// Include previously removed routes as well as the last import and reporting endpoints.
var removedITunesRoutes = []struct{ method, path string }{
	{http.MethodGet, "/api/v1/itunes/books"},
	{http.MethodPost, "/api/v1/itunes/import"},
	{http.MethodGet, "/api/v1/itunes/import-status/:id"},
	{http.MethodPost, "/api/v1/itunes/import-status/bulk"},
	{http.MethodGet, "/api/v1/itunes/library-stats"},
	{http.MethodGet, "/api/v1/itunes/library-status"},
	{http.MethodGet, "/api/v1/itunes/library/download"},
	{http.MethodGet, "/api/v1/itunes/pid-integrity"},
	{http.MethodPost, "/api/v1/itunes/pid-repair"},
	{http.MethodPost, "/api/v1/itunes/test-mapping"},
	{http.MethodPost, "/api/v1/itunes/validate"},
	{http.MethodPost, "/api/v1/itunes/rebuild"},
	{http.MethodPost, "/api/v1/itunes/rebuild-full"},
	{http.MethodPost, "/api/v1/itunes/export-partial"},
	{http.MethodPost, "/api/v1/itunes/relocate"},
	{http.MethodPost, "/api/v1/itunes/adopt-base"},
	{http.MethodPost, "/api/v1/itunes/cleanup-merged"},
	{http.MethodPost, "/api/v1/itunes/write-back"},
	{http.MethodPost, "/api/v1/itunes/write-back-all"},
	{http.MethodPost, "/api/v1/itunes/write-back/preview"},
	{http.MethodGet, "/api/v1/itunes/writeback/status"},
	{http.MethodPost, "/api/v1/itunes/writeback/held/release"},
	{http.MethodPost, "/api/v1/itunes/writeback/requeue"},
	{http.MethodPost, "/api/v1/itunes/writeback/requeue-remove"},
	{http.MethodPost, "/api/v1/itunes/library/upload"},
	{http.MethodPost, "/api/v1/itunes/library/restore"},
	{http.MethodGet, "/api/v1/itunes/library/backups"},
	{http.MethodPost, "/api/v1/operations/itunes-path-reconcile"},
	{http.MethodPost, "/api/v1/operations/itunes-path-repair"},
	{http.MethodPost, "/api/v1/itunes/sync"},
}

// TestRemovedITunesRoutes_Are404 asserts each removed route is gone from
// the router: no registered route matches it (so no handler, guard or SPA
// page can answer), and a request gets a 404.
func TestRemovedITunesRoutes_Are404(t *testing.T) {
	srv, cleanup := setupTestServer(t)
	defer cleanup()

	registered := map[string]bool{}
	for _, r := range srv.router.Routes() {
		assert.False(t, strings.HasPrefix(r.Path, "/api/v1/itunes/") || strings.HasPrefix(r.Path, "/api/v1/operations/itunes-path-"), r.Path)
		registered[r.Method+" "+r.Path] = true
	}

	for _, rt := range removedITunesRoutes {
		t.Run(rt.method+" "+rt.path, func(t *testing.T) {
			assert.False(t, registered[rt.method+" "+rt.path], "route is still registered")

			w := httptest.NewRecorder()
			req := httptest.NewRequest(rt.method, rt.path, strings.NewReader(`{}`))
			req.Header.Set("Content-Type", "application/json")
			srv.router.ServeHTTP(w, req)
			assert.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
		})
	}
}

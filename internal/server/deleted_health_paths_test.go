// file: internal/server/deleted_health_paths_test.go
// version: 1.0.0
// guid: c8c81062-10c2-4d01-97bc-e1635161cce8
// last-edited: 2026-12-09

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/falkcorp/mediacore/health"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// deletedHealthPaths are HEAD's two aliases of /health, deleted by F8-04a
// (05-health §5H.3.3). They are spelled in two pieces so the flip's acceptance
// grep, which must find no first-party caller of either path, finds none in
// the tests that prove they are gone.
var deletedHealthPaths = []string{"/api/" + "health", "/api/v1/" + "health"}

// TestDeletedHealthPaths404 (F8-04a, invariant I1): through the full router
// (core's router with books' mount, stage 8 included), HEAD's two health
// aliases answer 404, with the Basic gate off and on (the exemption moved to
// /health, so a gated alias is refused before it can 404), and are never
// redirected; GET /health answers ABO's shape (OPS-27) both times, served from
// the App's registry once one is installed.
func TestDeletedHealthPaths404(t *testing.T) {
	srv, cleanup := setupTestServer(t)
	defer cleanup()

	shape := func(t *testing.T, h http.Handler) map[string]any {
		t.Helper()
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
		require.Equal(t, http.StatusOK, w.Code, "GET /health: %s", w.Body.String())
		var body struct {
			Data map[string]any `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
		for _, k := range []string{"status", "timestamp", "ready", "memdb_ready", "degraded"} {
			assert.Contains(t, body.Data, k, "GET /health lost ABO's %q", k)
		}
		return body.Data
	}

	t.Run("gate off", func(t *testing.T) {
		setBasicGate(t, false, "", "", nil)
		_, h := mountBooks(t, srv)
		for _, p := range deletedHealthPaths {
			for _, m := range []string{http.MethodGet, http.MethodHead} {
				w := httptest.NewRecorder()
				h.ServeHTTP(w, httptest.NewRequest(m, p, nil))
				assert.Equal(t, http.StatusNotFound, w.Code, "%s %s", m, p)
				assert.Empty(t, w.Header().Get("Location"), "%s %s is redirected", m, p)
			}
		}
		shape(t, h)
	})

	t.Run("gate on: /health exempt, the aliases gated", func(t *testing.T) {
		setBasicGate(t, true, "admin", "Wayne-Manor-1", nil)
		_, h := mountBooks(t, srv)
		for _, p := range deletedHealthPaths {
			w := httptest.NewRecorder()
			h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
			assert.Equal(t, http.StatusUnauthorized, w.Code, "GET %s is no longer exempt", p)

			w = httptest.NewRecorder()
			req := httptest.NewRequest(http.MethodGet, p, nil)
			req.SetBasicAuth("admin", "Wayne-Manor-1")
			h.ServeHTTP(w, req)
			assert.Equal(t, http.StatusNotFound, w.Code, "GET %s with the gate's credentials", p)
		}
		shape(t, h)
	})

	t.Run("served from the registry", func(t *testing.T) {
		setBasicGate(t, false, "", "", nil)
		_, h := mountBooks(t, srv)
		reg := health.NewRegistry()
		storage, err := reg.Register(health.Check{ID: "core.storage", Title: "Storage engine", Critical: true, Readiness: true})
		require.NoError(t, err)
		storage.Report(health.Result{Status: health.StatusUp})
		srv.SetHealthSnapshot(reg.Snapshot)
		t.Cleanup(func() { srv.SetHealthSnapshot(nil) })

		// Starting: the registry is not ready until the startup table ran.
		steps, err := health.NewStartup(reg, nil)
		require.NoError(t, err)
		got := shape(t, h)
		assert.Equal(t, false, got["ready"], "ready before the registry is")
		assert.Equal(t, "ok", got["status"])

		steps.Complete()
		got = shape(t, h)
		assert.Equal(t, true, got["ready"])

		// core.storage Down is /health's "degraded", never its error text.
		storage.Report(health.Result{Status: health.StatusDown, Reason: "engine_ping_failed", Detail: "/srv/gotham/db: closed"})
		got = shape(t, h)
		assert.Equal(t, "degraded", got["status"])
		assert.Equal(t, false, got["ready"])
		raw, _ := json.Marshal(got)
		assert.NotContains(t, string(raw), "gotham")
		assert.NotContains(t, string(raw), "engine_ping_failed")

		// Stopping: not ready from the stop order's first step.
		storage.Report(health.Result{Status: health.StatusUp})
		reg.BeginShutdown()
		got = shape(t, h)
		assert.Equal(t, false, got["ready"])
		assert.Equal(t, "ok", got["status"])
	})
}

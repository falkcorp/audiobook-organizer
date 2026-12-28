// file: internal/server/maintenance_window_handlers_test.go
// guid: d5e6f7a8-b9c0-1234-efab-456789012345

package server

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/scheduler"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// setupMaintenanceTestServer creates a minimal Server with a real PebbleStore
// and a wired TaskScheduler, then returns it ready for HTTP testing.
func setupMaintenanceTestServer(t *testing.T) *Server {
	t.Helper()
	gin.SetMode(gin.TestMode)

	pebblePath := filepath.Join(t.TempDir(), "pebble")
	store, err := database.NewPebbleStoreInMemory(pebblePath)
	require.NoError(t, err, "open pebble store")

	origStore := database.GetGlobalStore()
	database.SetGlobalStore(store)
	t.Cleanup(func() {
		database.SetGlobalStore(origStore)
		store.Close()
	})

	srv := newTestServer(t, store)
	srv.scheduler.Store(scheduler.NewTaskScheduler(scheduler.SchedulerDeps{
		Store:               func() scheduler.SchedulerStore { return srv.storeForWiring() },
		OpRegistry:          srv.opRegistry,
		HasMetadataFetchSvc: func() bool { return false },
		HasActivitySvc:      func() bool { return false },
	}))
	return srv
}

func TestUpdateMaintenanceWindowConfig_Valid(t *testing.T) {
	orig := config.Snapshot()
	defer func() { config.ReplaceForTest(orig) }()

	srv := setupMaintenanceTestServer(t)

	body, err := json.Marshal(map[string]any{
		"enabled":      true,
		"window_start": 3,
		"window_end":   5,
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/maintenance-window/config", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusOK, w.Code, "expected 200 OK: %s", w.Body.String())

	// Verify config was updated.
	assert.True(t, config.Get().Maintenance.Enabled)
	assert.Equal(t, 3, config.Get().Maintenance.WindowStart)
	assert.Equal(t, 5, config.Get().Maintenance.WindowEnd)
}

func TestUpdateMaintenanceWindowConfig_InvalidHour(t *testing.T) {
	srv := setupMaintenanceTestServer(t)

	body, err := json.Marshal(map[string]any{
		"enabled":      true,
		"window_start": 24,
		"window_end":   5,
	})
	require.NoError(t, err)

	req := httptest.NewRequest(http.MethodPut, "/api/v1/maintenance-window/config", bytes.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	srv.router.ServeHTTP(w, req)

	assert.Equal(t, http.StatusBadRequest, w.Code, "hour 24 should return 400")
}

// file: internal/server/handlers/maintenance_window_test.go
// guid: 5b86925c-8469-4216-83f5-c7733c9ff488

package handlers_test

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// putMaintenanceWindow sends one PUT /maintenance-window/config.
func putMaintenanceWindow(t *testing.T, start, end int) *httptest.ResponseRecorder {
	t.Helper()
	gin.SetMode(gin.TestMode)
	r := gin.New()
	r.PUT("/maintenance-window/config", handlers.UpdateMaintenanceWindowConfig)
	body, err := json.Marshal(map[string]any{"enabled": true, "window_start": start, "window_end": end})
	require.NoError(t, err)
	req := httptest.NewRequest(http.MethodPut, "/maintenance-window/config", strings.NewReader(string(body)))
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

func TestUpdateMaintenanceWindowConfig_Valid(t *testing.T) {
	assert.Equal(t, http.StatusOK, putMaintenanceWindow(t, 3, 5).Code)
}

func TestUpdateMaintenanceWindowConfig_InvalidHour(t *testing.T) {
	assert.Equal(t, http.StatusBadRequest, putMaintenanceWindow(t, 24, 5).Code)
}

// refusingFacade is a config.Facade whose Mutate is answered as the Engine does for
// a change it will not store.
type refusingFacade struct {
	err     error
	mutated int
}

func (f *refusingFacade) Snapshot() config.Config { return config.Config{} }
func (f *refusingFacade) Generation() uint64      { return 0 }
func (f *refusingFacade) Mutate(fn func(*config.Config)) error {
	f.mutated++
	var c config.Config
	fn(&c)
	return f.err
}
func (f *refusingFacade) Locks() map[string]string { return nil }
func (f *refusingFacade) View() config.View        { return config.View{Keys: []config.KeyView{}} }
func (f *refusingFacade) Update(context.Context, config.Actor, config.Update) (config.UpdateResult, error) {
	return config.UpdateResult{}, nil
}

// TestUpdateMaintenanceWindowConfig_FacadeRefusalIsNot200: a change the
// installed Facade refuses answers 500, not a 200 for a write that never landed.
func TestUpdateMaintenanceWindowConfig_FacadeRefusalIsNot200(t *testing.T) {
	prev := config.Install(&refusingFacade{err: errors.New("config: alfred refuses")})
	t.Cleanup(func() { config.Install(prev) })
	w := putMaintenanceWindow(t, 3, 5)
	assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
	assert.Contains(t, w.Body.String(), "failed to save maintenance window config")
}

// TestUpdateMaintenanceWindowConfig_FacadeAccepts: an accepted change is one
// Mutate and a 200.
func TestUpdateMaintenanceWindowConfig_FacadeAccepts(t *testing.T) {
	f := &refusingFacade{}
	prev := config.Install(f)
	t.Cleanup(func() { config.Install(prev) })
	w := putMaintenanceWindow(t, 3, 5)
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 1, f.mutated)
}

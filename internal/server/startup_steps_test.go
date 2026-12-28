// file: internal/server/startup_steps_test.go
// guid: 48ec603b-5b58-4cd0-855f-c07bd0cf0b6e

package server

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// A fatal server step (services.Start) still aborts Start, runs through
// the table books supplied, and records no /health token.
func TestStart_FatalStepUsesSuppliedRunnerAndRecordsNoToken(t *testing.T) {
	steps, err := standaloneStartup()
	require.NoError(t, err)
	s := serverWhoseServicesFail()

	err = s.Start(ServerConfig{StartupSteps: steps})
	require.Error(t, err, "a fatal step must stop Start")
	assert.Same(t, steps, s.startupSteps.Load(), "Start must use the App's table, not a private one")
	assert.Empty(t, steps.Degraded())
}

// Start without a table (tests) gets a standalone one.
func TestStartupStepsFor_DefaultsWhenNil(t *testing.T) {
	s := &Server{}
	got, err := s.startupStepsFor(ServerConfig{})
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Same(t, got, s.startupSteps.Load())
}

// A server handed no book index; the searchindex step turns that
// into the search_index token instead of a silent search-less server, and
// does not start the indexing goroutines.
func TestAdoptSearchIndex_MissingIndexIsDegraded(t *testing.T) {
	steps, err := standaloneStartup()
	require.NoError(t, err)
	s := &Server{}
	s.adoptSearchIndex(t.Context(), steps)

	assert.Equal(t, []string{TokenSearchIndex}, steps.Degraded())
	assert.Empty(t, s.bgWG.Running(), "no index: search must not be switched live (no merge-state repair loop)")
}

// The degraded set reaches /health through the real route wiring
// (wire_handlers -> system.New -> startupDegradedSource), merged with what
// the handler computes itself.
func TestHealth_ReportsDegradedStartupStepsThroughWiring(t *testing.T) {
	srv, cleanup := setupTestServer(t)
	defer cleanup()

	get := func() []string {
		t.Helper()
		w := httptest.NewRecorder()
		srv.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/health", nil))
		require.Equal(t, http.StatusOK, w.Code, "a degraded step must leave /health serving 200")
		var resp struct {
			Data struct {
				Degraded []string `json:"degraded"`
			} `json:"data"`
		}
		require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
		return resp.Data.Degraded
	}

	// Before Start stores a runner: no startup tokens.
	assert.NotContains(t, get(), TokenSearchIndex)

	// What cmd does when the search index fails to start, then hands the runner to Start.
	steps, err := standaloneStartup()
	require.NoError(t, err)
	require.NoError(t, steps.Run(t.Context(), "searchindex", func(context.Context) error { return errors.New("index missing") }))
	_, err = srv.startupStepsFor(ServerConfig{StartupSteps: steps})
	require.NoError(t, err)

	assert.Contains(t, get(), TokenSearchIndex)
}

// serverWhoseServicesFail is a server whose first fatal start step fails.
func serverWhoseServicesFail() *Server {
	return &Server{services: &serviceLifecycle{steps: []serviceStep{{
		name: "arkham", start: func(context.Context) error { return errors.New("boom") },
	}}}}
}

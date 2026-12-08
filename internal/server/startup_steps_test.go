// file: internal/server/startup_steps_test.go
// version: 1.0.1
// guid: 48ec603b-5b58-4cd0-855f-c07bd0cf0b6e
// last-edited: 2026-11-08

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

// A fatal server step (opRegistrationGate) still aborts Start, runs through
// the table books supplied, and records no /health token.
func TestStart_FatalStepUsesSuppliedRunnerAndRecordsNoToken(t *testing.T) {
	steps, err := standaloneStartup()
	require.NoError(t, err)
	s := &Server{opRegistrationErrs: []error{errors.New("registry: RegisterOp(x): boom")}}

	err = s.Start(ServerConfig{StartupSteps: steps})
	require.Error(t, err, "a fatal step must stop Start")
	assert.Same(t, steps, s.startupSteps.Load(), "Start must use the App's table, not a private one")
	assert.Empty(t, steps.Degraded())
}

// Start without a table (tests, child mode) gets a standalone one.
func TestStartupStepsFor_DefaultsWhenNil(t *testing.T) {
	s := &Server{}
	got, err := s.startupStepsFor(ServerConfig{})
	require.NoError(t, err)
	require.NotNil(t, got)
	assert.Same(t, got, s.startupSteps.Load())
}

// Bleve failing to open leaves Index() nil; the searchindex step turns that
// into the search_index token instead of a silent search-less server, and
// does not start the indexing goroutines.
func TestAdoptSearchIndex_MissingIndexIsDegraded(t *testing.T) {
	steps, err := standaloneStartup()
	require.NoError(t, err)
	s := &Server{}
	s.adoptSearchIndex(t.Context(), steps)

	assert.Equal(t, []string{TokenSearchIndex}, steps.Degraded())
	s.indexQueueMu.RLock()
	defer s.indexQueueMu.RUnlock()
	assert.Nil(t, s.indexQueue, "no index: search indexing must not be switched live")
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
		srv.router.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/api/v1/health", nil))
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

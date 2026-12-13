// file: internal/server/config_reads_test.go
// guid: 3c8f1a52-7d46-4b9e-a0e3-5f2d6b91c7a4

package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// failingDiagnosticsAIStore fails the test if the core reads books: a refused
// run must stop before it collects anything.
type failingDiagnosticsAIStore struct{ t *testing.T }

func (f failingDiagnosticsAIStore) CollectDiagnosticsBooks() ([]database.BookCore, error) {
	f.t.Fatal("diagnostics.ai-analyze collected books with batch submission off")
	return nil, nil
}

// Without books' AI layer (or with enable_ai_parsing off) the run refuses
// before it collects a book: HEAD's nil-parser branch reported success having
// submitted nothing.
func TestDiagnosticsAICore_RefusesWhenBatchSubmissionIsOff(t *testing.T) {
	_, err := diagnosticsAICore(context.Background(), handlers.DiagnosticsAIOpParams{},
		diagnosticsAIEnv{Store: failingDiagnosticsAIStore{t: t},
			Batch: func() (diagnosticsAIBatchAPI, error) { return diagnosticsAIBatchFor(&Server{}) }})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "AI batch submission is not enabled")
}

// The wired diagnostics service is used when there is one; a new one over the
// server's store is built only when there is not.
func TestDiagnosticsServiceOrNew_PrefersTheWiredService(t *testing.T) {
	srv, _, _ := repairsPermServer(t, false, false)

	srv.diagnosticsService = nil
	built := srv.diagnosticsServiceOrNew()
	require.NotNil(t, built)

	wired := diagnostics.NewService(srv.storeForWiring(), nil, "")
	srv.diagnosticsService = wired
	assert.Same(t, wired, srv.diagnosticsServiceOrNew())
	assert.NotSame(t, built, srv.diagnosticsServiceOrNew())
}

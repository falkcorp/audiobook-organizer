// file: internal/server/config_reads_test.go
// version: 1.0.0
// guid: 3c8f1a52-7d46-4b9e-a0e3-5f2d6b91c7a4
// last-edited: 2026-11-28

package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// withAIConfig publishes a config with the given key and switch for the test
// and puts the old one back after it.
func withAIConfig(t *testing.T, key string, on bool) {
	t.Helper()
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	cfg := config.Snapshot()
	cfg.OpenAIAPIKey, cfg.EnableAIParsing = key, on
	config.ReplaceForTest(cfg)
}

// The batch parser is on only when the switch is on AND a key is set: the same
// rule diagnostics.ai-analyze tested by hand before it read the config through
// batchSubmitParser.
func TestBatchSubmitParser_OnOnlyWithKeyAndSwitch(t *testing.T) {
	cases := []struct {
		name string
		key  string
		on   bool
		want bool
	}{
		{"switch off, no key", "", false, false},
		{"switch on, no key", "", true, false},
		{"switch off, key set", "sk-test-alfred", false, false},
		{"switch on, key set", "sk-test-alfred", true, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			withAIConfig(t, tc.key, tc.on)
			parser, enabled := batchSubmitParser()
			require.NotNil(t, parser)
			assert.Equal(t, tc.want, enabled)
			assert.Equal(t, tc.want, parser.IsEnabled(), "the flag and the parser must agree")
		})
	}
}

// failingDiagnosticsAIStore fails the test if the core reads books: a refused
// run must stop before it collects anything.
type failingDiagnosticsAIStore struct{ t *testing.T }

func (f failingDiagnosticsAIStore) CollectDiagnosticsBooks() ([]database.BookCore, error) {
	f.t.Fatal("diagnostics.ai-analyze collected books with batch submission off")
	return nil, nil
}

func TestDiagnosticsAICore_RefusesWhenBatchSubmissionIsOff(t *testing.T) {
	withAIConfig(t, "sk-test-alfred", false)
	_, err := diagnosticsAICore(context.Background(), handlers.DiagnosticsAIOpParams{},
		diagnosticsAIEnv{Store: failingDiagnosticsAIStore{t: t}})
	require.Error(t, err)
	assert.Contains(t, err.Error(), "OpenAI batch submission is not enabled")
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

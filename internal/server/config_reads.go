// file: internal/server/config_reads.go
// version: 1.1.0
// guid: 6e2b9d47-1a83-4c5f-9e07-b3d8a4c61f29
// last-edited: 2026-12-06

package server

import (
	"github.com/falkcorp/audiobook-organizer/internal/ai"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
)

// The reads below are shared by HEAD's operation bodies and the native task
// kinds that run the same work, so each setting is read through the config
// façade in one place (internal/arch TestAppConfigRatchet counts every use).

// diagnosticsServiceOrNew is the server's diagnostics service, or one built over
// the store when the server has none, as HEAD's bodies built it.
func (s *Server) diagnosticsServiceOrNew() *diagnostics.Service {
	if s.diagnosticsService != nil {
		return s.diagnosticsService
	}
	return diagnostics.NewService(s.storeForWiring(), nil, libraryReadPath())
}

// libraryReadPath is the configured iTunes library read path: the diagnostics
// service's and group 5's (g5Host.LibraryReadPath) one read of it.
func libraryReadPath() string { return config.AppConfig.ITunes.LibraryReadPath }

// g5Host is the server as maintenance group 5's host: the server's methods
// plus the library read path, which the server serves nowhere else.
type g5Host struct{ *Server }

// LibraryReadPath is the configured iTunes library read path.
func (g5Host) LibraryReadPath() string { return libraryReadPath() }

// batchSubmitParser is the OpenAI parser a batch submission uses, built from one
// snapshot of the live configuration, and whether submission is enabled: a key
// is set and AI parsing is on (the parser is enabled exactly then).
func batchSubmitParser() (*ai.OpenAIParser, bool) {
	cfg := config.Snapshot()
	parser := ai.NewOpenAIParser(&cfg, cfg.OpenAIAPIKey, cfg.EnableAIParsing)
	return parser, parser.IsEnabled()
}

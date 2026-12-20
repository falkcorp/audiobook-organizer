// file: internal/server/config_reads.go
// guid: 6e2b9d47-1a83-4c5f-9e07-b3d8a4c61f29

package server

import (
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
)

// diagnosticsServiceOrNew is the server's diagnostics service, or one built over
// the store when the server has none, as HEAD's bodies built it.
func (s *Server) diagnosticsServiceOrNew() *diagnostics.Service {
	if s.diagnosticsService != nil {
		return s.diagnosticsService
	}
	return diagnostics.NewService(s.storeForWiring(), nil)
}

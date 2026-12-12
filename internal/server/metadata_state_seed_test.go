// file: internal/server/metadata_state_seed_test.go
// guid: 36b14a56-0231-47fa-8b33-ff883f53c7fb

package server

import (
	"maps"

	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// saveMetadataState replaces a book's whole field state, for seeding tests.
// Production code changes state through metafetch.WithStateSnapshot.
func (s *Server) saveMetadataState(bookID string, state map[string]metafetch.MetadataFieldState) error {
	return metafetch.WithStateSnapshot(s.Ops(), bookID, func(cur map[string]metafetch.MetadataFieldState) error {
		for k := range cur {
			delete(cur, k)
		}
		maps.Copy(cur, state)
		return nil
	})
}

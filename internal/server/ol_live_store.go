// file: internal/server/ol_live_store.go
// guid: be6c118b-693a-48a1-b9e3-8983612e6016

package server

import "github.com/falkcorp/audiobook-organizer/internal/openlibrary"

// LiveOLStore is the Open Library dump store a metadata lookup should use now,
// nil when there is none or the server has no Open Library service. Books'
// books.openlibrary adapter reads it on every lookup (adapters/metadata
// Options.OLStore), as HEAD's client did.
func (s *Server) LiveOLStore() *openlibrary.OLStore {
	if s == nil || s.olService == nil {
		return nil
	}
	return s.olService.LiveStore()
}

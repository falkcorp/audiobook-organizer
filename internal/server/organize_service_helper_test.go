// file: internal/server/organize_service_helper_test.go
// guid: 3e7b1c52-6a0d-4f94-8b2e-c5d1a9f40e68

package server

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
)

// organizeTestStore is the store a test hands to newOrganizeServiceForTest: a
// database.Store that also has organizer.RelocatingCopyCreator, which is on the
// production *database.PebbleStore and not on database.Store (it may not grow:
// TestStoreFlattenedWidth). Requiring it in the signature makes the compiler
// refuse a store that would leave the single-book organize copy unwired.
type organizeTestStore interface {
	database.Store
	organizer.RelocatingCopyCreator
}

// newOrganizeServiceForTest builds the organize service the way production
// does: through audiobooks.NewOrganizeService, over the given store.
func newOrganizeServiceForTest(t testing.TB, store organizeTestStore) *OrganizeService {
	t.Helper()
	return audiobooks.NewOrganizeService(store)
}

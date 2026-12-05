// file: internal/server/auto_filled_status_consumers_test.go
// version: 1.0.0
// guid: 5d2a9c47-8e13-4b60-a7f2-1c4e6b0d9a38
// last-edited: 2026-11-29

package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A book a plain fetch filled (review status auto_filled) has not had its
// identity verified, so it must NOT make the claim an applied book makes on its
// ASIN (ownedASINClaim keeps the strict database.MetadataApplied): an ungated
// fill cannot hold an ASIN against another book in a bulk apply.
func TestOwnedASINClaim_AutoFilledBookClaimsNothing(t *testing.T) {
	asin := "B000BATMAN1"
	for status, wantClaim := range map[string]bool{"matched": true, "audio_confirmed": true, database.MetadataReviewAutoFilled: false} {
		st := status
		c := ownedASINClaim(&database.Book{ID: "b", Title: "Batman: Year One", ASIN: &asin, MetadataReviewStatus: &st})
		require.Equal(t, wantClaim, c != nil, status)
	}
}

// The fetch-side fallback providers are not asked for a book a fetch already
// filled: auto_filled is "already done" there (database.MetadataAppliedOrFilled).
func TestFallbackGates_AutoFilledBookIsAlreadyApplied(t *testing.T) {
	for _, status := range []string{"matched", "audio_confirmed", database.MetadataReviewAutoFilled} {
		st := status
		g := fallbackGates(nil, &database.Book{ID: "b", Title: "Batman: Year One", MetadataReviewStatus: &st}, "Batman: Year One")
		require.True(t, g.Applied, status)
	}
}

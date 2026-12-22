// file: internal/server/audience_review_test.go
// guid: b2fb3eae-5b37-46d9-88b9-be1e8af56fb6

package server

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// TestReviewSurfaces_StoresSayWhatIsHidden: the stores the review, duplicate and
// repair handlers are wired with can answer audiobooks.HiddenFrom. One that
// could not would turn those lists into errors for everyone but the owner.
func TestReviewSurfaces_StoresSayWhatIsHidden(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	_, err := s.storeForWiring().CreateBook(&database.Book{ID: "hidden", Title: "h", FilePath: "/lib/h", HiddenFromOthers: true})
	require.NoError(t, err)
	for name, store := range map[string]any{"storeForWiring": s.storeForWiring(), "Ops": s.Ops()} {
		got, err := audiobooks.HiddenFrom(context.Background(), store)
		require.NoError(t, err, name)
		require.True(t, got.Has("hidden"), name)
	}
}

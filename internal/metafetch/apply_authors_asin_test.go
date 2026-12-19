// file: internal/metafetch/apply_authors_asin_test.go
// guid: 408ff666-46b2-44f2-bc85-91dc436c3a74

package metafetch

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// A credit with an Audible author ASIN credits the author holding that ASIN,
// whatever name it is stored under, and before the name is looked at: the
// provider's spelling would otherwise mint a second row or link a namesake.
func TestApplyMetadataToBook_AuthorASINMatchesBeforeTheName(t *testing.T) {
	st, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	svc := NewService(st)
	stored, err := st.CreateAuthor("Adrian Tchaikovsky (Author)")
	require.NoError(t, err)
	_, err = st.AddAuthorASIN(stored.ID, "B002XLHS8Q")
	require.NoError(t, err)
	namesake, err := st.CreateAuthor("Adrian Tchaikovsky")
	require.NoError(t, err)

	// One listed author with an ASIN takes the ASIN path too.
	b, err := st.CreateBook(&database.Book{Title: "Children of Time", FilePath: "/l/ct.m4b", Format: "m4b"})
	require.NoError(t, err)
	_, err = svc.ApplyMetadataToBook(b, metadata.BookMetadata{
		Author:      "Adrian Tchaikovsky",
		Authors:     []string{"Adrian Tchaikovsky"},
		AuthorASINs: map[string]string{"Adrian Tchaikovsky": "B002XLHS8Q"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{stored.Name}, combinedCredits(t, st, b.ID))
	require.NotEqual(t, namesake.ID, *b.AuthorID)

	// An ASIN no author holds falls back to the name, and is not attached to
	// the author the name found.
	c, err := st.CreateBook(&database.Book{Title: "Shards", FilePath: "/l/sh.m4b", Format: "m4b"})
	require.NoError(t, err)
	_, err = svc.ApplyMetadataToBook(c, metadata.BookMetadata{
		Author:      "Adrian Tchaikovsky, Terry Maggert",
		Authors:     []string{"Adrian Tchaikovsky", "Terry Maggert"},
		AuthorASINs: map[string]string{"Terry Maggert": "B0000ZZZZZ"},
	})
	require.NoError(t, err)
	require.Equal(t, []string{"Adrian Tchaikovsky", "Terry Maggert"}, combinedCredits(t, st, c.ID))
	tm, err := st.GetAuthorByName("Terry Maggert")
	require.NoError(t, err)
	require.Empty(t, tm.ASINs)
}

// The ASIN map reaches the apply from a candidate, and a locked author field
// drops it with the names.
func TestCandidateMetadata_CarriesAuthorASINs(t *testing.T) {
	m := CandidateMetadata(MetadataCandidate{
		Author: "A B", Authors: []string{"A B"}, AuthorASINs: map[string]string{"A B": "B0000AAAAA"},
	})
	require.Equal(t, map[string]string{"A B": "B0000AAAAA"}, m.AuthorASINs)
}

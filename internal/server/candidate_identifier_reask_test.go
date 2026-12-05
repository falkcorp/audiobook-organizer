// file: internal/server/candidate_identifier_reask_test.go
// version: 1.0.0
// guid: 1c7e3a95-8d2b-4f60-b4a1-5e9f2c8d6a37
// last-edited: 2026-11-30

package server

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
)

// A book whose empty row was fetched before the search asked its ISBN (the
// identifier stage) is re-asked, and charged to the per-tick re-ask cap like a
// changed primary query: it is library-wide work this change adds.
func TestUnfetched_IdentifierQuestionReaskIsCapped(t *testing.T) {
	f := newFallbackFixture(t, 800)
	recordAsks(f, nil)
	var books []*database.Book
	for i := range 3 {
		b := f.book(t, fmt.Sprintf("Batman Year %d", i+1), func(b *database.Book) {
			b.FilePath = fmt.Sprintf("/lib/Bruce Wayne/Batman Year %d/Batman Year %d.m4b", i+1, i+1)
		})
		f.fetchOnce(context.Background(), t, b.ID)
		books = append(books, b)
	}
	sel := func() unfetchedSelection {
		s, err := unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, metabatch.NewFolderMemo(f.store), nil, 800)
		require.NoError(t, err)
		return s
	}
	require.Empty(t, sel().IDs, "fixture: every row is current and known empty")

	for _, b := range books {
		got, err := f.store.GetBookByID(b.ID)
		require.NoError(t, err)
		got.ISBN13 = new("9780000000019")
		_, err = f.store.UpdateBook(got.ID, got)
		require.NoError(t, err)
	}
	require.NoError(t, f.store.SetSetting(metabatch.SettingTranscriptReaskPerTick, "2", "string", false))
	s := sel()
	assert.Len(t, s.IDs, 2, "the cap holds the identifier re-ask too")
	assert.Equal(t, 2, s.ReaskPrimaryChanged)
	assert.Equal(t, 1, s.ReaskDeferred)
}

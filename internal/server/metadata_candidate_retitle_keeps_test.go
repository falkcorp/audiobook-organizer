// file: internal/server/metadata_candidate_retitle_keeps_test.go
// version: 1.0.0
// guid: 0b7e4d92-6a13-4c58-9f20-3d1a8e5c7b64
// last-edited: 2026-11-29

package server

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// A rename keeps the candidates (marked Stale); an empty refetch of the new
// title must not wipe them, and the scheduled candidate fetch must then settle
// the book as known-empty instead of asking every provider on every run (a
// Stale row is otherwise re-asked: it would loop). The row is left alone: its
// old candidates are never served as the new title's match.
func TestCandidateFetch_RetitledBookKeepsStaleCandidatesAndSettles(t *testing.T) {
	s, cleanup := setupTestServer(t)
	defer cleanup()
	store := s.storeForWiring()

	book, err := store.CreateBook(&database.Book{Title: "Batman: Year One", FilePath: "/lib/by1/book.m4b"})
	require.NoError(t, err)
	src := &countingSource{name: "SrcA", results: []metadata.BookMetadata{{Title: "Batman: Year One"}}}
	mfs := metafetch.NewService(store)
	mfs.SetOverrideSources([]metadata.MetadataSource{src})
	s.metadataFetchService = mfs

	first := runCandidateFetch(t, s, "op-retitle-1", []string{book.ID}, false)
	require.Equal(t, "matched", first[book.ID].Status)

	book.Title = "Batman: The Long Halloween"
	_, err = store.UpdateBook(book.ID, book)
	require.NoError(t, err)
	row, err := store.GetMetadataCache(book.ID)
	require.NoError(t, err)
	require.True(t, row.Stale, "fixture: the retitle marks the row Stale")

	src.results = nil // nothing for the new title
	second := runCandidateFetch(t, s, "op-retitle-2", []string{book.ID}, false)
	require.Equal(t, "no_match", second[book.ID].Status)
	row, err = store.GetMetadataCache(book.ID)
	require.NoError(t, err)
	require.Len(t, row.Candidates, 1, "the old title's candidate survived the empty refetch")
	require.True(t, row.Stale)

	before := src.calls.Load()
	third := runCandidateFetch(t, s, "op-retitle-3", []string{book.ID}, false)
	require.Equal(t, before, src.calls.Load(), "a settled retitled book is not asked again")
	require.Equal(t, "no_match", third[book.ID].Status)
	require.Equal(t, candidateCachedKnownEmpty, third[book.ID].Cached)
	row, err = store.GetMetadataCache(book.ID)
	require.NoError(t, err)
	require.Len(t, row.Candidates, 1)
	require.True(t, row.Stale)
}

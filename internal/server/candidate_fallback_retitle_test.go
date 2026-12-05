// file: internal/server/candidate_fallback_retitle_test.go
// version: 1.0.0
// guid: 061c6cc0-3773-487b-969a-b0bdacdf99dc
// last-edited: 2026-11-29

package server

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// retitledBook fetches a book under its first title (Audible answers), then
// retitles it: the store keeps the row and marks it Stale.
func (f *fallbackFixture) retitledBook(t *testing.T, from, to string) *database.Book {
	t.Helper()
	f.audible.answer = answersTitle(from, "A. Writer")
	b := f.book(t, from)
	require.Equal(t, "matched", f.run(t, b.ID)[b.ID].Status)
	b.Title = to
	_, err := f.store.UpdateBook(b.ID, b)
	require.NoError(t, err)
	row, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.True(t, row.Stale, "fixture: the retitle marks the row Stale")
	return b
}

// The fallback providers are asked after the chain's empty answer, and an
// empty answer from them too must not wipe the old title's candidates the
// chain's write kept (the returned entry the fallback receives has none, and
// its own empty write carries them again).
func TestCandidateFallback_RetitledBookKeepsStaleCandidatesWhenEveryProviderIsEmpty(t *testing.T) {
	f := newFallbackFixture(t, 800)
	b := f.retitledBook(t, "Batman: Year One", "Batman: The Long Halloween")
	f.audible.answer = nil

	r := f.run(t, b.ID)[b.ID]
	require.Equal(t, "no_match", r.Status)
	require.Nil(t, r.Candidate, "the old title's candidate is not offered as the new title's match")
	require.Positive(t, f.google.calls.Load(), "the fallback providers were asked")

	row, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.Len(t, row.Candidates, 1, "the old title's candidate survived chain and fallback")
	require.True(t, row.Stale)
}

// A fallback provider that finds the new title replaces the row: only its
// candidate remains and Stale is cleared (the merge never pulls the stale
// candidates in).
func TestCandidateFallback_RetitledBookFallbackResultReplacesStaleRow(t *testing.T) {
	f := newFallbackFixture(t, 800)
	b := f.retitledBook(t, "Batman: Year One", "Batman: The Long Halloween")
	f.audible.answer = nil
	f.google.answer = answersTitle("Batman: The Long Halloween", "A. Writer")

	r := f.run(t, b.ID)[b.ID]
	require.Equal(t, "matched", r.Status)
	require.NotNil(t, r.Candidate)
	require.Equal(t, "Batman: The Long Halloween", r.Candidate.Title)

	row, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.False(t, row.Stale)
	require.Len(t, row.Candidates, 1)
	var c metafetch.MetadataCandidate
	require.NoError(t, json.Unmarshal(row.Candidates[0], &c))
	require.Equal(t, "Batman: The Long Halloween", c.Title)
}

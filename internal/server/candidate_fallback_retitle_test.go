// file: internal/server/candidate_fallback_retitle_test.go
// guid: 061c6cc0-3773-487b-969a-b0bdacdf99dc

package server

import (
	"context"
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

func (f *fallbackFixture) selection(t *testing.T) unfetchedSelection {
	t.Helper()
	sel, err := unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, f.s.newFolderMemo(f.store), nil, 800)
	require.NoError(t, err)
	return sel
}

// A retitled book whose new title nobody knows leaves the scheduled queue after
// one run. Its row stays Stale (the old candidates are kept for review), and the
// selection picked every such row on every tick: 296 books, four times a day.
func TestUnfetchedSelection_RetitledBookKnownEmptyLeavesTheQueue(t *testing.T) {
	f := newFallbackFixture(t, 800)
	b := f.retitledBook(t, "Batman: Year One", "Batman: The Long Halloween")
	f.audible.answer = nil
	require.Equal(t, []string{b.ID}, f.selection(t).IDs, "a retitled book is asked under its new title")

	require.Equal(t, "no_match", f.run(t, b.ID)[b.ID].Status)
	require.Empty(t, f.selection(t).IDs, "every provider answered: nothing is left to ask")
	row, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.True(t, row.Stale)
	require.Len(t, row.Candidates, 1)

	// Renamed back before anything else: asked once more, then settled too.
	b.Title = "Batman: Year One"
	_, err = f.store.UpdateBook(b.ID, b)
	require.NoError(t, err)
	require.Equal(t, []string{b.ID}, f.selection(t).IDs)
	require.Equal(t, "no_match", runCandidateFetch(t, f.s, "op-forced", []string{b.ID}, true)[b.ID].Status)
	require.Empty(t, f.selection(t).IDs, "a rename undone settles as well")
}

// The later stand-ins of such a book are each asked once. Every write used to
// drop the stamps of the ones before it, so the ladder never finished.
func TestLadder_RetitledBookKeepsEveryStamp(t *testing.T) {
	f := newFallbackFixture(t, 800)
	b := f.ladderBook(t)
	f.audible.answer = answersTitle("The Long Halloween", "Harvey Dent")
	require.Equal(t, "matched", f.run(t, b.ID)[b.ID].Status)
	b.Title = "Batman: Dark Victory"
	b.TranscribedTitle, b.TranscribedAuthor = new("Robin Year One"), new("Harvey Dent")
	b.IntroTranscription = new("Robin Year One written by Harvey Dent, read by Alfred Pennyworth.")
	_, err := f.store.UpdateBook(b.ID, b)
	require.NoError(t, err)
	asks := recordAsks(f, nil)

	require.Equal(t, "no_match", f.run(t, b.ID)[b.ID].Status)
	require.Greater(t, len(asks.titlesOf("Audible")), 2, "fixture: several stand-ins were asked")
	row, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.True(t, row.Stale, "fixture: the row still keeps the old candidates")
	require.Len(t, row.RungAttempts, len(asks.titlesOf("Audible")), "each stand-in is stamped")
	require.Empty(t, f.selection(t).IDs)

	before := len(asks.all())
	require.Equal(t, "no_match", f.run(t, b.ID)[b.ID].Status)
	require.Len(t, asks.all(), before, "nothing is asked twice")
}

// A deferred Google lookup keeps the book waiting for Google alone.
func TestUnfetchedSelection_RetitledBookWaitsForGoogleOnly(t *testing.T) {
	f := newFallbackFixture(t, 800)
	b := f.retitledBook(t, "Batman: Year One", "Batman: The Long Halloween")
	f.audible.answer = nil
	f.limit = 0
	f.run(t, b.ID)
	sel := f.selection(t)
	require.Equal(t, []string{b.ID}, sel.IDs, "Google still owes an answer")
	require.Zero(t, sel.Stale, "selected for the fallback, not as a stale row")
	require.Equal(t, 1, sel.FallbackPending)

	f.limit = 800
	f.resetCalls()
	require.Equal(t, "no_match", f.run(t, b.ID)[b.ID].Status)
	require.Zero(t, f.audible.calls.Load(), "the chain already answered")
	require.Zero(t, f.openlib.calls.Load(), "so did Open Library")
	require.Positive(t, f.google.calls.Load())
	require.Empty(t, f.selection(t).IDs)
}

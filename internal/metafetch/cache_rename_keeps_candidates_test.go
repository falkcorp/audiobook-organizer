// file: internal/metafetch/cache_rename_keeps_candidates_test.go
// version: 1.0.0
// guid: 89a1c813-f1bc-4d8b-b978-27088e0d7d00
// last-edited: 2026-11-29

package metafetch

import (
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// A rename keeps the book's candidate row, marked Stale (the store); an empty
// refetch of the NEW title must not wipe the old title's candidates. They stay
// Stale, so the apply gate still refuses them, and the batch verdict settles
// the book as known-empty instead of asking every provider on every run.
// Fixtures are Batman titles only.

const (
	retitleFromTitle = "Batman: Year One"
	retitleToTitle   = "Batman: The Long Halloween"
)

type retitleKeepFixture struct {
	*verdictFixture
	id  string
	src *verdictSource
}

// newRetitleKeepFixture seeds a candidate row for retitleFromTitle through the batch
// fetch, then retitles the book to retitleToTitle (the row is marked Stale).
func newRetitleKeepFixture(t *testing.T) *retitleKeepFixture {
	t.Helper()
	f := newVerdictFixture(t)
	b, err := f.store.CreateBook(&database.Book{Title: retitleFromTitle, FilePath: "/lib/by1/book.m4b"})
	require.NoError(t, err)
	src := &verdictSource{name: "Src", results: []metadata.BookMetadata{{Title: retitleFromTitle}}}
	f.mfs.SetOverrideSources([]metadata.MetadataSource{src})
	f.batchFetch(b.ID)
	row, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.Len(t, row.Candidates, 1, "fixture: the old title has a candidate")
	require.False(t, row.Stale)
	rf := &retitleKeepFixture{verdictFixture: f, id: b.ID, src: src}
	rf.rename(t, retitleToTitle)
	row, err = f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.True(t, row.Stale, "fixture: the store marks the row Stale on a retitle")
	require.Len(t, row.Candidates, 1)
	return rf
}

func (rf *retitleKeepFixture) rename(t *testing.T, title string) {
	t.Helper()
	_, err := rf.store.ModifyBook(rf.id, func(b *database.Book) error { b.Title = title; return nil })
	require.NoError(t, err)
}

func (rf *retitleKeepFixture) row(t *testing.T) *database.MetadataCandidateCache {
	t.Helper()
	row, err := rf.store.GetMetadataCache(rf.id)
	require.NoError(t, err)
	require.NotNil(t, row)
	return row
}

func TestRetitleKeep_EmptyRefetchKeepsTheOldCandidatesStale(t *testing.T) {
	rf := newRetitleKeepFixture(t)
	oldRow := rf.row(t)
	rf.src.results = nil // the providers have nothing for the new title

	require.Equal(t, BatchVerdictNone, rf.batchFetch(rf.id), "a Stale row is re-asked once")

	row := rf.row(t)
	require.Len(t, row.Candidates, 1, "the old title's candidate survives an empty refetch")
	require.True(t, row.Stale, "and stays Stale")
	require.Equal(t, oldRow.StaleQuestionFP, row.StaleQuestionFP, "the OLDEST question is kept")
	require.True(t, row.FetchedAt.Equal(oldRow.FetchedAt), "FetchedAt dates the candidates, not this look")
	require.NotNil(t, row.LastEmptyFetchAt)
	require.NotEqual(t, oldRow.SourceHash, row.SourceHash, "the row now answers the new question")

	// The apply gate still refuses it.
	var cand MetadataCandidate
	require.NoError(t, json.Unmarshal(row.Candidates[0], &cand))
	require.ErrorIs(t, CandidateIdentityStale(row, rf.book(rf.id), &cand), ErrCandidateRowStale)
}

// No loop: the settled row is known-empty, so the next scheduled run asks no
// provider and leaves the row alone.
func TestRetitleKeep_SettledStaleRowIsKnownEmptyAndNotReasked(t *testing.T) {
	rf := newRetitleKeepFixture(t)
	rf.src.results = nil
	rf.batchFetch(rf.id)
	calls := rf.src.calls.Load()
	before := rf.row(t)

	for range 3 {
		require.Equal(t, BatchVerdictKnownEmpty, rf.batchFetch(rf.id))
	}
	require.Equal(t, calls, rf.src.calls.Load(), "no provider is called for a settled row")
	after := rf.row(t)
	require.Equal(t, before.Candidates, after.Candidates)
	require.True(t, after.Stale)
}

// A forced second empty refetch takes the same-hash path: it must not clear
// Stale over candidates that answer the old title.
func TestRetitleKeep_SecondEmptyRefetchKeepsStale(t *testing.T) {
	rf := newRetitleKeepFixture(t)
	rf.src.results = nil
	rf.batchFetch(rf.id)
	require.True(t, rf.row(t).Stale)

	b := rf.book(rf.id)
	got, err := rf.mfs.FetchAndCacheLimited(t.Context(), nil, rf.id, b.Title, "", "", "", SearchOptions{BypassFetchCache: true})
	require.NoError(t, err)
	require.Empty(t, got.Candidates, "the caller's answer is empty: the old title's candidate is not this search's result")
	row := rf.row(t)
	require.True(t, row.Stale, "the flag survives the second empty answer")
	require.Len(t, row.Candidates, 1)
}

// An answer WITH results replaces the row and clears Stale, as before, and the
// old title's candidates are not merged into it.
func TestRetitleKeep_NonEmptyRefetchReplacesAndClearsStale(t *testing.T) {
	rf := newRetitleKeepFixture(t)
	rf.src.results = []metadata.BookMetadata{{Title: retitleToTitle}}
	rf.batchFetch(rf.id)

	row := rf.row(t)
	require.False(t, row.Stale)
	require.Empty(t, row.StaleQuestionFP)
	require.Len(t, row.Candidates, 1)
	var cand MetadataCandidate
	require.NoError(t, json.Unmarshal(row.Candidates[0], &cand))
	require.Equal(t, retitleToTitle, cand.Title)
}

// Fresh results merged into a Stale row (a MergeWithCached write whose row is
// Stale under the same hash) do not carry the stale candidates.
func TestRetitleKeep_MergeIntoStaleRowDropsTheStaleCandidates(t *testing.T) {
	mfs := preserveFixture(t)
	require.NoError(t, mfs.db.PutMetadataCache(&MetadataCandidateCache{
		BookID: preserveBookID, SourceHash: hashSearchInputs(preserveBookID, preserveQuery, preserveAuthor, "", ""),
		Stale: true, StaleQuestionFP: "fp-synthetic",
		Candidates: []json.RawMessage{json.RawMessage(`{"title":"Batman: Year One","source":"Src"}`)},
	}))
	got := mfs.cacheSearchResponse(preserveBookID, preserveQuery, preserveAuthor, "", "",
		&SearchMetadataResponse{Results: []MetadataCandidate{{Title: preserveQuery}}, mergeCached: true})
	require.False(t, got.Stale)
	require.Len(t, got.Candidates, 1, "only the fresh answer; the stale candidate answered another title")
	var c MetadataCandidate
	require.NoError(t, json.Unmarshal(got.Candidates[0], &c))
	require.Equal(t, preserveQuery, c.Title)
}

// A rename back: the empty refetch keeps the candidates Stale (conservative:
// visible, never auto-applied) until a refetch with results replaces the row.
func TestRetitleKeep_RenameBackKeepsStaleOnEmpty(t *testing.T) {
	rf := newRetitleKeepFixture(t)
	rf.src.results = nil
	rf.batchFetch(rf.id)
	rf.rename(t, retitleFromTitle)
	// Bypass the per-source fetch cache: it still holds the first title's
	// answer, which would make this a non-empty refetch.
	b := rf.book(rf.id)
	_, err := rf.mfs.FetchAndCacheLimited(t.Context(), nil, rf.id, b.Title, "", "", "", SearchOptions{BypassFetchCache: true})
	require.NoError(t, err)
	row := rf.row(t)
	require.True(t, row.Stale)
	require.Len(t, row.Candidates, 1)
}

// A Stale row with no candidates has nothing to keep: an empty answer still
// writes the fresh row the existing contract describes.
func TestRetitleKeep_StaleRowWithoutCandidatesIsReplaced(t *testing.T) {
	mfs := preserveFixture(t)
	require.NoError(t, mfs.db.PutMetadataCache(&MetadataCandidateCache{
		BookID: preserveBookID, SourceHash: "hash-of-the-old-title", Stale: true, StaleQuestionFP: "fp-synthetic",
	}))
	got := mfs.cacheSearchResponse(preserveBookID, preserveQuery, preserveAuthor, "", "", &SearchMetadataResponse{})
	require.False(t, got.Stale)
	require.Empty(t, got.Candidates)
}

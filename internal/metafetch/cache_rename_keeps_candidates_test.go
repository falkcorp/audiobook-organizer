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

// A row with candidates and empty answers recorded BEFORE the retitle (an
// earlier empty refetch kept the candidates), retitled and then restored by an
// undo: the hash matches again, but the answers predate the Stale mark. The
// verdict must not settle it as known-empty; it is re-asked.
func TestRetitleKeep_RestoredTitleWithOldEmptyAnswersIsReasked(t *testing.T) {
	f := newVerdictFixture(t)
	b, err := f.store.CreateBook(&database.Book{Title: retitleFromTitle, FilePath: "/lib/by1/restored.m4b"})
	require.NoError(t, err)
	src := &verdictSource{name: "Src", results: []metadata.BookMetadata{{Title: retitleFromTitle}}}
	f.mfs.SetOverrideSources([]metadata.MetadataSource{src})
	f.batchFetch(b.ID)
	// A forced empty refetch of the same title keeps the candidates and
	// records the empty answers on the row.
	src.results = nil
	_, err = f.mfs.FetchAndCacheLimited(t.Context(), nil, b.ID, retitleFromTitle, "", "", "", SearchOptions{BypassFetchCache: true})
	require.NoError(t, err)
	row, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.Len(t, row.Candidates, 1, "fixture: candidates preserved on an empty answer")
	require.NotEmpty(t, row.EmptyAnswers, "fixture: empty answers recorded")

	rf := &retitleKeepFixture{verdictFixture: f, id: b.ID, src: src}
	rf.rename(t, retitleToTitle)
	require.True(t, rf.row(t).Stale)
	rf.rename(t, retitleFromTitle) // the undo
	_, verdict, _ := f.mfs.CachedBatchVerdict(f.book(b.ID), retitleFromTitle, "")
	require.Equal(t, BatchVerdictNone, verdict, "answers that predate the Stale mark do not settle it")
}

// staleRowWith seeds a Stale row (the store's mark after a retitle) holding
// the given candidates, under a hash no current search matches.
func staleRowWith(t *testing.T, f *verdictFixture, id string, cands ...MetadataCandidate) {
	t.Helper()
	rows := make([]json.RawMessage, 0, len(cands))
	for _, c := range cands {
		raw, err := json.Marshal(c)
		require.NoError(t, err)
		rows = append(rows, raw)
	}
	require.NoError(t, f.store.PutMetadataCache(&database.MetadataCandidateCache{
		BookID: id, SourceHash: "hash-of-the-old-title", Stale: true, StaleQuestionFP: "fp-old-title",
		FetchedForASIN: "B0OLDASIN1", Candidates: rows,
	}))
}

// The catalog stage found the book as it is NOW while every provider answered
// nothing: that is an answer. Nothing of the old title is carried into it, the
// row is not Stale, and its rows carry no stamp of the old row's ASIN.
func TestRetitleKeep_CatalogAnswerReplacesTheStaleRow(t *testing.T) {
	f := newVerdictFixture(t)
	staleRowWith(t, f, "bk-cat1", MetadataCandidate{Source: "SrcA", Title: retitleFromTitle, ASIN: "B0OLDPROV1", Score: 0.9})
	f.mfs.cacheSearchResponse("bk-cat1", stageTitle, stageAuthor, "", "", &SearchMetadataResponse{
		Results: []MetadataCandidate{catRow("B0CATNEW01")}, catalogAnswered: true, BookASIN: "B0NEWASIN1",
	})
	row, err := f.store.GetMetadataCache("bk-cat1")
	require.NoError(t, err)
	require.False(t, row.Stale)
	require.Empty(t, row.StaleQuestionFP)
	require.Equal(t, "B0NEWASIN1", row.FetchedForASIN, "no stamp inherited from the old row")
	require.Equal(t, []string{"B0CATNEW01"}, asinsOf(storedCandidates(t, f, "bk-cat1")))
}

// The catalog answered with nothing: its stored rows go (the catalog no longer
// has them) but a provider candidate kept across the retitle stays, Stale.
func TestRetitleKeep_CatalogAnsweredEmptyKeepsOnlyTheProviderCandidates(t *testing.T) {
	f := newVerdictFixture(t)
	staleRowWith(t, f, "bk-cat2",
		MetadataCandidate{Source: "SrcA", Title: retitleFromTitle, ASIN: "B0OLDPROV1", Score: 0.9}, catRow("B0OLDCAT01"))
	f.mfs.cacheSearchResponse("bk-cat2", stageTitle, stageAuthor, "", "", &SearchMetadataResponse{catalogAnswered: true})
	row, err := f.store.GetMetadataCache("bk-cat2")
	require.NoError(t, err)
	require.True(t, row.Stale)
	require.Equal(t, []string{"B0OLDPROV1"}, asinsOf(storedCandidates(t, f, "bk-cat2")))
}

// The only kept candidates were catalog rows and the catalog now answers
// nothing: nothing is kept, so nothing is Stale.
func TestRetitleKeep_CatalogRowsOnlyAndAnsweredEmptyClearsTheRow(t *testing.T) {
	f := newVerdictFixture(t)
	staleRowWith(t, f, "bk-cat3", catRow("B0OLDCAT01"))
	f.mfs.cacheSearchResponse("bk-cat3", stageTitle, stageAuthor, "", "", &SearchMetadataResponse{catalogAnswered: true})
	row, err := f.store.GetMetadataCache("bk-cat3")
	require.NoError(t, err)
	require.False(t, row.Stale)
	require.Empty(t, row.Candidates)
}

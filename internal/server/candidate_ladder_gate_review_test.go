// file: internal/server/candidate_ladder_gate_review_test.go
// guid: 7c4e1a93-2b58-4d06-9f3e-b6a82d5c1e40

package server

import (
	"context"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// flakySource is a chain source that fails every search of one title and
// answers nothing to the others.
type flakySource struct {
	mu     sync.Mutex
	failOn string
	asked  []string
}

func (f *flakySource) ProviderID() string { return metadata.SourceIDHardcover }
func (f *flakySource) Name() string       { return "Hardcover" }
func (f *flakySource) search(title string) ([]metadata.BookMetadata, error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.asked = append(f.asked, title)
	if title == f.failOn {
		return nil, &metadata.ProviderStatusError{Provider: "hardcover", Status: 503, Body: "unavailable"}
	}
	return nil, nil
}
func (f *flakySource) SearchByTitle(_ context.Context, title string) ([]metadata.BookMetadata, error) {
	return f.search(title)
}
func (f *flakySource) SearchByTitleAndAuthor(_ context.Context, title, _ string) ([]metadata.BookMetadata, error) {
	return f.search(title)
}
func (f *flakySource) setFailOn(title string) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.failOn = title
}

// A rung one chain source could not answer is not an answered rung: the
// ladder stops there, no fallback provider is asked, the rung is not stamped,
// and the next run asks it again. Before 2026-11-30 the rung was stamped
// because the other chain source answered, the ladder went on, and Google
// Books was funded on a ladder Hardcover/Audnexus never answered.
func TestLadder_RungAChainSourceFailedStopsTheLadderAndIsAskedAgain(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, nil)
	flaky := &flakySource{failOn: "Year One"}
	f.mfs.SetOverrideSources([]metadata.MetadataSource{f.audible, flaky, f.openlib, f.google})
	b := f.ladderBook(t)

	r := f.fetchOnce(context.Background(), t, b.ID)
	assert.Equal(t, "error", r.Status, "a rung a chain source failed is not a finished ladder")
	assert.Contains(t, r.Error, "hardcover")
	assert.Zero(t, f.google.calls.Load(), "Google Books is asked on a ladder Hardcover never answered")
	assert.Zero(t, f.openlib.calls.Load(), "nor Open Library")
	assert.NotContains(t, asks.titlesOf("Audible"), "Batman Year One", "the ladder went on past the failed rung")
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	assert.False(t, hasRungStamp(entry, metabatch.SearchQuerySourceTitle), "the failed rung was stamped answered")

	// Hardcover is back: once the rung's backoff has run out, the next run asks
	// the own-title rung again.
	later := time.Now().UTC().Add(database.OwedBackoff[0] + time.Minute)
	t.Cleanup(metafetch.SetClockForTesting(func() time.Time { return later }))
	flaky.setFailOn("")
	f.resetCalls()
	before := len(asks.all())
	r = f.fetchOnce(context.Background(), t, b.ID)
	assert.NotEqual(t, "error", r.Status, r.Error)
	assert.Contains(t, asks.all()[before:], "Audible:Year One", "the unanswered rung was not asked again")
}

// With no chain source active a ladder rung has nothing to ask: metafetch
// reads an empty OnlySources as "every source", so a rung would otherwise
// send its stand-in titles to Open Library and Google Books.
func TestLadder_NoChainSourceAsksNoRung(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, nil)
	f.mfs.SetOverrideSources([]metadata.MetadataSource{f.openlib, f.google})
	b := f.ladderBook(t)

	f.fetchOnce(context.Background(), t, b.ID)
	for _, provider := range []string{"Open Library", "Google Books"} {
		for _, title := range asks.titlesOf(provider) {
			assert.Equal(t, "The Long Halloween", title, "%s was asked a ladder rung's stand-in", provider)
		}
	}
}

// A misfiled transcript's primary finds a book the book's own title does not
// name; the ladder is cut before the own-title rung. The next selection must
// pick the book up for that rung: the ladder's stop rule (a usable candidate
// that answers a rung) decides, not NoUsableCandidate, which counts the
// review-only misfiled find as usable.
func TestLadder_MisfiledPrimaryCutShortIsSelectedForItsOwnTitleRung(t *testing.T) {
	f := newFallbackFixture(t, 800)
	recordAsks(f, nil)
	b := f.ladderBook(t)

	ctx, cancel := context.WithCancel(context.Background())
	f.audible.answer = func(q string) []metadata.BookMetadata {
		switch q {
		case "The Long Halloween":
			return answersTitle("The Long Halloween", "Harvey Dent")(q)
		case "Year One":
			cancel()
		}
		return nil
	}
	f.fetchOnce(ctx, t, b.ID)

	sel, err := unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, metabatch.NewFolderMemo(f.store), nil, 800)
	require.NoError(t, err)
	assert.Contains(t, sel.IDs, b.ID, "a misfiled primary's ladder, cut before the own-title rung, is never resumed")
}

// The bulk preview reads the book through withCachedImportPaths: the rollback
// flag must reach batchPrimaryQuery through it, or turning the feature off
// leaves the apply paths resolving the transcript-first query.
func TestBatchPrimaryQuery_FlagOffReachesThroughTheImportRootsWrapper(t *testing.T) {
	f := newFallbackFixture(t, 800)
	b := f.ladderBook(t)
	wrapped := withCachedImportPaths(f.store)
	require.Equal(t, metabatch.SearchQuerySourceTranscribedTitle, batchPrimaryQuery(wrapped, b).Source, "fixture: flag on")

	require.NoError(t, f.store.SetSetting(metabatch.SettingTranscriptFirstSearch, "off", "string"))
	got := batchPrimaryQuery(wrapped, b)
	assert.NotEqual(t, metabatch.SearchQuerySourceTranscribedTitle, got.Source, "the flag is off but the wrapper read it as on")
	assert.Equal(t, "Year One", got.Title)
}

// A later rung that FINDS something is merged into the row, never replaces it:
// the misfiled transcript's review-only find and the own-title rung's find are
// both on the row afterwards. (An empty rung keeping the row is pinned by
// TestLadder_EmptyLaterRungKeepsPrimaryCandidatesAndFallbackWaitsForTheLadder;
// this is the case where the rung has results of its own.)
func TestLadder_LaterRungWithResultsMergesIntoTheRow(t *testing.T) {
	f := newFallbackFixture(t, 800)
	recordAsks(f, map[string]string{"The Long Halloween": "The Long Halloween", "Year One": "Year One"})
	b := f.ladderBook(t)

	f.fetchOnce(context.Background(), t, b.ID)
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	var titles []string
	for _, c := range candidatesOf(t, entry) {
		titles = append(titles, c.Title)
	}
	assert.Contains(t, titles, "The Long Halloween", "the own-title rung's answer replaced the primary's candidate")
	assert.Contains(t, titles, "Year One")
}

// The bulk fetch leaves Google Books to the candidate fetch's finished ladder.
func TestPrepareFetchChain_LeavesGoogleBooksOut(t *testing.T) {
	f := newFallbackFixture(t, 800)
	live, err := prepareFetchChain(context.Background(), []metadata.MetadataSource{f.audible, f.openlib, f.google}, false)
	require.NoError(t, err)
	assert.Equal(t, []metadata.MetadataSource{f.audible, f.openlib}, live)
	_, err = prepareFetchChain(context.Background(), []metadata.MetadataSource{f.google}, false)
	assert.ErrorIs(t, err, metafetch.ErrOnlyReviewOnlyBackground)
}

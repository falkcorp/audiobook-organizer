// file: internal/metafetch/found_answer_kept_test.go
// guid: a3c9ce45-6e3c-41be-b934-b2415022cb6c

package metafetch

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// withKeptAnswers is withSharedCache on the shipped found-answer TTL.
func withKeptAnswers(t *testing.T, shared bool) {
	t.Helper()
	withSharedCache(t, shared)
	config.SetForTest(func(c *config.Config) {
		c.MetadataFetchCacheTTLDays = config.DefaultMetadataFetchCacheTTLDays
	})
}

const years5 = 5 * 365 * 24 * time.Hour

// otherBook is what a provider without the book answers: some other book.
func otherBook(string, string) []metadata.BookMetadata {
	return []metadata.BookMetadata{{Title: "Unrelated Cookery", Author: "Someone Else", ASIN: "B0OTHER001"}}
}

// By default a found answer never expires, while an edited title and a forced
// search still ask live.
func TestFoundAnswer_KeptByDefault(t *testing.T) {
	withKeptAnswers(t, true)
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	withClock(t, &now)
	svc, _ := newPCacheService(t)
	src := &scriptedProvider{id: metadata.SourceIDAudible, answer: echoAnswer}

	askFor(svc, src, "book-a", titleAuthor("Title 000602", "Author 07"), SearchOptions{})
	now = now.Add(years5)
	st := askFor(svc, src, "book-a", titleAuthor("Title 000602", "Author 07"), SearchOptions{})
	require.EqualValues(t, 1, src.calls.Load(), "a found answer is replayed for good")
	require.Len(t, st.results, 1)

	askFor(svc, src, "book-a", titleAuthor("Title 000603", "Author 07"), SearchOptions{})
	require.EqualValues(t, 2, src.calls.Load(), "an edited title is a new question")
	askFor(svc, src, "book-a", titleAuthor("Title 000602", "Author 07"), SearchOptions{BypassFetchCache: true})
	require.EqualValues(t, 3, src.calls.Load(), "Search again asks live")
}

// A found product is kept like a found answer; "no such product" is not.
func TestFoundProduct_KeptByDefault(t *testing.T) {
	withKeptAnswers(t, true)
	for _, kind := range []string{database.PCacheKindQuestion, database.PCacheKindProduct} {
		ttl := PCacheTTLFor(kind, metadata.SourceIDAudible)
		assert.Zero(t, ttl.Positive, "%s: no age limit", kind)
		assert.Equal(t, 14*24*time.Hour, ttl.Negative, kind)
	}
}

// An answer holding only other books is not a found answer for this book: the
// book may be listed later, so the question is asked again after 180 days.
func TestUnmatchedAnswer_AskedAgain(t *testing.T) {
	for name, shared := range map[string]bool{"shared": true, "per book": false} {
		t.Run(name, func(t *testing.T) {
			withKeptAnswers(t, shared)
			now := time.Now().UTC()
			withClock(t, &now)
			svc, _ := newPCacheService(t)
			src := &scriptedProvider{id: metadata.SourceIDAudible, answer: otherBook}
			v := titleAuthor("Title 000604", "Author 07")

			askFor(svc, src, "book-a", v, SearchOptions{})
			now = now.Add(179 * 24 * time.Hour)
			askFor(svc, src, "book-a", v, SearchOptions{})
			require.EqualValues(t, 1, src.calls.Load(), "inside 180 days it is replayed")

			now = now.Add(2 * 24 * time.Hour)
			src.answer = echoAnswer // listed since
			st := askFor(svc, src, "book-a", v, SearchOptions{})
			require.EqualValues(t, 2, src.calls.Load())
			require.Len(t, st.results, 1)
			require.Equal(t, "Title 000604", st.results[0].Title)
		})
	}
}

// A re-ask that comes back empty keeps the stored answer, which another book
// may match, and is not repeated on the next search.
func TestUnmatchedAnswer_EmptyReaskKeepsAnswerAndRestamps(t *testing.T) {
	withKeptAnswers(t, true)
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	withClock(t, &now)
	svc, kv := newPCacheService(t)
	src := &scriptedProvider{id: metadata.SourceIDAudible, answer: otherBook}
	v := titleAuthor("Title 000605", "Author 07")
	askFor(svc, src, "book-a", v, SearchOptions{})

	now = now.Add(181 * 24 * time.Hour)
	src.answer = nil
	askFor(svc, src, "book-a", v, SearchOptions{})
	askFor(svc, src, "book-a", v, SearchOptions{})
	require.EqualValues(t, 2, src.calls.Load(), "asked again once")
	keys := kv.keys(database.PCacheQuestionPrefix)
	require.Len(t, keys, 1)
	var e database.PCacheEntry
	require.NoError(t, json.Unmarshal(kv.m[keys[0]], &e))
	assert.False(t, e.Empty, "the stored answer survives")
	assert.True(t, e.AskedAt.Equal(now))
}

// The bulk walk follows the same rule on its filtered (series-variant) rungs.
func TestWalkSourceChain_UnmatchedVariantAskedAgain(t *testing.T) {
	withKeptAnswers(t, true)
	now := time.Date(2026, 10, 11, 12, 0, 0, 0, time.UTC)
	withClock(t, &now)
	svc, _ := newPCacheService(t)
	const title = "Eternal Dominion, Book 04 - Assertions"
	literal := map[string]bool{title: true, stripChapterFromTitle(title): true}
	src := &scriptedProvider{id: metadata.SourceIDAudible, answer: func(q, a string) []metadata.BookMetadata {
		if literal[q] {
			return nil
		}
		return otherBook(q, a)
	}}
	chain := []metadata.MetadataSource{src}
	walk := func() ChainOutcome {
		out, err := WalkSourceChain(context.Background(), svc.db, chain, NewProviderSemaphore(chain, 2), "book-a", title, "Author 07", "v1:book-a", 0)
		require.NoError(t, err)
		return out
	}
	require.Empty(t, walk().Results)
	first := src.calls.Load()
	now = now.Add(24 * time.Hour)
	walk()
	require.Equal(t, first, src.calls.Load(), "a fresh unmatched answer is replayed")

	now = now.Add(181 * 24 * time.Hour)
	src.answer = func(q, a string) []metadata.BookMetadata {
		if literal[q] {
			return nil
		}
		return []metadata.BookMetadata{{Title: "Assertions", Series: "Eternal Dominion", SeriesPosition: "4", Author: a}}
	}
	require.NotEmpty(t, walk().Results, "the variant is asked again and finds the book")
}

// A row without an identity stamp is never replayed, so "never expire" does
// not let it keep a book out of the bulk fetch for good.
func TestCoversSkip_UnstampedRowStillAgesOut(t *testing.T) {
	svc, kv := newPCacheService(t)
	put := func(book, identity string, age time.Duration) {
		blob, err := json.Marshal(database.CachedMetadataEntry{BookID: book, Source: "audible", Results: json.RawMessage(`[{}]`),
			CachedAt: time.Now().Add(-age), SearchIdentity: identity})
		require.NoError(t, err)
		kv.m["metadata_fetch_cache:"+book+":audible"] = blob
	}
	covers := func(book string) bool {
		return database.CachedMetadataCoversSkip(svc.db, book, "audible", "", "v1:x", 0)
	}
	put("stamped", "v1:x", years5)
	put("recent", "", 24*time.Hour)
	put("old", "", 181*24*time.Hour)
	assert.True(t, covers("stamped"))
	assert.True(t, covers("recent"))
	assert.False(t, covers("old"))
}

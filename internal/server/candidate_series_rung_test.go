// file: internal/server/candidate_series_rung_test.go
// guid: 32711e09-17fa-4f60-a880-d7ca7cf55594

package server

import (
	"context"
	"strconv"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// seriesBook is book 5 of "Night Shelf", which the store files under the title
// "The Lantern" like every other volume of it.
func (f *fallbackFixture) seriesBook(t *testing.T) *database.Book {
	t.Helper()
	author, err := f.store.CreateAuthor("Mara Quill")
	require.NoError(t, err)
	series, err := f.store.CreateSeries("Night Shelf Series", &author.ID)
	require.NoError(t, err)
	return f.book(t, "Paper Garden", func(b *database.Book) {
		b.AuthorID, b.SeriesID, b.Duration = &author.ID, &series.ID, new(19000)
		b.FilePath = "/lib/Mara Quill/05 Paper Garden/05 Paper Garden.m4b"
	})
}

func lanternVolumes(asks *askLog) func(string) []metadata.BookMetadata {
	return func(q string) []metadata.BookMetadata {
		asks.add("Audible:" + q)
		if q != "Night Shelf" {
			return nil
		}
		vol := func(pos, sec int, author string) metadata.BookMetadata {
			return metadata.BookMetadata{Title: "The Lantern", Author: author, Narrator: "N. Reader", Series: "Night Shelf",
				SeriesPosition: strconv.Itoa(pos), DurationSec: sec, ASIN: "B0LANTERN" + strconv.Itoa(pos)}
		}
		wrongAuthor := vol(5, 19000, "Someone Else")
		wrongAuthor.ASIN = "B0LANTERNX"
		return []metadata.BookMetadata{vol(1, 19000, "Mara Quill"), vol(4, 25000, "Mara Quill"), vol(5, 19019, "Mara Quill"), wrongAuthor}
	}
}

// A volume no name of its own finds is asked by its series last, and only the
// answer with its number, author and length is kept, as a review-only one.
func TestLadder_SeriesRungKeepsOnlyTheVolume(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, nil)
	f.audible.answer = lanternVolumes(asks)
	b := f.seriesBook(t)

	r := f.fetchOnce(context.Background(), t, b.ID)
	require.NotEqual(t, "error", r.Status, r.Error)
	asked := asks.titlesOf("Audible")
	assert.Equal(t, "Night Shelf", asked[len(asked)-1], "asked last: %v", asked)

	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	cands := candidatesOf(t, entry)
	require.Len(t, cands, 1)
	assert.Equal(t, "B0LANTERN5", cands[0].ASIN)
	assert.Equal(t, metafetch.SearchQuerySourceSeriesVolume, cands[0].SearchQuerySource)
	assert.True(t, f.mfs.CachedQueryMatchesIdentity(entry, b, []string{"Mara Quill"}, "Paper Garden"), "the row stays the primary question's")
}

// The wrong length is not the volume, whatever its number says.
func TestLadder_SeriesRungRefusesAnotherLength(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, nil)
	f.audible.answer = lanternVolumes(asks)
	b := f.seriesBook(t)
	b.Duration = new(21000)
	_, err := f.store.UpdateBook(b.ID, b)
	require.NoError(t, err)

	f.fetchOnce(context.Background(), t, b.ID)
	assert.Contains(t, asks.titlesOf("Audible"), "Night Shelf")
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	assert.Empty(t, candidatesOf(t, entry))
}

// A row that found nothing before the series rung existed is selected again,
// asked only the series, and then left alone.
func TestLadder_SeriesRungReasksAnOldEmptyRow(t *testing.T) {
	f := newFallbackFixture(t, 800)
	asks := recordAsks(f, nil)
	b := f.seriesBook(t)
	f.fetchOnce(context.Background(), t, b.ID)
	selected := func() []string {
		sel, err := unfetchedCandidateBookIDs(context.Background(), f.store, f.mfs, metabatch.NewFolderMemo(f.store), nil, 800)
		require.NoError(t, err)
		return sel.IDs
	}
	require.NotContains(t, selected(), b.ID, "fixture: a fully asked row waits")

	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	require.True(t, hasRungStamp(entry, metafetch.SearchQuerySourceSeriesVolume))
	delete(entry.RungAttempts, metafetch.RungKey(metafetch.SearchQuerySourceSeriesVolume, "Night Shelf"))
	require.NoError(t, f.store.PutMetadataCache(entry))
	assert.Contains(t, selected(), b.ID)

	before := len(asks.all())
	f.audible.answer = lanternVolumes(asks)
	f.fetchOnce(context.Background(), t, b.ID)
	for _, a := range asks.all()[before:] {
		assert.Equal(t, "Audible:Night Shelf", a)
	}
	entry, err = f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	assert.Len(t, candidatesOf(t, entry), 1)
	assert.NotContains(t, selected(), b.ID)
}

// A file loose in the series folder: the folder rung asks the same words and
// scores every volume on its title. The series rung still marks the right one.
func TestLadder_SeriesRungAfterTheFolderAskedTheSeries(t *testing.T) {
	f := newFallbackFixture(t, 800)
	f.audible.answer = lanternVolumes(recordAsks(f, nil))
	b := f.seriesBook(t)
	b.FilePath = "/lib/Mara Quill/Night Shelf/05 Paper Garden.m4b"
	_, err := f.store.UpdateBook(b.ID, b)
	require.NoError(t, err)

	f.fetchOnce(context.Background(), t, b.ID)
	entry, err := f.store.GetMetadataCache(b.ID)
	require.NoError(t, err)
	cands := candidatesOf(t, entry)
	require.NotEmpty(t, cands)
	assert.Equal(t, "B0LANTERN5", cands[0].ASIN)
	for _, c := range cands {
		assert.Equal(t, c.ASIN == "B0LANTERN5", c.SearchQuerySource == metafetch.SearchQuerySourceSeriesVolume, c.ASIN)
	}
}

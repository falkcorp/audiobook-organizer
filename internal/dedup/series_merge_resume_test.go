// file: internal/dedup/series_merge_resume_test.go
// version: 1.0.0
// guid: 5f0e2a71-8c3d-4b6e-a9f4-1d7b3c5e8a20
// last-edited: 2026-12-08

package dedup

import (
	"context"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// cancelAfter reports cancellation from its n+1th IsCanceled check on, which
// stops MergeSeries at the top of a later series as a process kill there would.
type cancelAfter struct{ n int }

func (c *cancelAfter) UpdateProgress(int, int, string) error { return nil }
func (c *cancelAfter) Log(string, string, *string) error     { return nil }
func (c *cancelAfter) IsCanceled() bool {
	c.n--
	return c.n < 0
}

// A dedup.series-merge interrupted after it deleted a merged series and before
// it linked the authors used to lose those authors for good: the re-run read
// them from series rows that no longer existed. It also journaled a second
// series_delete row (with no name) for the series already deleted and a rename
// row that renamed nothing. With the authors carried by the checkpoint and the
// steps replay-safe, the re-run links every author and journals nothing twice.
func TestMergeSeries_ReRunAfterInterruptKeepsAuthorsAndLedger(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(filepath.Join(t.TempDir(), "db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	var authors []int
	for _, n := range []string{"Keep Author", "Second Author", "Third Author"} {
		a, err := store.CreateAuthor(n)
		require.NoError(t, err)
		authors = append(authors, a.ID)
	}
	keep, err := store.CreateSeries("Kept", &authors[0])
	require.NoError(t, err)
	m1, err := store.CreateSeries("Merged One", &authors[1])
	require.NoError(t, err)
	m2, err := store.CreateSeries("Merged Two", &authors[2])
	require.NoError(t, err)
	var bookIDs []string
	for i, sid := range []int{keep.ID, m1.ID, m2.ID} {
		sid := sid
		b, err := store.CreateBook(&database.Book{
			Title:    "Book " + string(rune('A'+i)),
			FilePath: filepath.Join(t.TempDir(), "b.m4b"),
			SeriesID: &sid,
		})
		require.NoError(t, err)
		bookIDs = append(bookIDs, b.ID)
	}

	const opID = "01JSERIESMERGERESUME00000"
	var saved []int
	opts := MergeSeriesOptions{AuthorsCollected: func(ids []int) error { saved = ids; return nil }}

	// Attempt 1: renames the kept series, merges m1 (deleting it), and is
	// stopped before m2 and before the author links.
	res, err := MergeSeries(context.Background(), store, opID, keep.ID, []int{m1.ID, m2.ID}, "New Name", &cancelAfter{n: 1}, opts)
	require.Error(t, err)
	require.Equal(t, 1, res.MergedCount)
	gone, err := store.GetSeriesByID(m1.ID)
	require.NoError(t, err)
	require.Nil(t, gone, "attempt 1 deleted the first merged series")
	slices.Sort(authors)
	require.Equal(t, authors, saved, "every author is handed out before the first write")

	// Attempt 2: the resume, carrying attempt 1's authors.
	opts.PriorAuthorIDs = saved
	res, err = MergeSeries(context.Background(), store, opID, keep.ID, []int{m1.ID, m2.ID}, "New Name", nil, opts)
	require.NoError(t, err)
	require.Empty(t, res.Errors)
	require.Equal(t, 2, res.MergedCount)

	for _, id := range bookIDs {
		bas, err := store.GetBookAuthors(id)
		require.NoError(t, err)
		var got []int
		for _, ba := range bas {
			got = append(got, ba.AuthorID)
		}
		slices.Sort(got)
		require.Equal(t, authors, got, "book %s must carry every author of the merged series", id)
	}

	changes, err := store.GetOperationChanges(opID)
	require.NoError(t, err)
	deletes, renames := map[string]int{}, 0
	for _, c := range changes {
		switch c.ChangeType {
		case "series_delete":
			deletes[c.OldValue]++
		case "series_rename":
			renames++
		}
	}
	require.Equal(t, 1, renames, "the rename is journaled once, not again as New Name -> New Name")
	require.Len(t, deletes, 2, "one series_delete row per merged series: %v", deletes)
	for v, n := range deletes {
		require.Equal(t, 1, n, "series_delete %q journaled %d times", v, n)
		require.NotRegexp(t, `:$`, v, "a series_delete row must name the series")
	}
}

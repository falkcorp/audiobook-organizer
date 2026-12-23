// file: internal/audiobooks/quarantine_fallback_test.go
// guid: 6c1f4a2e-93b7-4d58-a0e6-2b8d51c7f349

package audiobooks

import (
	"context"
	"fmt"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/searchcache"
	"github.com/stretchr/testify/require"
)

// ExcludeQuarantined must hold on the paths that cannot push it down to the
// store: a store without the filtered-summary capability, and search hits. A
// request carrying ONLY that predicate used to skip the post-filter, so those
// paths served quarantined books (the list handler then dropped them after
// pagination, leaving a short page) and counted them.

// seedQuarantineBooks creates eight books titled "honour N"; every second one
// is quarantined. It returns the IDs of the ones that are not, and all IDs.
func seedQuarantineBooks(t *testing.T, ps *database.PebbleStore) (visible, all []string) {
	t.Helper()
	at := time.Date(2026, 1, 2, 3, 4, 5, 0, time.UTC)
	for i := range 8 {
		book := &database.Book{
			Title:    fmt.Sprintf("honour %d", i),
			FilePath: fmt.Sprintf("/tmp/quarantine-fallback/%d.m4b", i),
		}
		if i%2 == 0 {
			book.QuarantinedAt = &at
		}
		created, err := ps.CreateBook(book)
		require.NoError(t, err)
		all = append(all, created.ID)
		if i%2 != 0 {
			visible = append(visible, created.ID)
		}
	}
	return visible, all
}

func quarantineStore(t *testing.T) *database.PebbleStore {
	t.Helper()
	ps, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ps.Close() })
	ps.WaitForWarmup()
	return ps
}

// requirePages reads visible's size in pages of two and requires every page to
// be full, together holding exactly the visible books, with total matching.
func requirePages(t *testing.T, svc *AudiobookService, search string, visible []string) {
	t.Helper()
	var got []string
	for offset := 0; offset < len(visible); offset += 2 {
		books, total, _, err := svc.GetAudiobooksPage(context.Background(), 2, offset, search, nil, nil,
			ListFilters{ExcludeQuarantined: true})
		require.NoError(t, err)
		require.Len(t, books, 2, "offset %d returned a short page", offset)
		require.Equal(t, len(visible), total, "offset %d: total must not count quarantined books", offset)
		got = append(got, pdGotIDs(books)...)
	}
	require.ElementsMatch(t, visible, got)
}

func TestExcludeQuarantinedOnTheNonPushdownFallback(t *testing.T) {
	ps := quarantineStore(t)
	visible, _ := seedQuarantineBooks(t, ps)
	svc := NewAudiobookService(&nonConformingStore{Store: ps})

	requirePages(t, svc, "", visible)

	n, err := svc.CountAudiobooksFiltered(context.Background(), ListFilters{ExcludeQuarantined: true})
	require.NoError(t, err)
	require.Equal(t, len(visible), n, "the count path must apply the same predicate")
}

func TestExcludeQuarantinedOnSearchWithNoOtherFilter(t *testing.T) {
	t.Run("substring fallback", func(t *testing.T) {
		ps := quarantineStore(t)
		visible, _ := seedQuarantineBooks(t, ps)
		requirePages(t, NewAudiobookService(ps), "honour", visible)
	})

	for _, cached := range []bool{false, true} {
		t.Run(fmt.Sprintf("index, result cache %v", cached), func(t *testing.T) {
			ps := quarantineStore(t)
			visible, all := seedQuarantineBooks(t, ps)
			svc := NewAudiobookService(ps)
			// The test index files every doc under author "kyle".
			svc.SetSearchIndex(completedIndex(t, buildSearchTestIndex(t, all...)))
			if cached {
				svc.SetSearchResultCache(searchcache.New(searchcache.NewChangeLog(16), searchcache.Config{}))
			}
			requirePages(t, svc, "author:kyle", visible)
		})
	}
}

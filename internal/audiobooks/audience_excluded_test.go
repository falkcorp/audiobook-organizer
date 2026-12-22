// file: internal/audiobooks/audience_excluded_test.go
// guid: 8a7a9a1a-2503-4b95-801b-9395088a6896

package audiobooks

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

// TestExcludedNarrowsAuthorAndSeriesCounts: an author or series whose every
// book is out of view disappears for that audience, one with some visible
// books keeps only those in its count, and the owner's list is untouched.
func TestExcludedNarrowsAuthorAndSeriesCounts(t *testing.T) {
	ps, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = ps.Close() })
	ps.WaitForWarmup()

	secret, err := ps.CreateAuthor("Secret Author")
	require.NoError(t, err)
	mixed, err := ps.CreateAuthor("Mixed Author")
	require.NoError(t, err)
	hiddenSeries, err := ps.CreateSeries("Hidden Saga", &secret.ID)
	require.NoError(t, err)
	mixedSeries, err := ps.CreateSeries("Mixed Saga", &mixed.ID)
	require.NoError(t, err)

	primary, yes := true, true
	add := func(title string, author int, series int, hidden, explicit bool) {
		b := &database.Book{Title: title, IsPrimaryVersion: &primary, AuthorID: &author, SeriesID: &series, HiddenFromOthers: hidden}
		if explicit {
			b.Explicit = &yes
		}
		created, err := ps.CreateBook(b)
		require.NoError(t, err)
		require.NoError(t, ps.SetBookAuthors(created.ID, []database.BookAuthor{{BookID: created.ID, AuthorID: author}}))
	}
	add("Hidden 1", secret.ID, hiddenSeries.ID, true, false)
	add("Hidden 2", secret.ID, hiddenSeries.ID, true, false)
	add("Plain", mixed.ID, mixedSeries.ID, false, false)
	add("Spicy", mixed.ID, mixedSeries.ID, false, true)

	svc := NewAuthorSeriesService(ps)
	authors, err := svc.ListAuthorsWithCounts()
	require.NoError(t, err)
	series, err := svc.ListSeriesWithCounts()
	require.NoError(t, err)

	authorCounts := func(r *AuthorWithCountListResponse) map[string]int {
		m := map[string]int{}
		for _, a := range r.Items {
			m[a.Name] = a.BookCount
		}
		return m
	}
	seriesCounts := func(r *SeriesWithCountsResponse) map[string]int {
		m := map[string]int{}
		for _, s := range r.Items {
			m[s.Name] = s.BookCount
		}
		return m
	}

	everything, err := ExcludedFrom(ps, audience.Everything)
	require.NoError(t, err)
	require.Equal(t, authorCounts(authors), authorCounts(everything.NarrowAuthors(authors)))

	explicitEx, err := ExcludedFrom(ps, audience.Explicit)
	require.NoError(t, err)
	require.Len(t, explicitEx.Books, 2)
	require.Equal(t, map[string]int{"Mixed Author": 2}, authorCounts(explicitEx.NarrowAuthors(authors)))
	require.Equal(t, map[string]int{"Mixed Saga": 2}, seriesCounts(explicitEx.NarrowSeries(series)))

	clean, err := ExcludedFrom(ps, audience.Clean)
	require.NoError(t, err)
	require.Len(t, clean.Books, 3)
	require.Equal(t, map[string]int{"Mixed Author": 1}, authorCounts(clean.NarrowAuthors(authors)))
	require.Equal(t, map[string]int{"Mixed Saga": 1}, seriesCounts(clean.NarrowSeries(series)))
	require.Len(t, authors.Items, 2, "the owner's list is not modified")
}

func TestSubtractCountsDropsEmptiedValues(t *testing.T) {
	got := subtractCounts(map[string]int{"fantasy": 3, "erotica": 2, "horror": 1}, map[string]int{"fantasy": 1, "erotica": 2})
	require.Equal(t, map[string]int{"fantasy": 2, "horror": 1}, got)
}

// The list endpoint's summary path rebuilds books from summaries; the audience
// fields must survive it.
func TestBookSummaryToBook_KeepsAudienceFields(t *testing.T) {
	yes := true
	b := bookSummaryToBook(database.BookSummary{ID: "b", Explicit: &yes, ExplicitSetBy: "owner", HiddenFromOthers: true, SharedWith: []string{"u1"}})
	require.True(t, *b.Explicit)
	require.Equal(t, "owner", b.ExplicitSetBy)
	require.True(t, b.HiddenFromOthers)
	require.Equal(t, []string{"u1"}, b.SharedWith)
}

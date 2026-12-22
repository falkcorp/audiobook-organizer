// file: internal/server/handlers/duplicates/audience_test.go
// guid: 6a708c39-eaf5-4833-a588-a7dfcf1e000e

package duplicates

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
)

func TestDuplicateNames_LeaveOutHiddenBooks(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	store.WaitForWarmup()
	author := func(name string) database.Author {
		a, err := store.CreateAuthor(name)
		require.NoError(t, err)
		return *a
	}
	series := func(name string) database.Series {
		s, err := store.CreateSeries(name, nil)
		require.NoError(t, err)
		return *s
	}
	a1, a2, a3 := author("Open Author"), author("Open Auther"), author("Secret Author")
	s1, s2, s3 := series("Open Series"), series("Open Serie"), series("Secret Series")
	for _, b := range []database.Book{
		{ID: "b1", AuthorID: &a1.ID, SeriesID: &s1.ID},
		{ID: "b2", AuthorID: &a2.ID, SeriesID: &s2.ID},
		{ID: "b3", AuthorID: &a2.ID, SeriesID: &s2.ID, HiddenFromOthers: true},
		{ID: "b4", AuthorID: &a3.ID, SeriesID: &s3.ID, HiddenFromOthers: true},
	} {
		b.Title, b.FilePath = b.ID, "/lib/"+b.ID
		_, err := store.CreateBook(&b)
		require.NoError(t, err)
	}
	h := &Handler{store: store}
	ctx := func(a audience.Audience) *gin.Context {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		req := httptest.NewRequest(http.MethodGet, "/x", nil)
		c.Request = req.WithContext(audience.WithResolver(req.Context(), func() audience.Audience { return a }))
		return c
	}

	authors := gin.H{"count": 2, "groups": []dedup.AuthorDedupGroup{
		{Canonical: a1, Variants: []database.Author{a2, a3}, BookCount: 4, SuggestedName: "Secret Author"},
		{Canonical: a1, Variants: []database.Author{a3}, BookCount: 2},
	}}
	got, err := h.visibleAuthorGroups(ctx(audience.Clean), authors)
	require.NoError(t, err)
	require.Equal(t, 1, got["count"])
	require.Equal(t, []dedup.AuthorDedupGroup{{Canonical: a1, Variants: []database.Author{a2}, BookCount: 2}}, got["groups"])
	same, err := h.visibleAuthorGroups(ctx(audience.Everything), authors)
	require.NoError(t, err)
	require.Equal(t, authors, same)
	require.Len(t, authors["groups"].([]dedup.AuthorDedupGroup)[0].Variants, 2, "the cached scan is not changed")

	with := func(s database.Series, ids ...string) dedup.SeriesWithBooks {
		out := dedup.SeriesWithBooks{Series: s}
		for _, id := range ids {
			out.Books = append(out.Books, dedup.SeriesBookSummary{ID: id, Title: id})
		}
		return out
	}
	groups := gin.H{"count": 2, "total_series": 3, "groups": []dedup.SeriesDupGroup{
		{Name: "Secret Series", Count: 3, Series: []dedup.SeriesWithBooks{with(s3, "b4"), with(s1, "b1"), with(s2, "b2", "b3")}},
		{Name: "Secret Series", Count: 2, Series: []dedup.SeriesWithBooks{with(s3, "b4"), with(s1, "b1")}},
	}}
	got, err = h.visibleSeriesGroups(ctx(audience.Clean), groups)
	require.NoError(t, err)
	require.Equal(t, 1, got["count"])
	require.Equal(t, []dedup.SeriesDupGroup{
		{Name: "Open Series", Count: 2, Series: []dedup.SeriesWithBooks{with(s1, "b1"), with(s2, "b2")}},
	}, got["groups"])
}

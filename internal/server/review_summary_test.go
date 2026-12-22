// file: internal/server/review_summary_test.go
// guid: 78bdbd8a-2ad2-41ec-b16f-1f7603e9ef98

package server

import (
	"context"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	reviewhandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/review"
)

func TestReviewSummary_Authors(t *testing.T) {
	s := &Server{dedupCache: cache.New[gin.H]("dedup", time.Hour)}
	got := s.countQueueAuthors(context.Background())
	require.Equal(t, reviewhandler.SectionUnavailable, got.State)
	require.Equal(t, "needs_scan", got.Reason.Code)

	v := []database.Author{{ID: 2, Name: "J R R Tolkien"}}
	s.dedupCache.Set("author-duplicates", gin.H{"groups": []dedup.AuthorDedupGroup{
		{Variants: v},
		{Variants: v, IsProductionCompany: true},
		{Variants: v, SplitNames: []string{"A", "B"}},
		{},
	}})
	s.dedupCache.Set("series-duplicates", gin.H{"groups": []dedup.SeriesDupGroup{
		{Name: "Dune", Series: make([]dedup.SeriesWithBooks, 2)},
		{Name: "Alone", Series: make([]dedup.SeriesWithBooks, 1)},
	}})
	got = s.countQueueAuthors(context.Background())
	require.Equal(t, 2, got.Actionable, "one mergeable author group and one series group")
}

func TestReviewSummary_DupesNeedTheSetting(t *testing.T) {
	s := &Server{}
	got := s.countQueueDupes(context.Background())
	require.Equal(t, "dupes_section_off", got.Reason.Code)
	s.SetQueueDupes(func() bool { return true })
	got = s.countQueueDupes(context.Background())
	require.Equal(t, "not_configured", got.Reason.Code, "on, but there is no pair store")
}

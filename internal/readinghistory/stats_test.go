// file: internal/readinghistory/stats_test.go
// guid: 0c0a7a0b-0a52-4f0c-8b1e-7d8b1c1c9e52

package readinghistory

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSummarize(t *testing.T) {
	ny, err := time.LoadLocation("America/New_York")
	require.NoError(t, err)
	hour := 3600
	at := func(y int, m time.Month, d int) *time.Time {
		v := time.Date(y, m, d, 3, 0, 0, 0, time.UTC)
		return &v
	}
	res := &Result{Undated: 1, MissingBooks: 2, Unreadable: 3, Rows: []Row{
		// 3 AM UTC on Jan 1 is still December in New York.
		{Title: "A", Status: "finished", FinishedAt: at(2026, 1, 1), LastActivityAt: at(2026, 1, 1), DurationSeconds: &hour,
			Authors: []string{"Ann Author", "ann author"}, Narrators: []string{"Ned"}, Series: "Saga", ProgressPct: 100},
		{Title: "B", Status: "finished", FinishedAt: at(2026, 3, 9), LastActivityAt: at(2026, 3, 9), DurationSeconds: &hour,
			Authors: []string{"ANN AUTHOR"}, Series: "Saga", ProgressPct: 40},
		{Title: "C", Status: "finished", Source: SourceElsewhere, Authors: []string{"Bob"}},
		{Title: "D", Status: "in_progress", LastActivityAt: at(2026, 4, 1), DurationSeconds: &hour, ProgressPct: 50, Authors: []string{"Bob"}},
		{Title: "E", Status: "abandoned", LastActivityAt: at(2025, 4, 1), DurationSeconds: &hour, ProgressPct: 250},
	}}
	got := Summarize(res, ny)
	require.Equal(t, []int{3, 1, 1, 1, 1}, []int{got.Finished, got.InProgress, got.Abandoned, got.FinishedElsewhere, got.UnknownLength})
	require.EqualValues(t, 3600+3600+1800+3600, got.HeardSeconds)
	require.Equal(t, []Count{{"2025-12", 1}, {"2026-01", 0}, {"2026-02", 0}, {"2026-03", 1}}, got.ByMonth)
	require.Equal(t, []Count{{"2025", 1}, {"2026", 1}}, got.ByYear)
	require.Equal(t, []Count{{"Ann Author", 2}, {"Bob", 1}}, got.TopAuthors)
	require.Equal(t, []Count{{"Saga", 2}}, got.TopSeries)
	require.Len(t, got.Recent, 4)
	require.Equal(t, "D", got.Recent[0].Title)
	require.Equal(t, []int{1, 2, 3}, []int{got.Undated, got.MissingBooks, got.Unreadable})

	empty := Summarize(&Result{}, time.UTC)
	require.NotNil(t, empty.ByMonth)
	require.NotNil(t, empty.TopAuthors)
	require.NotNil(t, empty.Recent)
}

// One wrong date does not fill in every month since.
func TestSummarize_AbsurdDate(t *testing.T) {
	old, now := time.Date(1, 1, 1, 0, 0, 0, 0, time.UTC), time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	got := Summarize(&Result{Rows: []Row{{Status: "finished", FinishedAt: &old}, {Status: "finished", FinishedAt: &now}}}, time.UTC)
	require.Equal(t, []Count{{"0001-01", 1}, {"2026-01", 1}}, got.ByMonth)
}

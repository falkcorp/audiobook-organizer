// file: internal/metafetch/series_question_test.go
// guid: fa68cbb0-2f9e-403b-be3c-b6ccebc34991

package metafetch

import (
	"context"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// seriesTitledSource files every volume of a series under one title, and
// answers a question naming the series, like Audible.
type seriesTitledSource struct {
	mu    sync.Mutex
	asked []string
	fail  bool
}

func (s *seriesTitledSource) Name() string { return "Audible" }

func (s *seriesTitledSource) SearchByTitle(_ context.Context, title string) ([]metadata.BookMetadata, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.asked = append(s.asked, title)
	if s.fail {
		return nil, assert.AnError
	}
	if !strings.EqualFold(title, "Lantern by Night") {
		// Every other question finds only another author's book.
		return []metadata.BookMetadata{{Title: title, Author: "Someone Else", ASIN: "B0OTHER001", CoverURL: "c"}}, nil
	}
	var out []metadata.BookMetadata
	for i, sec := range []int{18900, 19000, 18950, 25000, 19080} {
		out = append(out, metadata.BookMetadata{Title: "The Boat", Author: "Ada Penn", Narrator: "Sample Reader",
			Series: "Lantern by Night", SeriesPosition: string(rune('1' + i)), ASIN: "B0VOLUME0" + string(rune('1'+i)),
			DurationSec: sec, CoverURL: "c"})
	}
	return out, nil
}

func (s *seriesTitledSource) SearchByTitleAndAuthor(ctx context.Context, title, _ string) ([]metadata.BookMetadata, error) {
	rs, err := s.SearchByTitle(ctx, title)
	if len(rs) == 1 {
		return nil, err // no other author's book here
	}
	return rs, err
}

func seriesQuestionHarness(t *testing.T, src *seriesTitledSource) *Service {
	t.Helper()
	seriesID, sec := 7, 19099
	book := &database.Book{ID: "b1", Title: "Quiet Predator", SeriesID: &seriesID, Duration: &sec,
		FilePath: "/library/Ada Penn/Lantern by Night Series/05 Quiet Predator.m4b"}
	svc := fanoutHarness(t, book, src)
	svc.db.(*database.MockStore).GetSeriesByIDFunc = func(int) (*database.Series, error) {
		return &database.Series{ID: seriesID, Name: "Lantern by Night Series"}, nil
	}
	return svc
}

func TestSearchDialog_AsksTheSeriesWhenTheTitleFindsNothing(t *testing.T) {
	for _, tc := range []struct{ name, query, series string }{
		{"title found nothing, the book's own series", "Quiet Predator", ""},
		{"title found nothing, the series typed", "Quiet Predator", "Lantern by Night"},
		{"only the series typed", "", "Lantern by Night Series"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &seriesTitledSource{}
			svc := seriesQuestionHarness(t, src)
			resp, err := svc.SearchMetadataForBookWithOptions("b1", tc.query, "Ada Penn", "", tc.series, SearchOptions{SeriesQuestion: true})
			require.NoError(t, err)
			require.Len(t, resp.Results, 5)
			assert.Equal(t, "Lantern by Night", resp.SearchedSeries)
			shown := SortForDisplay(resp.Results)
			assert.Equal(t, "5", shown[0].SeriesPosition, "the file's number and the runtime pick the volume")
			assert.Greater(t, shown[0].RankValue(), shown[1].RankValue())
			assert.InDelta(t, shown[0].Score, RecomposeScore(shown[0].ScoreBreakdown.Steps), 1e-9)
			if tc.query == "" {
				assert.NotContains(t, src.asked, "Quiet Predator", "an emptied title box is not refilled")
			}
		})
	}
}

func TestSearchDialog_NoSeriesQuestion(t *testing.T) {
	for _, tc := range []struct {
		name, query string
		opts        SearchOptions
		fail        bool
	}{
		{"batch search", "Quiet Predator", SearchOptions{}, false},
		{"ASIN typed", "B0TEST0901", SearchOptions{SeriesQuestion: true}, false},
		{"provider down", "Quiet Predator", SearchOptions{SeriesQuestion: true}, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := &seriesTitledSource{fail: tc.fail}
			resp, err := seriesQuestionHarness(t, src).SearchMetadataForBookWithOptions("b1", tc.query, "Ada Penn", "", "", tc.opts)
			require.NoError(t, err)
			assert.Empty(t, resp.Results)
			assert.Empty(t, resp.SearchedSeries)
			assert.NotContains(t, src.asked, "Lantern by Night")
		})
	}
}

func TestSeriesVolume(t *testing.T) {
	seq := 3
	for _, tc := range []struct {
		title, path string
		seq         *int
		want        string
	}{
		{"Quiet Predator", "/l/05 Quiet Predator.m4b", nil, "5"},
		{"Quiet Predator", "/l/Lantern Book 5 - Quiet Predator", nil, "5"},
		{"Quiet Predator", "/l/05 Quiet Predator.m4b", &seq, "3"},
		{"Quiet Predator", "/l/Quiet Predator 05.m4b", nil, ""},
		{"Quiet Predator", "/l/2015 Quiet Predator.m4b", nil, ""},
		{"", "/l/05.m4b", nil, ""},
	} {
		assert.Equal(t, tc.want, SeriesVolume(&database.Book{Title: tc.title, FilePath: tc.path, SeriesSequence: tc.seq}), tc.path)
	}
}

func TestIsSeriesVolume(t *testing.T) {
	opts := SearchOptions{InSeries: "Night Shelf", InSeriesVolume: "5"}
	for name, c := range map[string]struct {
		edit func(*metadata.BookMetadata)
		lang string
		want bool
	}{
		"the volume":               {want: true},
		"same language":            {lang: "eng", want: true},
		"another language":         {lang: "de"},
		"another number":           {edit: func(r *metadata.BookMetadata) { r.SeriesPosition = "4" }},
		"no number":                {edit: func(r *metadata.BookMetadata) { r.SeriesPosition = "" }},
		"another series":           {edit: func(r *metadata.BookMetadata) { r.Series = "Day Shelf" }},
		"another author":           {edit: func(r *metadata.BookMetadata) { r.Author = "Tom Hale" }},
		"1.3% longer":              {edit: func(r *metadata.BookMetadata) { r.DurationSec = 20260 }},
		"no length":                {edit: func(r *metadata.BookMetadata) { r.DurationSec = 0 }},
		"no language on the match": {lang: "de", edit: func(r *metadata.BookMetadata) { r.Language = "" }, want: true},
	} {
		r := metadata.BookMetadata{Title: "The Lantern", Author: "Mara Quill", Series: "Night Shelf", SeriesPosition: "5",
			DurationSec: 20100, Language: "english"}
		if c.edit != nil {
			c.edit(&r)
		}
		if got := isSeriesVolume(r, opts, "Mara Quill", c.lang, localRuntime{Sec: 20000}); got != c.want {
			t.Errorf("%s: %v, want %v", name, got, c.want)
		}
	}
}

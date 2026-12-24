// file: internal/metabatch/series_rung_test.go
// guid: d6eb2596-016f-4c86-8442-773eb7ffcf14

package metabatch

import (
	"errors"
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

type seriesRungStore struct {
	fakeBookFiles
	name string
	err  error
}

func (s seriesRungStore) GetSeriesByID(id int) (*database.Series, error) {
	if s.err != nil {
		return nil, s.err
	}
	return &database.Series{ID: id, Name: s.name}, nil
}

func TestWithSeriesRung(t *testing.T) {
	const author = "Mara Quill"
	base := func() *database.Book {
		return &database.Book{ID: "b1", Title: "Paper Garden", SeriesID: new(7), Duration: new(19000),
			FilePath: "/lib/Mara Quill/Night Shelf/05 Paper Garden.m4b"}
	}
	for _, c := range []struct {
		name, series, author string
		edit                 func(*database.Book)
		err                  error
		volume               string // "" = no rung
	}{
		{name: "the number in the file name", volume: "5"},
		{name: "the stored number", volume: "3", edit: func(b *database.Book) { b.SeriesSequence = new(3) }},
		{name: "a title with another number", edit: func(b *database.Book) { b.Title, b.SeriesSequence = "Night Shelf: Volume 13", new(4) }},
		{name: "a title with the same number", volume: "4", edit: func(b *database.Book) { b.Title, b.SeriesSequence = "Night Shelf: Volume 4", new(4) }},
		{name: "no series", edit: func(b *database.Book) { b.SeriesID = nil }},
		{name: "no number", edit: func(b *database.Book) { b.FilePath = "/lib/Mara Quill/Paper Garden.m4b" }},
		{name: "no length", edit: func(b *database.Book) { b.Duration = nil }},
		{name: "a piece of a book", edit: func(b *database.Book) { b.Duration = new(1800) }},
		{name: "no author", author: "-"},
		{name: "a credit as the series", series: "read by Tom Hale"},
		{name: "the author as the series", series: "Mara Quill"},
		{name: "a name already asked as a title", series: "Paper Garden Series", volume: "5"},
		{name: "an unreadable series", err: errors.New("boom")},
	} {
		t.Run(c.name, func(t *testing.T) {
			book, series, who := base(), "Night Shelf Series", author
			if c.edit != nil {
				c.edit(book)
			}
			if c.series != "" {
				series = c.series
			}
			if c.author != "" {
				who = ""
			}
			in := SearchLadder{Rungs: []SearchRung{{Title: "Paper Garden", Source: SearchQuerySourceTitle}}}
			got := WithSeriesRung(seriesRungStore{name: series, err: c.err}, book, who, in)
			want := in.Rungs
			if c.volume != "" {
				want = append(slices.Clone(want), SearchRung{Title: metafetch.SeriesQuestionName(series), Source: metafetch.SearchQuerySourceSeriesVolume, Volume: c.volume})
			}
			if !slices.Equal(got.Rungs, want) {
				t.Fatalf("rungs = %+v, want %+v", got.Rungs, want)
			}
		})
	}
}

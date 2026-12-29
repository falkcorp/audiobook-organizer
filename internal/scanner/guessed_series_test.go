// file: internal/scanner/guessed_series_test.go
// guid: 3335749a-b3a8-4b3c-8e27-a64b3b4d7337

package scanner

import (
	"encoding/json"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

// seriesOf is a book's series name and number, "" and 0 for none.
func (li *layoutImport) seriesOf(b *database.BookCore) (string, int) {
	li.t.Helper()
	pos := 0
	if b.SeriesSequence != nil {
		pos = *b.SeriesSequence
	}
	if b.SeriesID == nil {
		return "", pos
	}
	s, err := li.store.GetSeriesByID(*b.SeriesID)
	require.NoError(li.t, err)
	return s.Name, pos
}

// TestImportSeriesOfASingleFile: tags without a series give none that is only
// the book's own name (issue #6018: 105 of 154 new books had one).
func TestImportSeriesOfASingleFile(t *testing.T) {
	for _, c := range []struct {
		name, path, title, album string
		wantTitle, series        string
		number                   int
	}{
		{name: "album is the title", path: "Mara Quill/Night Falls/a.mp3", title: "Night Falls", album: "Night Falls", wantTitle: "Night Falls"},
		{name: "album is unabridged", path: "Mara Quill/Night Falls/a.mp3", title: "Night Falls", album: "Night Falls (Unabridged)", wantTitle: "Night Falls"},
		{name: "title is unabridged", path: "Mara Quill/Night Falls/a.mp3", title: "Night Falls (Unabridged)", album: "Night Falls", wantTitle: "Night Falls (Unabridged)"},
		{name: "tagline behind the title", path: "Mara Quill/x/a.mp3", title: "Night Falls: A LitRPG Adventure", album: "Night Falls: A LitRPG Adventure", wantTitle: "Night Falls: A LitRPG Adventure"},
		{name: "album is a series and number", path: "Mara Quill/x/a.mp3", title: "Night Falls", album: "Long Road 3", wantTitle: "Night Falls", series: "Long Road", number: 3},
		{name: "title is a series and number", path: "Mara Quill/x/a.mp3", title: "Long Road 3", album: "Long Road 3", wantTitle: "Long Road 3", series: "Long Road", number: 3},
		{name: "a large number is the title's", path: "Mara Quill/x/a.mp3", title: "Fahrenheit 451", album: "Fahrenheit 451", wantTitle: "Fahrenheit 451"},
		{name: "numbered folder", path: "Mara Quill/Long Road/24 - Night Falls/a.mp3", album: "Road 24", wantTitle: "Night Falls", series: "Long Road", number: 24},
		{name: "numbered folder below author and series", path: "Mara Quill - Long Road/Audiobooks/07.5 Night Falls/a.mp3", title: "Night Falls", album: "Night Falls", wantTitle: "Night Falls", series: "Long Road", number: 7},
		{name: "numbered folder in the author's", path: "Mara Quill/24 - Night Falls/a.mp3", title: "Night Falls", album: "Night Falls", wantTitle: "Night Falls"},
		{name: "folder above is no known author", path: "Fantasy/Long Road/24 - Night Falls/a.mp3", title: "Night Falls", album: "Night Falls", wantTitle: "Night Falls"},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(layoutFile{path: c.path, title: c.title, artist: "Mara Quill", album: c.album, sec: 9 * 3600})
			li.scan(perFolder)
			all, err := li.store.GetAllBooksCore(0, 0)
			require.NoError(t, err)
			require.Len(t, all, 1)
			require.Equal(t, c.wantTitle, all[0].Title)
			series, number := li.seriesOf(&all[0])
			require.Equal(t, c.series, series)
			require.Equal(t, c.number, number)
		})
	}
}

// A book already in the library keeps its series, or its having none, whatever
// the guess or the folder would say now.
func TestRescanKeepsTheSeriesOfAStoredBook(t *testing.T) {
	five := 5
	for _, path := range []string{"Mara Quill/Night Falls/a.mp3", "Mara Quill/Long Road/24 - Night Falls/a.mp3"} {
		for _, chosen := range []string{"Chosen Series", ""} {
			t.Run(path+"/"+chosen, func(t *testing.T) {
				li := newLayoutImport(t)
				file := layoutFile{path: path, title: "Night Falls", artist: "Mara Quill", album: "Night Falls", sec: 9 * 3600}
				li.add(file)
				li.scan(false)
				all, err := li.store.GetAllBooksCore(0, 0)
				require.NoError(t, err)
				require.Len(t, all, 1)
				var id, wantNumber *int
				if chosen != "" {
					own, err := li.store.CreateSeries(chosen, nil)
					require.NoError(t, err)
					id, wantNumber = &own.ID, &five
				}
				_, err = li.store.ModifyBook(all[0].ID, func(b *database.Book) error {
					b.SeriesID, b.SeriesSequence = id, wantNumber
					return nil
				})
				require.NoError(t, err)

				// The scan must take the file for changed, or it proves nothing.
				file.size = layoutFileSize + 1
				li.add(file)
				li.scan(false)

				all, err = li.store.GetAllBooksCore(0, 0)
				require.NoError(t, err)
				require.Len(t, all, 1)
				require.Equal(t, id, all[0].SeriesID)
				require.Equal(t, wantNumber, all[0].SeriesSequence)
			})
		}
	}
}

// Answers stored before the reply decoder dropped them are cleaned when read.
func TestDecodeParsedMetadata_DropsNoAnswers(t *testing.T) {
	md, err := decodeParsedMetadata(json.RawMessage(`{"title":"Unknown","author":"Mara Quill","narrator":"Not specified","publisher":"n/a","series":"unknown"}`))
	require.NoError(t, err)
	require.Equal(t, "Unknown", md.Title)
	require.Equal(t, "Mara Quill", md.Author)
	require.Empty(t, md.Narrator+md.Publisher+md.Series)
}

// file: internal/scanner/numbered_folder_title_test.go
// guid: 9630de0f-3618-404c-8e4c-be55eaa75462

package scanner

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestNumberedFolder_TitledByName scans folders whose name puts a number or the
// author in front of the title, with real tags (issue 5995).
func TestNumberedFolder_TitledByName(t *testing.T) {
	for _, c := range []struct {
		name, folder, album, title, series string
		sequence                           int
	}{
		{"number", "23 - The Example", "The Example", "The Example", "", 0},
		{"number and a person-shaped name", "23 - Night Falls", "Night Falls", "Night Falls", "", 0},
		{"name only", "The Example", "The Example", "The Example", "", 0},
		{"author last-first", "Writer, Ann - SHORT 01 - The Example", "Long Series 01 - The Example", "The Example", "Long Series", 1},
		{"author and a person-shaped name", "Writer, Ann - SHORT 01 - Night Falls", "Long Series 01 - Night Falls", "Night Falls", "Long Series", 1},
		{"number below author and series", "Ann Writer/Long Series/24 - Night Falls", "Series 24", "Night Falls", "Long Series", 24},
		{"number below author with series", "Ann Writer - Long Series/Audiobooks/07.5 Night Falls", "Night Falls (Unabridged)", "Night Falls", "Long Series", 7},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			for i := range 4 {
				li.add(layoutFile{path: fmt.Sprintf("%s/%02d.mp3", c.folder, i+1), title: fmt.Sprintf("Scene %c", 'A'+i),
					artist: "Ann Writer", album: c.album, track: strconv.Itoa(i + 1), sec: 3000})
			}
			for range 2 { // a rescan changes nothing
				li.scan(perFolder)
				books, err := li.store.GetAllBooksCore(0, 0)
				require.NoError(t, err)
				require.Len(t, books, 1)
				require.Equal(t, c.title, books[0].Title)
				require.Equal(t, "Ann Writer", li.books()[0].Author)
				series, sequence := "", 0
				if books[0].SeriesID != nil {
					row, err := li.store.GetSeriesByID(*books[0].SeriesID)
					require.NoError(t, err)
					series = row.Name
				}
				if books[0].SeriesSequence != nil {
					sequence = *books[0].SeriesSequence
				}
				require.Equal(t, c.series, series)
				require.Equal(t, c.sequence, sequence)
			}
		})
	}
}

// TestNumberedFolder_FilesWithoutTitleOrAlbum scans the same folder with files
// that carry no title or album tag: the file's number is no series (issue 6068).
func TestNumberedFolder_FilesWithoutTitleOrAlbum(t *testing.T) {
	for _, c := range []struct {
		name, folder, artist, author string
		files                        int
	}{
		{"artist tag", "Eve Pell/The Tidewater Cycle/24 - Glass Harbour", "Eve Pell", "Eve Pell", 3},
		{"no artist tag", "Eve Pell/The Tidewater Cycle/24 - Glass Harbour", "", "Eve Pell", 3},
		{"artist differs from the folder", "Eve Rowan Pell/The Tidewater Cycle/24 - Glass Harbour", "Rowan Pell", "Rowan Pell", 3},
		{"one file", "Eve Rowan Pell/The Tidewater Cycle/24 - Glass Harbour", "Rowan Pell", "Rowan Pell", 1},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			for i := range c.files {
				li.add(layoutFile{path: fmt.Sprintf("%s/%02d.mp3", c.folder, i+1), artist: c.artist, sec: 3000})
			}
			for range 2 {
				li.scan(perFolder)
				books, err := li.store.GetAllBooksCore(0, 0)
				require.NoError(t, err)
				require.Len(t, books, 1)
				require.Equal(t, "Glass Harbour", books[0].Title)
				require.Equal(t, c.author, li.books()[0].Author)
				require.NotNil(t, books[0].SeriesID)
				row, err := li.store.GetSeriesByID(*books[0].SeriesID)
				require.NoError(t, err)
				require.Equal(t, "The Tidewater Cycle", row.Name)
				require.Equal(t, 24, *books[0].SeriesSequence)
			}
		})
	}
}

// TestNumberedAlbum_Series imports books whose album starts with the number:
// each got a series of its own, "Book 12", and 3.5 became 3.
func TestNumberedAlbum_Series(t *testing.T) {
	for _, c := range []struct {
		name, folder, album, title string
		series                     string
		sequence                   int
		raw                        string
	}{
		{"a half number", "Ann Writer - Book 03.5 - Black Tide - Tidewater Pact Series", "Book 03.5 - Black Tide - Tidewater Pact Series", "Black Tide (Unabridged)", "Tidewater Pact", 3, "3.5"},
		{"a whole number", "Ann Writer - Book 12 - Night Falls - Tidewater Pact Series", "Book 12 - Night Falls - Tidewater Pact Series", "Night Falls (Unabridged)", "Tidewater Pact", 12, ""},
		{"the title is the album", "Ann Writer - Book 02 - Glass Harbour - Tidewater Pact Series", "Book 02 - Glass Harbour - Tidewater Pact Series", "Book 02 - Glass Harbour - Tidewater Pact Series", "Tidewater Pact", 2, ""},
		{"a part", "Ann Writer - Book 08 Part 1 - High Water - Tidewater Pact Series", "Book 08 Part 1 - High Water - Tidewater Pact Series", "High Water", "Tidewater Pact", 8, ""},
		{"another number in the title", "Ann Writer - Book 16.5 - Low Water - Tidewater Pact Series", "Book 16.5 - Low Water - The Tidewater Pact Series", "Low Water: The Tidewater Pact, Book 0.5 (Unabridged)", "The Tidewater Pact", 16, "16.5"},
		{"no series named", "Ann Writer - Book 16.2 - The Tidewater Compendium - Volume 03", "Book 16.2 - The Tidewater Compendium - Volume 03", "The Tidewater Compendium", "", 16, "16.2"},
		{"no series named, the title is the album", "Ann Writer - Book 16.2 - The Tidewater Compendium - Volume 03", "Book 16.2 - The Tidewater Compendium - Volume 03", "Book 16.2 - The Tidewater Compendium - Volume 03", "", 16, "16.2"},
		{"no series named and no album", "Ann Writer - Book 16.2 - The Tidewater Compendium - Volume 03", "", "Book 16.2 - The Tidewater Compendium - Volume 03", "", 16, "16.2"},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(layoutFile{path: "Tidewater Pact Series/" + c.folder + " - 2011/" + c.folder + " (Bo Reader).mp3", artist: "Ann Writer", album: c.album, title: c.title, sec: 40000})
			for range 2 {
				li.scan(perFolder)
				books, err := li.store.GetAllBooksCore(0, 0)
				require.NoError(t, err)
				require.Len(t, books, 1)
				series, sequence := li.seriesOf(&books[0])
				t.Log(books[0].Title, "|", series, sequence)
				require.Equal(t, c.series, series)
				require.Equal(t, c.sequence, sequence)
				if c.raw == "" {
					require.Nil(t, books[0].SeriesPositionRaw)
				} else {
					require.Equal(t, c.raw, *books[0].SeriesPositionRaw)
				}
			}
		})
	}
}

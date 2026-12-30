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

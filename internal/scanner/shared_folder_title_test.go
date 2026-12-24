// file: internal/scanner/shared_folder_title_test.go
// guid: d73c0cd5-abd7-4a4d-b6dd-40ab97139914

package scanner

import (
	"fmt"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestSharedFolder_ABookIsNeverNamedAfterAnotherBooksFile lays several books
// loose in one author folder. The file that sorts first belongs to one of them;
// no other book may take its title or series.
func TestSharedFolder_ABookIsNeverNamedAfterAnotherBooksFile(t *testing.T) {
	const dir, author = "Jane Doe/", "Jane Doe"
	first := []layoutFile{
		{path: dir + "001_FIRST_TALE.mp3", title: "001 - First Tale", artist: author, album: "001 - First Tale", track: "1", sec: 3000},
		{path: dir + "002_FIRST_TALE.mp3", title: "002 - First Tale", artist: author, album: "001 - First Tale", track: "2", sec: 3000},
		{path: dir + "003_FIRST_TALE.mp3", title: "003 - First Tale", artist: author, album: "001 - First Tale", track: "3", sec: 3000},
	}
	for _, c := range []struct {
		name  string
		other []layoutFile
		title string // the title the other files are stored under
	}{
		{"a book of several files", []layoutFile{
			{path: dir + "1-01 Jane Doe - Winter Storm.mp3", title: "Winter Storm - 01", artist: author, album: "Winter Storm", track: "1", sec: 4000},
			{path: dir + "1-02 Jane Doe - Winter Storm.mp3", title: "Winter Storm - 02", artist: author, album: "Winter Storm", track: "2", sec: 4000},
			{path: dir + "1-03 Jane Doe - Winter Storm.mp3", title: "Winter Storm - 03", artist: author, album: "Winter Storm", track: "3", sec: 4000},
		}, "Winter Storm"},
		{"one file named by a number", []layoutFile{
			{path: dir + "95.mp3", title: "Winter Storm", artist: author, album: "Winter Storm", sec: 30000},
		}, "Winter Storm"},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(first...)
			li.add(c.other...)
			for range 2 { // a rescan changes nothing
				li.scan(perFolder)
				books := li.books()
				got := map[string]int{}
				for _, b := range books {
					require.Equal(t, author, b.Author)
					got[b.Title] = len(b.Files)
				}
				require.Equal(t, map[string]int{"First Tale": len(first), c.title: len(c.other)}, got)
			}
		})
	}
}

// TestSmallFolder_OneBookWithOddAlbumTagsStaysWhole pins the other side: one
// book of twelve files whose first three agree on an album, whatever a later file
// is tagged with.
func TestSmallFolder_OneBookWithOddAlbumTagsStaysWhole(t *testing.T) {
	numbered := func(i int) string { return fmt.Sprintf("%02d Winter Storm.mp3", i+1) }
	named := func(i int) string {
		if i == 11 {
			return "Bonus Chapter.mp3"
		}
		return numbered(i)
	}
	for _, c := range []struct {
		name  string
		file  func(i int) string
		album func(i int) string
	}{
		{"by disc", numbered, func(i int) string { return fmt.Sprintf("Winter Storm (Disc %d)", i/4+1) }},
		{"one stray album in the run", numbered, func(i int) string {
			if i == 8 {
				return "Jane Doe Sampler"
			}
			return "Winter Storm"
		}},
		{"unabridged on some files", numbered, func(i int) string {
			if i%3 == 2 && i > 2 {
				return "Winter Storm (Unabridged)"
			}
			return "Winter Storm"
		}},
		{"a bonus chapter without a number", named, func(i int) string {
			if i == 11 {
				return "Jane Doe Extras"
			}
			return "Winter Storm"
		}},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			var files []layoutFile
			for i := range 12 {
				files = append(files, layoutFile{
					path: "Jane Doe/Winter Storm/" + c.file(i), title: fmt.Sprintf("Winter Storm %02d", i+1), artist: "Jane Doe",
					album: c.album(i), track: strconv.Itoa(i + 1), sec: 900,
				})
			}
			li := newLayoutImport(t)
			li.add(files...)
			li.scan(perFolder)
			books := li.books()
			require.Len(t, books, 1, "%+v", books)
			require.Equal(t, "Winter Storm", books[0].Title)
			require.Len(t, books[0].Files, len(files))
		})
	}
}

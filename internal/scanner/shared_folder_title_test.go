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

// TestSmallFolder_ABookTaggedByDiscStaysWhole pins the other side: one book whose
// album tags count its discs has several albums and is still one book.
func TestSmallFolder_ABookTaggedByDiscStaysWhole(t *testing.T) {
	var files []layoutFile
	for i := range 12 {
		files = append(files, layoutFile{
			path: fmt.Sprintf("Jane Doe/Winter Storm/%02d Winter Storm.mp3", i+1), title: fmt.Sprintf("Winter Storm %02d", i+1), artist: "Jane Doe",
			album: fmt.Sprintf("Winter Storm (Disc %d)", i/4+1), track: strconv.Itoa(i%4 + 1), sec: 900,
		})
	}
	bothScans(t, "discs", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		li.add(files...)
		li.scan(perFolder)
		books := li.books()
		require.Len(t, books, 1, "%+v", books)
		require.Equal(t, "Winter Storm", books[0].Title)
		require.Len(t, books[0].Files, len(files))
	})
}

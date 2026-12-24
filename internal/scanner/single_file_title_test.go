// file: internal/scanner/single_file_title_test.go
// guid: 2ed2cd6f-3c11-4da6-a9f4-713f5160fe21

package scanner

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestImportTitles: a disc number, a narrator credit or a book's first chapter
// is no title (prod, 2026-12-24: 1,414 books titled "CD 2" or "read by ...").
func TestImportTitles(t *testing.T) {
	// A lone file needs one readable tag, or the scan waits for its download to
	// finish; the track number is that tag where the name is under test.
	for _, c := range []struct {
		name  string
		files []layoutFile
	}{
		{"title tag is a disc", []layoutFile{{path: tideDir + "/CD 2.mp3", title: "CD 2", album: "The Copper Tide", artist: "Mara Quill", sec: 4000}}},
		{"credit in the file name", []layoutFile{{path: tideDir + "/The Copper Tide - read by Tobin Marsh.mp3", track: "1", sec: 9 * 3600}}},
		{"author and credit in the file name", []layoutFile{{path: "The Copper Tide - Mara Quill - read by Tobin Marsh.mp3", track: "1", sec: 9 * 3600}}},
		{"file name is a credit", []layoutFile{{path: tideDir + "/read by narrator.mp3", track: "1", sec: 9 * 3600}}},
		{"title tag is a credit", []layoutFile{{path: tideDir + "/The Copper Tide.mp3", title: "read by Tobin Marsh", artist: "Mara Quill", sec: 9 * 3600}}},
		{"files name chapters", []layoutFile{
			{path: tideDir + "/Prologue.mp3", title: "Prologue", album: "The Copper Tide", track: "1", sec: 300},
			{path: tideDir + "/The Harbour.mp3", title: "The Harbour", album: "The Copper Tide", track: "2", sec: 300},
			{path: tideDir + "/Epilogue.mp3", title: "Epilogue", album: "The Copper Tide", track: "3", sec: 300},
		}},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(c.files...)
			li.scan(perFolder)
			got := li.books()
			require.Len(t, got, 1)
			require.Equal(t, "The Copper Tide", got[0].Title)
			require.Equal(t, "Mara Quill", got[0].Author)
		})
	}
}

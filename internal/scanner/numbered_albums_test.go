// file: internal/scanner/numbered_albums_test.go
// guid: 1f1556ff-d363-45c5-ad5e-25a4a20013c9

package scanner

import (
	"fmt"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

const tideDir = "Mara Quill/The Copper Tide"

// tideFiles is n files in the book's folder: name and tag take the number.
func tideFiles(name string, n, sec int, tag func(i int, f *layoutFile)) []layoutFile {
	out := make([]layoutFile, n)
	for i := range out {
		out[i] = layoutFile{path: filepath.Join(tideDir, fmt.Sprintf(name, i+1)), sec: sec}
		if tag != nil {
			tag(i+1, &out[i])
		}
	}
	return out
}

func numberedAlbum(format string) func(int, *layoutFile) {
	return func(i int, f *layoutFile) { f.artist, f.album = "Mara Quill", fmt.Sprintf(format, i) }
}

// trackOnly leaves names to say what a file is. A lone file with no readable
// tag at all is taken for an unfinished download.
func trackOnly(i int, f *layoutFile) { f.track = fmt.Sprint(i) }

// TestOneFolder_OneBook: shapes that became one book per file until
// 2026-12-24 because each file's album was its own title, or because there
// were only two files.
func TestOneFolder_OneBook(t *testing.T) {
	for _, c := range []struct {
		name  string
		files []layoutFile
	}{
		{"two parts", tideFiles("The Copper Tide Part %d.mp3", 2, 5*3600, nil)},
		{"two discs", tideFiles("CD %d.mp3", 2, 4000, nil)},
		{"two parts, an album each", tideFiles("The Copper Tide Part %d.mp3", 2, 5*3600, numberedAlbum("The Copper Tide Part %d"))},
		{"albums are chapters", tideFiles("%02d Chapter.mp3", 5, 300, numberedAlbum("Chapter %d"))},
		{"albums carry the track", tideFiles("%02d.mp3", 12, 300, numberedAlbum("%02d - The Copper Tide"))},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(c.files...)
			want := layoutBook{Title: "The Copper Tide", Author: "Mara Quill"}
			for i, f := range c.files {
				want.Files = append(want.Files, fmt.Sprintf("0.%d %s", i+1, f.path))
			}
			for range 2 {
				li.scan(perFolder)
				require.Equal(t, []layoutBook{want}, li.books())
			}
		})
	}
}

// TestOneFolder_StaySeparate: the look-alikes.
func TestOneFolder_StaySeparate(t *testing.T) {
	for _, c := range []struct {
		name  string
		files []layoutFile
	}{
		{"numbered novels, an album each", tideFiles("Saltglass %d.m4b", 3, 9*3600, numberedAlbum("Saltglass %d"))},
		{"two numbered novels", tideFiles("Saltglass %d.mp3", 2, 9*3600, trackOnly)},
		{"two volumes", tideFiles("Saltglass Vol. %d.m4b", 2, 9*3600, numberedAlbum("Saltglass, Vol. %d"))},
		{"parts 2 and 3 of different albums", tideFiles("%d.mp3", 2, 300, func(i int, f *layoutFile) {
			numberedAlbum([]string{"Saltglass Part %d", "The Copper Tide Part %d"}[i-1])(i, f)
		})},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(c.files...)
			for range 2 {
				li.scan(perFolder)
				require.Len(t, li.books(), len(c.files))
			}
		})
	}
}

// TestOneFolder_LatePart: part 2 arriving after part 1 was imported joins it.
func TestOneFolder_LatePart(t *testing.T) {
	for name, tag := range map[string]func(int, *layoutFile){"no album": trackOnly, "an album each": numberedAlbum("The Copper Tide Part %d")} {
		bothScans(t, name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			files := tideFiles("The Copper Tide Part %d.mp3", 2, 5*3600, tag)
			li.add(files[0])
			li.scan(perFolder)
			require.Len(t, li.books(), 1)
			li.add(files[1])
			for range 2 {
				li.scan(perFolder)
				got := li.books()
				require.Len(t, got, 1)
				require.Equal(t, []string{"0.1 " + files[0].path, "0.2 " + files[1].path}, got[0].Files)
			}
		})
	}
}

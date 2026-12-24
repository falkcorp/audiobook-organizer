// file: internal/scanner/chapter_folders_test.go
// guid: 648d8683-7a2c-4467-a625-c42c1f60cc0d

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// chapterFolders is one file in each of n "<Book>/<Book> - N" folders.
func chapterFolders(n, sec int, tag func(int, *layoutFile)) []layoutFile {
	out := make([]layoutFile, n)
	for i := range out {
		out[i] = layoutFile{path: fmt.Sprintf("%s/The Copper Tide - %d/1.mp3", tideDir, i+1), artist: "Mara Quill", sec: sec}
		if tag != nil {
			tag(i+1, &out[i])
		}
	}
	return out
}

// TestChapterFolders: one chapter per folder became one book per chapter.
func TestChapterFolders(t *testing.T) {
	want := func(n int) []layoutBook {
		b := layoutBook{Title: "The Copper Tide", Author: "Mara Quill"}
		for i, f := range chapterFolders(n, 0, nil) {
			b.Files = append(b.Files, fmt.Sprintf("0.%d %s", i+1, f.path))
		}
		return []layoutBook{b}
	}
	for name, tag := range map[string]func(int, *layoutFile){
		"untagged":        nil,
		"one album":       func(_ int, f *layoutFile) { f.album = "The Copper Tide" },
		"albums numbered": numberedAlbum("The Copper Tide - %d"),
		"all track 1":     func(_ int, f *layoutFile) { f.track, f.title = "1", "Track 1" },
	} {
		bothScans(t, name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(chapterFolders(12, 300, tag)...)
			for range 2 {
				li.scan(perFolder)
				require.Equal(t, want(12), li.books())
			}
		})
	}
	bothScans(t, "later chapters", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		all := chapterFolders(5, 300, nil)
		li.add(all[:3]...)
		li.scan(perFolder)
		require.Equal(t, want(3), li.books())
		li.add(all[3:]...)
		for range 2 {
			li.scan(perFolder)
			require.Equal(t, want(5), li.books())
		}
	})
	for _, c := range []struct {
		name  string
		files []layoutFile
	}{
		{"a series", chapterFolders(4, 9*3600, nil)},
		{"two folders", chapterFolders(2, 300, nil)},
		{"a gap", append(chapterFolders(2, 300, nil), chapterFolders(5, 300, nil)[4])},
		{"different works", chapterFolders(3, 300, func(i int, f *layoutFile) { f.album = []string{"Saltglass", "The Copper Tide", "Ebb"}[i-1] })},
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
	bothScans(t, "a folder with several files", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		li.add(chapterFolders(3, 300, nil)...)
		li.add(layoutFile{path: tideDir + "/The Copper Tide - 2/2.mp3", artist: "Mara Quill", sec: 300})
		li.scan(perFolder)
		require.Greater(t, len(li.books()), 1)
	})
}

// TestSiblingFolders_OneUnreadable: a folder of a set that cannot be read must
// leave the whole set for the next scan. For chapter folders it used to panic
// (one list per readable folder, indexed by folder), and for discs it would
// save the book with a hole in it.
func TestSiblingFolders_OneUnreadable(t *testing.T) {
	discs := []layoutFile{
		{path: tideDir + "/CD 1/01.mp3", album: "The Copper Tide", sec: 300},
		{path: tideDir + "/CD 2/01.mp3", album: "The Copper Tide", sec: 300},
		{path: tideDir + "/CD 3/01.mp3", album: "The Copper Tide", sec: 300},
	}
	for name, files := range map[string][]layoutFile{"chapter folders": chapterFolders(3, 300, nil), "discs": discs} {
		t.Run(name, func(t *testing.T) {
			li := newLayoutImport(t)
			li.add(files...)
			broken := filepath.Dir(filepath.Join(li.root, files[2].path))
			t.Cleanup(func() { readScanDir = os.ReadDir })
			readScanDir = func(dir string) ([]os.DirEntry, error) {
				if dir == broken {
					return nil, os.ErrPermission
				}
				return os.ReadDir(dir)
			}
			// The whole tree: the rest of the library is still scanned.
			books, err := ScanDirectoryParallel(context.Background(), li.root, 2, logger.New("test"))
			require.NoError(t, err)
			require.Empty(t, books)
			// One queued folder: an error, so the queue keeps it.
			ctx := context.WithValue(context.Background(), pendingDirectOnly{}, true)
			_, err = ScanDirectoryParallel(ctx, filepath.Dir(filepath.Join(li.root, files[0].path)), 2, logger.New("test"))
			require.ErrorIs(t, err, os.ErrPermission)

			readScanDir = os.ReadDir
			li.scan(false)
			got := li.books()
			require.Len(t, got, 1)
			require.Len(t, got[0].Files, 3)
		})
	}
}

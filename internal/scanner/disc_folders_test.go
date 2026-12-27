// file: internal/scanner/disc_folders_test.go
// guid: 26fc4acc-1c12-45ae-b05a-e2d7940e0382

package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// disc is n five-minute tracks in one disc folder; tag, when given, sets the
// tags of track i.
func disc(dir string, n int, tag func(i int, f *layoutFile)) []layoutFile {
	out := make([]layoutFile, n)
	for i := range out {
		out[i] = layoutFile{path: filepath.Join(dir, fmt.Sprintf("%02d.mp3", i+1)), sec: 300}
		if tag != nil {
			tag(i+1, &out[i])
		}
	}
	return out
}

func albumTag(album string) func(int, *layoutFile) {
	return func(i int, f *layoutFile) {
		f.album, f.artist, f.title, f.track = album, "Mara Quill", fmt.Sprintf("Track %02d", i), fmt.Sprint(i)
	}
}

// TestDiscFolders_OneBook: a book laid out one folder per disc is one book, in
// disc order, titled after the work. Every shape here became one book per disc,
// titled "CD 1", "CD 2" or listed under one title several times (prod,
// 2026-12-24).
func TestDiscFolders_OneBook(t *testing.T) {
	const book = "Mara Quill/The Copper Tide"
	twoByTwo := func(d1, d2 string) []string {
		return []string{"1.1 " + d1 + "/01.mp3", "1.2 " + d1 + "/02.mp3", "2.1 " + d2 + "/01.mp3", "2.2 " + d2 + "/02.mp3"}
	}
	for _, c := range []struct {
		name   string
		d1, d2 string
		t1, t2 func(int, *layoutFile)
	}{
		{name: "untagged", d1: book + "/CD 1", d2: book + "/CD 2"},
		{name: "one album", d1: book + "/CD 1", d2: book + "/CD 2", t1: albumTag("The Copper Tide"), t2: albumTag("The Copper Tide")},
		{name: "an album per disc", d1: book + "/Disc 1 of 2", d2: book + "/Disc 2 of 2", t1: albumTag("The Copper Tide (Disc 1)"), t2: albumTag("The Copper Tide (Disc 2)")},
		{name: "album and title are the disc", d1: book + "/CD 1", d2: book + "/CD 2",
			t1: func(_ int, f *layoutFile) { f.album, f.title = "CD 1", "CD 1" }, t2: func(_ int, f *layoutFile) { f.album, f.title = "CD 2", "CD 2" }},
		{name: "folders named after the book", d1: book + "/The Copper Tide CD1", d2: book + "/The Copper Tide CD2"},
		{name: "no book folder above", d1: "Mara Quill/The Copper Tide - Disc 1", d2: "Mara Quill/The Copper Tide - Disc 2"},
		{name: "part folders", d1: book + "/Part 1", d2: book + "/Part 2"},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(append(disc(c.d1, 2, c.t1), disc(c.d2, 2, c.t2)...)...)
			want := []layoutBook{{Title: "The Copper Tide", Author: "Mara Quill", Files: twoByTwo(c.d1, c.d2)}}
			li.scan(perFolder)
			require.Equal(t, want, li.books())
			li.scan(perFolder) // a rescan changes nothing
			require.Equal(t, want, li.books())
		})
	}
}

// TestDiscFolders_LateDisc: a disc that arrives after the others joins their
// book in its own place, whichever disc it is.
func TestDiscFolders_LateDisc(t *testing.T) {
	const book = "Mara Quill/The Copper Tide"
	bothScans(t, "disc 1 last", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		li.add(append(disc(book+"/CD 2", 1, nil), disc(book+"/CD 3", 1, nil)...)...)
		li.scan(perFolder)
		li.add(disc(book+"/CD 1", 1, nil)...)
		for range 2 {
			li.scan(perFolder)
			require.Equal(t, []layoutBook{{Title: "The Copper Tide", Author: "Mara Quill",
				Files: []string{"1.1 " + book + "/CD 1/01.mp3", "2.1 " + book + "/CD 2/01.mp3", "3.1 " + book + "/CD 3/01.mp3"}}}, li.books())
		}
	})
	for _, n := range []int{1, 3} {
		bothScans(t, fmt.Sprintf("one disc of %d files first", n), func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(disc(book+"/CD 2", n, nil)...)
			li.scan(perFolder)
			li.add(disc(book+"/CD 1", n, nil)...)
			want := layoutBook{Title: "The Copper Tide", Author: "Mara Quill"}
			for d := 1; d <= 2; d++ {
				for i := 1; i <= n; i++ {
					want.Files = append(want.Files, fmt.Sprintf("%d.%d %s/CD %d/%02d.mp3", d, i, book, d, i))
				}
			}
			for range 2 {
				li.scan(perFolder)
				require.Equal(t, []layoutBook{want}, li.books())
			}
		})
	}
}

// TestDiscFolders_NotOneBook: folders that only look like discs of one book
// keep a book each.
func TestDiscFolders_NotOneBook(t *testing.T) {
	long := func(title string, hours int) func(int, *layoutFile) {
		return func(_ int, f *layoutFile) {
			f.path = filepath.Join(filepath.Dir(f.path), "01.m4b")
			f.title, f.sec, f.size = title, hours*3600, wholeBookMinBytes+int64(hours)
		}
	}
	for _, c := range []struct {
		name  string
		files []layoutFile
		want  int
	}{
		{"discs of several books", append(disc("Mara Quill/Collected/CD 1", 2, albumTag("The Copper Tide")), disc("Mara Quill/Collected/CD 2", 2, albumTag("Saltglass"))...), 2},
		{"whole books", append(disc("Mara Quill/Collected/CD 1", 1, long("The Copper Tide", 9)), disc("Mara Quill/Collected/CD 2", 1, long("Saltglass", 11))...), 2},
		{"nothing names the work", append(disc("Downloads/CD 1", 1, nil), disc("Downloads/CD 2", 1, nil)...), 2},
		{"two folders with one number", append(disc("Mara Quill/The Copper Tide/CD 1", 1, nil), disc("Mara Quill/The Copper Tide/CD1", 1, nil)...), 2},
		{"other names around the number", append(disc("Mara Quill/Saltglass CD1", 1, nil), disc("Mara Quill/The Copper Tide CD2", 1, nil)...), 2},
	} {
		bothScans(t, c.name, func(t *testing.T, perFolder bool) {
			li := newLayoutImport(t)
			li.add(c.files...)
			li.scan(perFolder)
			li.scan(perFolder)
			require.Len(t, li.books(), c.want)
		})
	}
}

// TestDiscFolders_ExistingBooksStay: discs a scan before this rule stored as
// separate books are left to the repair, whole and with their own files.
func TestDiscFolders_ExistingBooksStay(t *testing.T) {
	const book = "Mara Quill/The Copper Tide"
	bothScans(t, "split library", func(t *testing.T, perFolder bool) {
		li := newLayoutImport(t)
		li.add(append(disc(book+"/CD 1", 3, nil), disc(book+"/CD 2", 3, nil)...)...)
		func() {
			prev := disabledGroupingRules.Load()
			defer disabledGroupingRules.Store(prev)
			disabledGroupingRules.Store(prev | uint32(ruleDiscFolders))
			li.scan(perFolder)
		}()
		before := li.books()
		require.Len(t, before, 2)
		li.scan(perFolder)
		require.Equal(t, before, li.books())
	})
}

func TestDiscFolders_QueuedTogether(t *testing.T) {
	const book = "Mara Quill/The Copper Tide"
	old := time.Now().Add(-time.Hour)
	row := func(li *layoutImport, dir string) database.ScanPending {
		folder := filepath.Join(li.root, dir)
		p := filepath.Join(folder, "01.mp3")
		require.NoError(t, os.Chtimes(p, old, old))
		return database.ScanPending{Folder: folder, LastSeen: time.Now(), Files: []database.ScanPendingFile{{Path: p, Size: layoutFileSize, Mtime: old.Unix()}}}
	}
	run := func(li *layoutImport, rows ...database.ScanPending) map[string]error {
		got := map[string]error{}
		require.NoError(t, NewScanService(li.store).ProcessPending(context.Background(), &ScanRequest{}, nil, PendingBatch{Rows: rows,
			Finish: func(r database.ScanPending, done bool, cause error) error {
				require.Equal(t, done, cause == nil, "%s: %v", r.Folder, cause)
				got[filepath.Base(r.Folder)] = cause
				return nil
			}}))
		return got
	}
	t.Run("one batch, one book", func(t *testing.T) {
		li := newLayoutImport(t)
		li.add(append(disc(book+"/CD 1", 1, nil), disc(book+"/CD 2", 1, nil)...)...)
		got := run(li, row(li, book+"/CD 1"), row(li, book+"/CD 2"))
		require.Equal(t, map[string]error{"CD 1": nil, "CD 2": nil}, got)
		require.Len(t, li.books(), 1)
	})
	t.Run("a disc still being copied parks the others", func(t *testing.T) {
		t.Cleanup(SetArrivalQuietForTesting(time.Hour))
		li := newLayoutImport(t)
		li.add(append(disc(book+"/CD 1", 1, nil), disc(book+"/CD 2", 1, nil)...)...)
		got := run(li, row(li, book+"/CD 1")) // CD 2 was written just now
		require.ErrorAs(t, got["CD 1"], new(*PendingDeferral))
		require.Empty(t, li.books())
		r2 := row(li, book+"/CD 2")
		r2.Files[0].Size-- // changed since discovery
		got = run(li, row(li, book+"/CD 1"), r2)
		require.ErrorAs(t, got["CD 1"], new(*PendingDeferral))
		require.ErrorAs(t, got["CD 2"], new(*PendingDeferral))
		require.Empty(t, li.books())
	})
}

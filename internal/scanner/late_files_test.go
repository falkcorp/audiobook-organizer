// file: internal/scanner/late_files_test.go
// guid: 20bb8a96-6bae-48db-ad9d-f376392f254a

package scanner

import (
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chaptersource"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/syncapi/progress"
)

// libraryCopy returns the one listed book and its files.
func (li *layoutImport) libraryCopy() (*database.Book, []database.BookFile) {
	li.t.Helper()
	var found *database.Book
	for _, id := range li.bookIDs() {
		b, err := li.store.GetBookByID(id)
		require.NoError(li.t, err)
		if b.LibraryState != nil && *b.LibraryState == "organized" {
			require.Nil(li.t, found, "two library copies")
			found = b
		}
	}
	require.NotNil(li.t, found, "no library copy")
	rows, err := li.store.GetBookFiles(found.ID)
	require.NoError(li.t, err)
	return found, rows
}

// TestLateFiles_LeaveARepairedCopyAlone: late chapters go only into a copy that
// is still what organize made. A copy somebody changed since, and files that
// were left out long ago, are left as they are.
func TestLateFiles_LeaveARepairedCopyAlone(t *testing.T) {
	for _, c := range []struct {
		name   string
		change func(li *layoutImport) // before the late files arrive
		repeat bool                   // a late file is a chapter the copy has, under other tags
		want   int
	}{
		{name: "unchanged copy", want: 6},
		{name: "a file was taken off the copy", want: 3, change: func(li *layoutImport) {
			_, rows := li.libraryCopy()
			require.NoError(li.t, li.store.DeleteBookFile(rows[0].ID))
		}},
		{name: "the copy already has that track", want: 4, change: func(li *layoutImport) {
			_, rows := li.libraryCopy()
			rows[3].TrackNumber = 5
			require.NoError(li.t, li.store.UpdateBookFile(rows[3].ID, &rows[3]))
		}},
		{name: "the name is taken by another file", want: 4, change: func(li *layoutImport) {
			_, rows := li.libraryCopy()
			taken := filepath.Join(filepath.Dir(rows[0].FilePath), "The Copper Tide - 05.mp3")
			require.NoError(li.t, os.WriteFile(taken, []byte("other"), 0o644))
		}},
		{name: "a late file is audio the copy has", want: 4, repeat: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			li := newLayoutImport(t)
			root := filepath.Join(t.TempDir(), "library")
			require.NoError(t, os.MkdirAll(root, 0o755))
			libroot.SetForTest(t, root)
			strategy := config.Get().OrganizationStrategy
			t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = strategy }) })
			config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = "copy" })

			files := tideFiles("The Copper Tide - %02d.mp3", 6, 300, func(_ int, f *layoutFile) { f.artist = "Mara Quill" })
			li.add(files[:4]...)
			li.scan(false)
			li.organizeAll()
			if c.change != nil {
				c.change(li)
			}
			if c.repeat {
				// The scan itself leaves out a file with the same bytes.
				files[5].audioOf, files[5].title, files[5].size = files[0].path, "Tagged by somebody else", 8192
			}
			li.add(files[4:]...)
			li.scan(false)
			for range 2 {
				li.organizeAll()
				_, rows := li.libraryCopy()
				require.Len(t, rows, c.want)
			}
		})
	}
}

// lateFirstDisc imports and organizes the second of two discs, and then finds
// the first. It returns before organizing again.
func lateFirstDisc(t *testing.T, lengths bool, between func(li *layoutImport)) *layoutImport {
	t.Helper()
	li := newLayoutImport(t)
	root := filepath.Join(t.TempDir(), "library")
	require.NoError(t, os.MkdirAll(root, 0o755))
	libroot.SetForTest(t, root)
	strategy := config.Get().OrganizationStrategy
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = strategy }) })
	config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = "copy" })
	disc := func(n, minutes int) []layoutFile {
		return tideFiles("The Copper Tide/CD "+strconv.Itoa(n)+"/%02d.mp3", 3, minutes*60, func(_ int, f *layoutFile) {
			f.artist, f.album = "Mara Quill", "The Copper Tide"
		})
	}
	li.add(disc(2, 10)...)
	li.scan(false)
	li.organizeAll()
	li.setLengths(10 * 60)
	between(li)
	li.add(disc(1, 5)...)
	li.scan(false)
	if lengths {
		li.setLengths(5 * 60)
	}
	return li
}

// reader makes a user who is at sec in the book and returns their id.
func (li *layoutImport) reader(bookID string, sec float64) string {
	li.t.Helper()
	u, err := li.store.CreateUser("reader", "reader@example.com", "bcrypt", "hash", []string{"user"}, "active")
	require.NoError(li.t, err)
	require.NoError(li.t, li.store.SetUserPosition(u.ID, bookID, "abs", sec))
	return u.ID
}

// setLengths gives every file without a length this one: the test files are no
// audio that can be measured.
func (li *layoutImport) setLengths(sec int) {
	li.t.Helper()
	for _, id := range li.bookIDs() {
		rows, err := li.store.GetBookFiles(id)
		require.NoError(li.t, err)
		for i := range rows {
			if _, known := rows[i].DurationSec(); !known {
				require.NoError(li.t, rows[i].SetMeasuredDuration(sec))
				require.NoError(li.t, li.store.UpdateBookFile(rows[i].ID, &rows[i]))
			}
		}
	}
}

// TestLateFiles_FirstDiscMovesListenersAlong: a disc put in front of the
// others makes everything after it start later. Whoever was listening stays at
// the same place in the story.
func TestLateFiles_FirstDiscMovesListenersAlong(t *testing.T) {
	const shift = 3 * 5 * 60
	var copyID, syncID, u string
	li := lateFirstDisc(t, true, func(li *layoutImport) {
		b, _ := li.libraryCopy()
		copyID = b.ID
		u = li.reader(copyID, 700)
		var err error
		syncID, err = li.store.MintOrGetSyncID(copyID)
		require.NoError(t, err)
		// The second lands where the first was: neither may be lost.
		for _, sec := range []float64{100, 100 + shift} {
			require.NoError(t, li.store.CreateBookmark(progress.Bookmark{UserID: u, ItemID: syncID, TimeSec: sec, Title: "here"}))
		}
		require.NoError(t, li.store.SaveChaptersForBook(copyID, []database.Chapter{
			{ID: 0, StartSec: 0, EndSec: 900, Title: "Storm", Source: chaptersource.Embedded},
			{ID: 1, StartSec: 900, EndSec: 1800, Title: "Calm", Source: chaptersource.Embedded},
		}))
	})
	for range 2 { // the second run finds nothing left to do
		li.organizeAll()
		_, rows := li.libraryCopy()
		require.Len(t, rows, 6)
		positions, err := li.store.ListUserPositionsForBook(u, copyID)
		require.NoError(t, err)
		require.Len(t, positions, 1)
		require.InDelta(t, 700+shift, positions[0].PositionSeconds, 0.01)
		marks, err := li.store.ListBookmarks(u, syncID)
		require.NoError(t, err)
		require.Len(t, marks, 2)
		require.InDelta(t, 100+shift, marks[0].TimeSec, 0.01)
		require.InDelta(t, 100+2*shift, marks[1].TimeSec, 0.01)
		chapters, err := li.store.GetChaptersForBook(copyID)
		require.NoError(t, err)
		var got [][2]float64
		for _, c := range chapters {
			got = append(got, [2]float64{c.StartSec, c.EndSec})
		}
		require.Equal(t, [][2]float64{{0, 300}, {300, 600}, {600, 900}, {900, 1800}, {1800, 2700}}, got)
		require.Equal(t, "Storm", chapters[3].Title)
	}
}

// TestLateFiles_FirstDiscRefused: when the first disc cannot be put in place,
// the copy is left exactly as it was.
func TestLateFiles_FirstDiscRefused(t *testing.T) {
	for _, c := range []struct {
		name    string
		lengths bool
		change  func(li *layoutImport)
	}{
		{"a later name is taken", true, func(li *layoutImport) {
			_, rows := li.libraryCopy()
			require.NoError(li.t, os.WriteFile(filepath.Join(filepath.Dir(rows[0].FilePath), "The Copper Tide - 05.mp3"), []byte("other"), 0o644))
		}},
		{"the copy holds another file", true, func(li *layoutImport) {
			_, rows := li.libraryCopy()
			require.NoError(li.t, li.store.DeleteBookFile(rows[1].ID))
			rows[1].ID, rows[1].FileHash, rows[1].OriginalFileHash, rows[1].OriginalFilename = "other", "other", "other", "other.mp3"
			require.NoError(li.t, li.store.CreateBookFile(&rows[1]))
		}},
		{"somebody listens and a length is unknown", false, func(li *layoutImport) {
			b, _ := li.libraryCopy()
			li.reader(b.ID, 700)
		}},
	} {
		t.Run(c.name, func(t *testing.T) {
			var before []database.BookFile
			li := lateFirstDisc(t, c.lengths, func(li *layoutImport) {
				c.change(li)
				_, before = li.libraryCopy()
			})
			li.organizeAll()
			_, after := li.libraryCopy()
			require.Len(t, after, len(before))
			for i := range before {
				require.Equal(t, before[i].FilePath, after[i].FilePath)
				require.Equal(t, before[i].TrackNumber, after[i].TrackNumber)
				require.FileExists(t, after[i].FilePath)
			}
		})
	}
}

// TestAppendedFilesWithoutNumberedNames: a name that is no number says nothing
// about order, so a file that sorts first is still added at the end.
func TestAppendedFilesWithoutNumberedNames(t *testing.T) {
	rows := []database.BookFile{{ID: "a", FilePath: "/b/The Copper Tide 1.mp3", TrackNumber: 1}, {ID: "b", FilePath: "/b/The Copper Tide 2.mp3", TrackNumber: 2}}
	late := &database.BookFile{ID: "c", FilePath: "/b/Prologue.mp3", TrackNumber: 3}
	require.Empty(t, renumberByName(rows, []*database.BookFile{late}, 2))
	require.Equal(t, 3, late.TrackNumber)

	// Numbers somebody gave the book are not replaced either.
	rows[0].TrackNumber, rows[1].TrackNumber = 2, 1
	late.FilePath = "/b/The Copper Tide 0.mp3"
	require.Empty(t, renumberByName(rows, []*database.BookFile{late}, 2))
}

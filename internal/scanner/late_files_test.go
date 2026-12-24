// file: internal/scanner/late_files_test.go
// guid: 20bb8a96-6bae-48db-ad9d-f376392f254a

package scanner

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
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

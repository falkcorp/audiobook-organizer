// file: internal/organizer/organized_version_rows_test.go
// guid: 05837115-227c-46b4-b6e3-b7f2fe9ba2a0

package organizer

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/stretchr/testify/require"
)

// createOrganizedVersion reads the rows again after the files were copied. A
// scan can change them in between, and a row nothing landed would then be
// copied onto the organized version with its source path.
func TestCreateOrganizedVersion_RowsChangedSincePlanningFailsTheBook(t *testing.T) {
	for _, tc := range []struct {
		name  string
		setup func(t *testing.T, store *database.PebbleStore, bookID, late string)
		// change makes the late file a present row between the two reads.
		change func(t *testing.T, store *database.PebbleStore, bookID, late string)
	}{
		{
			name:  "a row is added",
			setup: func(*testing.T, *database.PebbleStore, string, string) {},
			change: func(t *testing.T, store *database.PebbleStore, bookID, late string) {
				require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: bookID, FilePath: late, TrackNumber: 2}))
			},
		},
		{
			name: "a missing row comes back",
			setup: func(t *testing.T, store *database.PebbleStore, bookID, late string) {
				require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: bookID, FilePath: late, TrackNumber: 2, Missing: true}))
			},
			change: func(t *testing.T, store *database.PebbleStore, bookID, late string) {
				rows, err := store.GetBookFiles(bookID)
				require.NoError(t, err)
				for _, r := range rows {
					if r.FilePath == late {
						r.Missing = false
						require.NoError(t, store.UpdateBookFile(r.ID, &r))
					}
				}
			},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			store := newLandingTestStore(t)
			root := t.TempDir()
			libroot.SetForTest(t, root)
			config.ReplaceForTest(config.Config{})
			srcDir := t.TempDir()
			first, late := filepath.Join(srcDir, "ch01.mp3"), filepath.Join(srcDir, "ch02.mp3")
			require.NoError(t, os.WriteFile(first, []byte("ch01"), 0o644))
			require.NoError(t, os.WriteFile(late, []byte("ch02"), 0o644))
			book, err := store.CreateBook(&database.Book{Title: "Title", FilePath: srcDir})
			require.NoError(t, err)
			require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: book.ID, FilePath: first, TrackNumber: 1}))
			tc.setup(t, store, book.ID, late)

			svc := NewService(store)
			org := NewOrganizer(&config.Config{
				FolderNamingPattern: "{title}", FileNamingPattern: "{title}", OrganizationStrategy: "copy",
			}, nil)
			landing, err := svc.OrganizeDirectoryBook(org, book, &noopLogger{})
			require.NoError(t, err)
			require.Len(t, landing.Created, 1)
			tc.change(t, store, book.ID, late)

			created, err := svc.CreateOrganizedVersion(book, landing, "", &noopLogger{})
			require.ErrorContains(t, err, "changed while it was being organized")
			require.Nil(t, created)
			_, serr := os.Stat(landing.Created[0])
			require.ErrorIs(t, serr, fs.ErrNotExist, "the copy this organize wrote is removed")
			for _, p := range []string{first, late} {
				_, serr := os.Stat(p)
				require.NoError(t, serr, "sources are untouched")
			}
			books, err := store.GetAllBooksCore(100, 0)
			require.NoError(t, err)
			require.Len(t, books, 1, "no version book may be left behind")

			// The next run plans the rows as they now are.
			landing, err = svc.OrganizeDirectoryBook(org, book, &noopLogger{})
			require.NoError(t, err)
			require.Len(t, landing.Created, 2)
			created, err = svc.CreateOrganizedVersion(book, landing, "", &noopLogger{})
			require.NoError(t, err)
			rows, err := store.GetBookFiles(created.ID)
			require.NoError(t, err)
			require.Len(t, rows, 2)
			for _, r := range rows {
				require.Contains(t, landing.Created, r.FilePath)
			}
		})
	}
}

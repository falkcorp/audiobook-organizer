// file: internal/scanner/orphan_rows_test.go
// guid: c7038320-70c4-4bb7-89e0-d9a9e10fb35e

package scanner

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// deletedOwnerOf leaves files with rows of a book that no longer exists.
func deletedOwnerOf(t *testing.T, f ownershipFixture, files ...string) ownershipDanglingStore {
	t.Helper()
	gone, err := f.store.CreateBook(&database.Book{Title: "Deleted", FilePath: f.dir + "-deleted"})
	require.NoError(t, err)
	for i, p := range files {
		require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: gone.ID, FilePath: p, TrackNumber: i + 1, Missing: true}))
	}
	return ownershipDanglingStore{PebbleStore: f.store, goneID: gone.ID}
}

// New files of a book whose rows still hang on a deleted book. The append used to
// match those rows by path and write them back to the deleted book, report success,
// and do the same on every later scan.
func TestStagedArrival_TakesRowsOfDeletedBooks(t *testing.T) {
	f := newOwnershipFixture(t)
	store := deletedOwnerOf(t, f, f.loose[0])
	useScannerStore(t, store)
	config.SetForTest(func(c *config.Config) {
		c.EnableAIParsing = false
		c.MinBookSizeBytes = 0
	})
	all := append(slices.Clone(f.chapters), f.loose...)
	require.NoError(t, ProcessBooksParallel(t.Context(), []Book{{FilePath: f.chapters[0], SegmentFiles: all, Format: ".mp3",
		Title: "Eldest", Author: "Christopher Paolini"}}, 1, nil, logger.New("test")))

	rows, err := f.store.GetBookFiles(f.parent.ID)
	require.NoError(t, err)
	tracks := map[string]int{}
	for _, r := range rows {
		require.False(t, r.Missing, r.FilePath)
		tracks[r.FilePath] = r.TrackNumber
	}
	require.Equal(t, map[string]int{all[0]: 1, all[1]: 2, all[2]: 3, all[3]: 4, all[4]: 5}, tracks)
	left, err := f.store.GetBookFiles(store.goneID)
	require.NoError(t, err)
	require.Empty(t, left)
}

// A book without rows gets those a deleted book left on its files.
func TestCreateBookFiles_TakesRowsOfDeletedBooks(t *testing.T) {
	f := newOwnershipFixture(t)
	path := f.loose[0]
	store := deletedOwnerOf(t, f, path)
	useScannerStore(t, store)
	book, err := f.store.CreateBook(&database.Book{Title: "New", FilePath: path})
	require.NoError(t, err)

	createBookFilesForBookWithAudio(path, []string{path}, logger.New("test"), keepFilePath, nil, nil, maxDirectoryBookFiles, nil)

	rows, err := f.store.GetBookFiles(book.ID)
	require.NoError(t, err)
	require.Len(t, rows, 1)
	require.Equal(t, path, rows[0].FilePath)
	left, err := f.store.GetBookFiles(store.goneID)
	require.NoError(t, err)
	require.Empty(t, left)
}

// A row of an existing book stays where it is, also when that book is in the trash.
func TestTakeOrphanRows_LeavesRowsOfExistingBooks(t *testing.T) {
	f := newOwnershipFixture(t)
	store := deletedOwnerOf(t, f)
	target, err := f.store.CreateBook(&database.Book{Title: "New", FilePath: f.loose[0]})
	require.NoError(t, err)
	trashed := true
	_, err = f.store.ModifyBook(f.parent.ID, func(b *database.Book) error {
		b.MarkedForDeletion = &trashed
		return nil
	})
	require.NoError(t, err)

	require.NoError(t, takeOrphanRows(store, target.ID, f.chapters, logger.New("test")))

	rows, err := f.store.GetBookFiles(f.parent.ID)
	require.NoError(t, err)
	require.Len(t, rows, len(f.chapters))
}

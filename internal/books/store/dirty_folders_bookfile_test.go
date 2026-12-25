// file: internal/books/store/dirty_folders_bookfile_test.go
// guid: 6e0b2d94-1f37-4a85-9c6d-3b7a8e415f20

package store

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// book.file_path goes stale: a book whose files were moved keeps the old path
// on its row. A flag whose folder is only ever derived from that path asks the
// scan to walk a folder the book is no longer in, so the dirty-folder list must
// also name the folders of the book's book_file rows.
func TestGetDirtyBookFolders_IncludesBookFileFolders(t *testing.T) {
	s := newScanCacheStore(t)

	book, err := s.CreateBook(&Book{Title: "Batman Year One", FilePath: "/stale/Gotham/year-one.m4b"})
	require.NoError(t, err)
	require.NoError(t, s.CreateBookFile(&BookFile{BookID: book.ID, FilePath: "/library/Gotham/Year One/part1.m4b"}))
	require.NoError(t, s.CreateBookFile(&BookFile{BookID: book.ID, FilePath: "/library/Gotham/Year One/Extras/part2.m4b"}))

	clean, err := s.CreateBook(&Book{Title: "Hush", FilePath: "/library/Hush/hush.m4b"})
	require.NoError(t, err)
	require.NoError(t, s.CreateBookFile(&BookFile{BookID: clean.ID, FilePath: "/library/Hush/hush.m4b"}))

	require.NoError(t, s.MarkNeedsRescan(book.ID))

	dirs, err := s.GetDirtyBookFolders()
	require.NoError(t, err)
	require.Len(t, dirs, 3)
	assert.Equal(t, "/stale/Gotham", dirs[0], "the recorded path's folder comes first")
	assert.ElementsMatch(t, []string{
		"/stale/Gotham",
		"/library/Gotham/Year One",
		"/library/Gotham/Year One/Extras",
	}, dirs, "each file row's folder is listed once; the unflagged book contributes nothing")
}

// A flagged book with no recorded path but with file rows is still reachable.
func TestGetDirtyBookFolders_BookWithoutRecordedPathUsesItsFiles(t *testing.T) {
	s := newScanCacheStore(t)

	book, err := s.CreateBook(&Book{Title: "Knightfall"})
	require.NoError(t, err)
	require.NoError(t, s.CreateBookFile(&BookFile{BookID: book.ID, FilePath: "/library/Knightfall/k1.m4b"}))
	require.NoError(t, s.MarkNeedsRescan(book.ID))

	dirs, err := s.GetDirtyBookFolders()
	require.NoError(t, err)
	assert.Equal(t, []string{"/library/Knightfall"}, dirs)
}

// A flagged book in the trash does not put its folder on the list: the scan
// never acts on a trashed book, so the walk would only re-read its files.
func TestGetDirtyBookFolders_LeavesOutTrashedBooks(t *testing.T) {
	s := newScanCacheStore(t)

	trashed, err := s.CreateBook(&Book{Title: "Trashed", FilePath: "/library/Trashed/t1.m4b", MarkedForDeletion: new(true)})
	require.NoError(t, err)
	require.NoError(t, s.CreateBookFile(&BookFile{BookID: trashed.ID, FilePath: "/library/Trashed/t1.m4b"}))
	require.NoError(t, s.MarkNeedsRescan(trashed.ID))

	live, err := s.CreateBook(&Book{Title: "Live", FilePath: "/library/Live/l1.m4b"})
	require.NoError(t, err)
	require.NoError(t, s.MarkNeedsRescan(live.ID))

	dirs, err := s.GetDirtyBookFolders()
	require.NoError(t, err)
	assert.Equal(t, []string{"/library/Live"}, dirs)
}

// A book named by its folder lists that folder, not the folder's parent, which
// can be a whole library root.
func TestGetDirtyBookFolders_FolderBookListsItsOwnFolder(t *testing.T) {
	s := newScanCacheStore(t)

	book, err := s.CreateBook(&Book{Title: "Hush Vol. 1", FilePath: "/library/Hush Vol. 1"})
	require.NoError(t, err)
	for _, name := range []string{"01.mp3", "02.mp3"} {
		require.NoError(t, s.CreateBookFile(&BookFile{BookID: book.ID, FilePath: "/library/Hush Vol. 1/" + name}))
	}
	require.NoError(t, s.MarkNeedsRescan(book.ID))

	dirs, err := s.GetDirtyBookFolders()
	require.NoError(t, err)
	assert.Equal(t, []string{"/library/Hush Vol. 1"}, dirs)
}

// file: internal/books/store/bookfile_play_order_test.go
// guid: 3662feb5-1fd3-49d3-ac7d-6ae866c9694d

package store

import (
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"
)

// Files with no track number are listed in the order people read their names,
// by both readers: the write-back numbers them in this order.
func TestGetBookFiles_UnnumberedFilesInNaturalOrder(t *testing.T) {
	s, cleanup := setupPebbleTestDB(t)
	defer cleanup()
	book, err := s.CreateBook(&Book{Title: "T", FilePath: "/lib/T"})
	require.NoError(t, err)
	for _, name := range []string{"Chapter 10.mp3", "Chapter 1.mp3", "Chapter 2.mp3"} {
		require.NoError(t, s.CreateBookFile(&BookFile{BookID: book.ID, FilePath: "/lib/T/" + name}))
	}
	want := []string{"Chapter 1.mp3", "Chapter 2.mp3", "Chapter 10.mp3"}
	files, err := s.GetBookFiles(book.ID)
	require.NoError(t, err)
	core, err := s.(*PebbleStore).getBookFilesCoreForBook(book.ID)
	require.NoError(t, err)
	require.Len(t, files, len(want))
	require.Len(t, core, len(want))
	for i := range want {
		require.Equal(t, want[i], filepath.Base(files[i].FilePath))
		require.Equal(t, want[i], filepath.Base(core[i].FilePath))
	}
}

// file: internal/books/store/bookfile_hash_duration_test.go
// guid: 1a7c8f52-93de-4f6b-8b0c-5d2e6a9f4c31

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// A tag write changes a file's hash and size, not its length. The book's own
// length stays, even where the file's record holds another one (#6149).
func TestUpdateBookFileHashes_KeepsTheBooksLength(t *testing.T) {
	s, err := NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	book, err := s.CreateBook(&Book{Title: "B", FilePath: "/lib/b.m4b"})
	require.NoError(t, err)
	file := &BookFile{BookID: book.ID, FilePath: "/lib/b.m4b", FileHash: "h1", FileSize: 10, Duration: new(58_012)}
	require.NoError(t, s.CreateBookFile(file))
	length := func() (int, int64) {
		b, err := s.GetBookByID(book.ID)
		require.NoError(t, err)
		return *b.Duration, *b.FileSize
	}
	sum, _ := length()
	require.Equal(t, 58_012, sum)
	_, err = s.ModifyBook(book.ID, func(b *Book) error { b.Duration = new(58_408); return nil })
	require.NoError(t, err)

	require.NoError(t, s.UpdateBookFileHashes(file.ID, "h1", "full", "h2", 12))
	dur, size := length()
	require.Equal(t, 58_408, dur)
	require.Equal(t, int64(12), size)

	// A book without a length still gets one.
	_, err = s.ModifyBook(book.ID, func(b *Book) error { b.Duration = nil; return nil })
	require.NoError(t, err)
	require.NoError(t, s.UpdateBookFileHashes(file.ID, "h1", "full", "h3", 13))
	dur, _ = length()
	require.Equal(t, 58_012, dur)
}

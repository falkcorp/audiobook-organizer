// file: internal/fileops/book_file_hash_recorder_test.go
// guid: 0d9a6c20-bc65-4de1-b8dd-20d2057d7247

package fileops

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/stretchr/testify/require"
)

// A rewrite outside WriteTagsSafe (a remux, a transcode) must leave the row and
// its book with the length of the bytes now on disk, beside their hash.
func TestRecordRewrite_RecordsTheNewSize(t *testing.T) {
	const before, after = "short", "a good deal longer than before"
	for name, record := range map[string]func(s *database.PebbleStore, id, path string) error{
		"RecordRewrite": func(s *database.PebbleStore, _, path string) error {
			return RecordRewrite(s, path, func() error { return os.WriteFile(path, []byte(after), 0o644) })
		},
		"RecordCurrentHashes": func(s *database.PebbleStore, id, path string) error {
			if err := os.WriteFile(path, []byte(after), 0o644); err != nil {
				return err
			}
			return RecordCurrentHashes(s, id, path)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := database.NewPebbleStore(t.TempDir())
			require.NoError(t, err)
			defer s.Close()
			path := filepath.Join(t.TempDir(), "01.m4b")
			require.NoError(t, os.WriteFile(path, []byte(before), 0o644))
			book, err := s.CreateBook(&database.Book{Title: "Rewritten"})
			require.NoError(t, err)
			require.NoError(t, s.CreateBookFile(&database.BookFile{
				BookID: book.ID, FilePath: path, FileHash: "old", FileSize: int64(len(before)), Duration: database.Secs(60),
			}))
			rows, err := s.GetBookFiles(book.ID)
			require.NoError(t, err)
			require.Len(t, rows, 1)

			require.NoError(t, record(s, rows[0].ID, path))

			rows, err = s.GetBookFiles(book.ID)
			require.NoError(t, err)
			require.Len(t, rows, 1)
			want, err := filehash.BookFileHash(path)
			require.NoError(t, err)
			require.Equal(t, want, rows[0].FileHash)
			require.EqualValues(t, len(after), rows[0].FileSize)
			b, err := s.GetBookByID(book.ID)
			require.NoError(t, err)
			require.NotNil(t, b.FileSize)
			require.EqualValues(t, len(after), *b.FileSize)
		})
	}
}

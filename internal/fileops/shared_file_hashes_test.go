// file: internal/fileops/shared_file_hashes_test.go
// guid: cfcac8ac-330b-4a4d-9f3d-f07b4860b6f2

package fileops

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/stretchr/testify/require"
)

// Two books can list the same file. A write changes the bytes both rows
// describe, so both must get the new hash and size: a row left behind reads as
// "this file was replaced" and nothing later corrects it. A row at another path
// is untouched.
func TestWritesRecordHashesOnEveryRowOfTheFile(t *testing.T) {
	const before, after = "short", "a good deal longer than before"
	write := func(p string) error { return os.WriteFile(p, []byte(after), 0o644) }
	for name, rewrite := range map[string]func(s *database.PebbleStore, id, path string) error{
		"WriteTagsSafe": func(s *database.PebbleStore, id, path string) error {
			_, _, err := WriteTagsSafe(path, write, WriteTagsSafeOptions{BookFileID: id, Store: s})
			return err
		},
		"RecordRewrite": func(s *database.PebbleStore, _, path string) error {
			return RecordRewrite(s, path, func() error { return write(path) })
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, err := database.NewPebbleStore(t.TempDir())
			require.NoError(t, err)
			defer s.Close()
			path := filepath.Join(t.TempDir(), "01.bin")
			require.NoError(t, os.WriteFile(path, []byte(before), 0o644))
			pre, err := filehash.BookFileHash(path)
			require.NoError(t, err)

			addRow := func(title, p string) database.BookFile {
				b, err := s.CreateBook(&database.Book{Title: title})
				require.NoError(t, err)
				require.NoError(t, s.CreateBookFile(&database.BookFile{
					BookID: b.ID, FilePath: p, FileHash: pre, FileSize: int64(len(before)),
				}))
				rows, err := s.GetBookFiles(b.ID)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				return rows[0]
			}
			first := addRow("First", path)
			second := addRow("Second", path)
			other := addRow("Other", path+".other")

			require.NoError(t, rewrite(s, first.ID, path))

			post, err := filehash.BookFileHash(path)
			require.NoError(t, err)
			for _, want := range []struct {
				row  database.BookFile
				hash string
				size int
			}{{first, post, len(after)}, {second, post, len(after)}, {other, pre, len(before)}} {
				rows, err := s.GetBookFiles(want.row.BookID)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, want.hash, rows[0].FileHash)
				require.EqualValues(t, want.size, rows[0].FileSize)
			}
		})
	}
}

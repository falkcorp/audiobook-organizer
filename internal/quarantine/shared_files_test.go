// file: internal/quarantine/shared_files_test.go
// guid: 818c9d7a-68a7-439f-8911-6521f68677b4

package quarantine

import (
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

// A book is not quarantined while another book uses one of its files, and the
// refusal leaves the files, both books and the history as they were.
func TestQuarantine_RefusesAFileAnotherBookUses(t *testing.T) {
	for _, tc := range []struct {
		name   string
		folder bool
		share  func(t *testing.T, store *database.PebbleStore, files []string)
	}{
		{"a row of a folder book's file", true, func(t *testing.T, s *database.PebbleStore, f []string) {
			seedBook(t, s, filepath.Join(filepath.Dir(f[1]), "other"), f[1:2])
		}},
		{"a row of a file book's other file", false, func(t *testing.T, s *database.PebbleStore, f []string) {
			seedBook(t, s, filepath.Join(filepath.Dir(f[1]), "other"), f[1:2])
		}},
		{"only the other book's own path", false, func(t *testing.T, s *database.PebbleStore, f []string) {
			seedBook(t, s, f[0], nil)
		}},
		{"the same folder", true, func(t *testing.T, s *database.PebbleStore, f []string) {
			seedBook(t, s, filepath.Dir(f[0]), nil)
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			qs, store, root := newTestService(t)
			files := srcThree(root)
			for _, f := range files {
				writeAudio(t, f, filepath.Base(f))
			}
			path := files[0]
			if tc.folder {
				path = filepath.Dir(path)
			}
			book := seedBook(t, store, path, files)
			tc.share(t, store, files)

			require.ErrorIs(t, qs.QuarantineBook(book.ID, "bad"), ErrFileShared)

			for _, f := range files {
				require.FileExists(t, f)
			}
			got, err := store.GetBookByID(book.ID)
			require.NoError(t, err)
			require.Nil(t, got.QuarantinedAt)
			require.Equal(t, path, got.FilePath)
			history, err := store.GetBookPathHistory(book.ID)
			require.NoError(t, err)
			_, journaled := latestChange(history, changeQuarantine)
			require.False(t, journaled)
		})
	}
}

// A book in the trash that shares the files does not hold the move up.
func TestQuarantine_TrashedSharerDoesNotBlock(t *testing.T) {
	qs, store, root := newTestService(t)
	files := srcThree(root)
	for _, f := range files {
		writeAudio(t, f, filepath.Base(f))
	}
	book := seedBook(t, store, filepath.Dir(files[0]), files)
	other := seedBook(t, store, filepath.Join(root, "other"), files)
	yes := true
	_, err := store.ModifyBook(other.ID, func(b *database.Book) error { b.MarkedForDeletion = &yes; return nil })
	require.NoError(t, err)

	require.NoError(t, qs.QuarantineBook(book.ID, "bad"))
	require.NoFileExists(t, files[0])
}

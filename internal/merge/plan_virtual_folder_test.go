// file: internal/merge/plan_virtual_folder_test.go
// guid: 0c19305a-8801-457d-a40b-b0c6737e73be

package merge

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A book whose path is a folder and that has no file rows cannot be combined:
// its path is not a file, and a row made from it would record the folder as the
// book's audio. The combine refuses before it journals anything, whichever side
// the folder book is on.
func TestCombineBooks_FolderBookWithoutRowsRefusesBeforeJournaling(t *testing.T) {
	for _, tc := range []struct {
		name           string
		folderSurvives bool
	}{{"folder book absorbed", false}, {"folder book survives", true}} {
		t.Run(tc.name, func(t *testing.T) {
			store := setupTestStore(t)
			dir := t.TempDir()
			folder := filepath.Join(dir, "Vol. 1")
			require.NoError(t, os.MkdirAll(folder, 0o755))
			file := filepath.Join(dir, "part.mp3")
			require.NoError(t, os.WriteFile(file, []byte("audio"), 0o644))

			mk := func(title, path string) *database.Book {
				b, err := store.CreateBook(&database.Book{ID: ulid.Make().String(), Title: title, FilePath: path})
				require.NoError(t, err)
				return b
			}
			folderBook, fileBook := mk("Folder book", folder), mk("File book", file)
			survivor, absorbed := fileBook, folderBook
			if tc.folderSurvives {
				survivor, absorbed = folderBook, fileBook
			}

			ms := NewService(store)
			_, err := ms.CombineBooks([]string{survivor.ID, absorbed.ID}, survivor.ID, nil)
			require.ErrorIs(t, err, ErrFolderWithoutFileRows)
			var incomplete *CombineIncompleteError
			assert.False(t, errors.As(err, &incomplete))

			journals, err := ms.ListCombineJournals(0)
			require.NoError(t, err)
			assert.Empty(t, journals)
			assert.False(t, viewBook(t, store, absorbed.ID).SoftDel)
			for _, b := range []*database.Book{survivor, absorbed} {
				rows, err := store.GetBookFiles(b.ID)
				require.NoError(t, err)
				assert.Empty(t, rows)
			}
		})
	}
}

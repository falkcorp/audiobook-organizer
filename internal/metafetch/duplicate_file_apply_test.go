// file: internal/metafetch/duplicate_file_apply_test.go
// guid: f2f00814-dbaf-49f1-bb1e-bc48503eb7d0

package metafetch

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type pairSpy struct{ pairs [][2]string }

func (s *pairSpy) OnCollision(bookID, occupantPath string) {
	s.pairs = append(s.pairs, [2]string{bookID, occupantPath})
}

// Issue 6173: a matched book whose file the library already has under another
// book gets no library copy. The result names that book, the book's activity
// says so, and the pair goes to the duplicates list.
func TestApplyFileWork_SaysTheBookIsADuplicateAndOfWhich(t *testing.T) {
	store, book, libRoot, sources := libraryCopyFixture(t)
	store.WaitForWarmup()
	hash := "same-bytes"
	require.NoError(t, os.Remove(sources[1]))
	rows, err := store.GetBookFiles(book.ID)
	require.NoError(t, err)
	for _, r := range rows {
		if r.FilePath == sources[1] {
			require.NoError(t, store.DeleteBookFile(r.ID))
		}
	}
	_, err = store.ModifyBook(book.ID, func(b *database.Book) error { b.FilePath, b.FileHash = sources[0], &hash; return nil })
	require.NoError(t, err)
	held := filepath.Join(libRoot, "Somebody", "Kept.mp3")
	require.NoError(t, os.MkdirAll(filepath.Dir(held), 0o755))
	require.NoError(t, os.WriteFile(held, []byte("a"), 0o600))
	other, err := store.CreateBook(&database.Book{Title: "Kept", Format: "mp3", FilePath: held, FileHash: &hash})
	require.NoError(t, err)

	svc, spy := NewService(store), &pairSpy{}
	svc.SetOrganizeHooks(spy)
	acts := &capturingActivityStore{}
	svc.SetActivityService(activity.NewService(acts))

	err = svc.FinishApplyFileWork(context.Background(), book.ID, "", true, true, Interactive, nil)

	var dup *organizer.DuplicateFileError
	require.ErrorAs(t, err, &dup)
	require.Equal(t, other.ID, dup.DuplicateID)
	require.Contains(t, err.Error(), "Kept")
	require.Equal(t, [][2]string{{book.ID, held}}, spy.pairs)
	require.Len(t, acts.entries, 1)
	require.Equal(t, "duplicate_file", acts.entries[0].Type)
	require.Equal(t, book.ID, acts.entries[0].BookID)
	require.Contains(t, acts.entries[0].Summary, "Kept")
}

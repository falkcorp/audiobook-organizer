// file: internal/metafetch/book_copies_test.go
// guid: a0cea9cc-0287-458a-983b-1427d5e942f2

package metafetch

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
)

// twoCopies is a book whose path is path.mp3 and whose only record names
// recorded.mp3 (issue 6069).
func (f *editedBookFixture) twoCopies(t *testing.T, title string) *database.Book {
	t.Helper()
	b := f.book(t, title, "recorded.mp3")
	b, err := f.store.ModifyBook(b.ID, func(row *database.Book) error {
		row.FilePath = filepath.Join(f.dir, "path.mp3")
		return nil
	})
	require.NoError(t, err)
	return b
}

func (f *editedBookFixture) written(t *testing.T, id string) bool {
	t.Helper()
	b, err := f.store.GetBookByID(id)
	require.NoError(t, err)
	return b.LastWrittenAt != nil
}

func TestWriteBack_WritesBothCopiesOfABook(t *testing.T) {
	f := newEditedBookFixture(t, "path.mp3", "recorded.mp3")
	b := f.twoCopies(t, "Hush")

	n, err := f.svc.WriteBackMetadataForBook(b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, 2, n)
	require.Equal(t, []string{"path.mp3", "recorded.mp3"}, f.w.files())
	require.Equal(t, "Hush", f.w.byFile["recorded.mp3"]["title"])
	require.True(t, f.written(t, b.ID))
}

// A book is not written while its recorded file, or the second copy, is stale.
func TestWriteBack_OneFailedCopyKeepsTheBookPending(t *testing.T) {
	for _, bad := range []string{"path.mp3", "recorded.mp3"} {
		t.Run(bad, func(t *testing.T) {
			f := newEditedBookFixture(t, "path.mp3", "recorded.mp3")
			b := f.twoCopies(t, "Hush")
			f.w.fail[bad] = errors.New("disk full")

			_, err := f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
			require.Error(t, err)
			require.False(t, f.written(t, b.ID))
		})
	}
}

// The file at the book's path is another book's when that one records it.
func TestWriteBack_LeavesAnotherBooksFileAtThePathAlone(t *testing.T) {
	f := newEditedBookFixture(t, "path.mp3", "recorded.mp3")
	b := f.twoCopies(t, "Hush")
	f.book(t, "Year One", "path.mp3")

	_, err := f.svc.WriteBackMetadataForBook(b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, []string{"recorded.mp3"}, f.w.files())
	require.True(t, f.written(t, b.ID))
}

func TestWriteBack_CopiesAreRefusedWhileOwnersAreUnknown(t *testing.T) {
	f := newEditedBookFixture(t, "path.mp3", "recorded.mp3")
	b := f.twoCopies(t, "Hush")
	f.svc.db = ownersUnknownStore{f.svc.db}

	_, err := f.svc.WriteBackMetadataForBook(b.ID, Interactive)
	require.ErrorIs(t, err, database.ErrBookFilesAtPathUnavailable)
	require.Empty(t, f.w.files())
	require.False(t, f.written(t, b.ID))
}

// With one of the two files gone, the other is the book's file.
func TestWriteBack_WritesTheCopyThatIsOnDisk(t *testing.T) {
	for _, there := range []string{"path.mp3", "recorded.mp3"} {
		t.Run(there, func(t *testing.T) {
			f := newEditedBookFixture(t, there)
			b := f.twoCopies(t, "Hush")

			_, err := f.svc.WriteBackMetadataForBook(b.ID, Interactive)
			require.NoError(t, err)
			require.Equal(t, []string{there}, f.w.files())

			rows, err := f.store.GetBookFiles(b.ID)
			require.NoError(t, err)
			require.Equal(t, filepath.Join(f.dir, there), RecordedFile(b, rows))
		})
	}
}

// A path that is a symlink to the recorded file is the same file.
func TestWriteBack_SymlinkedPathIsOneFile(t *testing.T) {
	f := newEditedBookFixture(t, "recorded.mp3")
	require.NoError(t, os.Symlink(filepath.Join(f.dir, "recorded.mp3"), filepath.Join(f.dir, "path.mp3")))
	b := f.twoCopies(t, "Hush")

	_, err := f.svc.WriteBackMetadataForBook(b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, []string{"recorded.mp3"}, f.w.files())
}

func TestWriteBack_SelectedRecordWritesOnlyItsFile(t *testing.T) {
	f := newEditedBookFixture(t, "path.mp3", "recorded.mp3")
	b := f.twoCopies(t, "Hush")
	rows, err := f.store.GetBookFiles(b.ID)
	require.NoError(t, err)

	_, err = f.svc.WriteBackMetadataForBook(b.ID, Interactive, []string{rows[0].ID})
	require.NoError(t, err)
	require.Equal(t, []string{"recorded.mp3"}, f.w.files())
	require.False(t, f.written(t, b.ID))
}

// A linked copy with two files of its own gets both written too.
func TestWriteBack_WritesBothCopiesOfALinkedCopy(t *testing.T) {
	f := newEditedBookFixture(t, "main.mp3", "path.mp3", "recorded.mp3")
	linked := f.twoCopies(t, "Hush")
	main := f.book(t, "Hush", "main.mp3")
	for _, id := range []string{linked.ID, main.ID} {
		_, err := f.store.ModifyBook(id, func(row *database.Book) error { row.VersionGroupID = new("vg-hush"); return nil })
		require.NoError(t, err)
	}

	_, err := f.svc.WriteBackMetadataForBook(main.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, []string{"main.mp3", "path.mp3", "recorded.mp3"}, f.w.files())
}

// A held book's second copy is held as well: another book that would write it
// is left alone.
func TestWriteBackHeld_CoversTheSecondCopy(t *testing.T) {
	f := newEditedBookFixture(t, "path.mp3", "recorded.mp3")
	held := f.twoCopies(t, "Hush")
	other := f.book(t, "Year One", "path.mp3")
	require.NoError(t, f.store.AddBookTag(held.ID, policy.TagNoWriteback))

	got, err := f.svc.WriteBackHeld(other.ID)
	require.NoError(t, err)
	require.True(t, got)
}

// Two linked entries can name one file. When one's rename moved it, the other
// has no file left to write, which must not keep the first one pending.
func TestWriteBack_LinkedCopyWithoutAFileDoesNotFailTheBook(t *testing.T) {
	for name, recorded := range map[string]bool{"with a record": true, "without one": false} {
		t.Run(name, func(t *testing.T) {
			f := newEditedBookFixture(t, "moved.mp3")
			main := f.book(t, "Hush", "moved.mp3")
			linked := f.book(t, "Hush", "old.mp3")
			if !recorded {
				rows, err := f.store.GetBookFiles(linked.ID)
				require.NoError(t, err)
				require.NoError(t, f.store.DeleteBookFile(rows[0].ID))
			}
			for id, file := range map[string]string{linked.ID: "old.mp3", main.ID: "moved.mp3"} {
				_, err := f.store.ModifyBook(id, func(row *database.Book) error {
					row.FilePath, row.VersionGroupID = filepath.Join(f.dir, file), new("vg-hush")
					return nil
				})
				require.NoError(t, err)
			}
			f.w.fail["old.mp3"] = os.ErrNotExist

			_, err := f.svc.WriteBackMetadataForBook(main.ID, Interactive)
			require.NoError(t, err)
			require.True(t, f.written(t, main.ID))
			require.False(t, f.written(t, linked.ID))
		})
	}
}

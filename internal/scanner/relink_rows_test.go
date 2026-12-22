// file: internal/scanner/relink_rows_test.go
// guid: d1b0a7c4-52e9-4f3a-8c67-1e94b2f6a035

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

func (f *holdFixture) addRow(id, bookID, path string, missing bool) {
	f.t.Helper()
	require.NoError(f.t, f.store.CreateBookFile(&database.BookFile{ID: id, BookID: bookID, FilePath: path,
		Format: "mp3", FileSize: 5, Duration: database.Secs(60), Missing: missing}))
}

func (f *holdFixture) rowPaths(bookID string) map[string]database.BookFile {
	f.t.Helper()
	rows, err := f.store.GetBookFiles(bookID)
	require.NoError(f.t, err)
	out := map[string]database.BookFile{}
	for _, r := range rows {
		out[r.ID] = r
	}
	return out
}

func (f *holdFixture) storedAt(path string) *database.Book {
	f.t.Helper()
	b, err := f.store.CreateBook(&database.Book{Title: "Stored Title", FilePath: path, Format: "mp3"})
	require.NoError(f.t, err)
	return b
}

// A tagged file that moved takes its file record with it. The relink used to
// move only the book's path, and every later scan stops at a book that already
// has rows, so the record named the old path for good.
func TestRelink_MovedFileTakesItsRowAlong(t *testing.T) {
	f := newHoldFixture(t)
	old := filepath.Join(f.root, "old", "book.mp3")
	b := f.storedAt(old)
	f.addRow("r1", b.ID, old, true)
	moved := f.write("new/renamed.mp3", "bytes")

	_, err := saveBookToDatabase(context.Background(), &Book{Title: "Stored Title", FilePath: moved, Format: ".mp3", BookOrganizerID: b.ID})
	require.NoError(t, err)

	require.Equal(t, moved, f.byID(b.ID).FilePath)
	rows := f.rowPaths(b.ID)
	require.Len(t, rows, 1)
	require.Equal(t, moved, rows["r1"].FilePath)
	require.False(t, rows["r1"].Missing)
}

// A multi-file book's rows follow by file name; a row with no counterpart, and
// a file another book has a row for, are left alone.
func TestRelink_MultiFileRowsFollowByName(t *testing.T) {
	f := newHoldFixture(t)
	oldDir := filepath.Join(f.root, "old")
	b := f.storedAt(oldDir)
	f.addRow("r1", b.ID, filepath.Join(oldDir, "01.mp3"), false)
	f.addRow("r2", b.ID, filepath.Join(oldDir, "02.mp3"), false)
	f.addRow("r3", b.ID, filepath.Join(oldDir, "03.mp3"), false)
	one, two := f.write("new/01.mp3", "one.."), f.write("new/02.mp3", "two..")

	require.NoError(t, moveRowsWithRelink(b.ID, []string{one, two}))

	rows := f.rowPaths(b.ID)
	require.Equal(t, one, rows["r1"].FilePath)
	require.Equal(t, two, rows["r2"].FilePath)
	require.Equal(t, filepath.Join(oldDir, "03.mp3"), rows["r3"].FilePath)
}

func TestRelink_FileHeldByAnotherBookIsNotTaken(t *testing.T) {
	f := newHoldFixture(t)
	old := filepath.Join(f.root, "old", "book.mp3")
	b := f.storedAt(old)
	f.addRow("r1", b.ID, old, false)
	held := f.write("new/book.mp3", "bytes")
	other := f.storedAt(filepath.Join(f.root, "other"))
	f.addRow("o1", other.ID, held, false)

	require.NoError(t, moveRowsWithRelink(b.ID, []string{held}))
	require.Equal(t, old, f.rowPaths(b.ID)["r1"].FilePath)
}

// A second copy carrying the same organizer ID is not a move: the book's own
// file is still where the book says it is. The relink used to repoint the book
// at whichever copy was scanned last (5,960 times for one prod book).
func TestRelink_CopyDoesNotMoveTheBook(t *testing.T) {
	f := newHoldFixture(t)
	home := f.write("home/book.mp3", "bytes")
	b := f.storedAt(home)
	f.addRow("r1", b.ID, home, false)
	dup := f.write("copy/book.mp3", "other bytes")
	before := f.counts()

	skip, err := saveBookToDatabase(context.Background(), &Book{Title: "Stored Title", FilePath: dup, Format: ".mp3", BookOrganizerID: b.ID})
	require.ErrorIs(t, err, errFileOwnedByOtherBook)
	require.NotNil(t, skip)
	require.Equal(t, []string{b.ID}, skip.Owners)

	require.Equal(t, home, f.byID(b.ID).FilePath)
	require.Equal(t, home, f.rowPaths(b.ID)["r1"].FilePath)
	require.Equal(t, before, f.counts())
}

// A copy that already has a book of its own at its path is a rescan of THAT
// book, whatever its tag names.
func TestRelink_CopyWithItsOwnBookIsItsOwnRescan(t *testing.T) {
	f := newHoldFixture(t)
	home := f.write("home/book.mp3", "bytes")
	b := f.storedAt(home)
	f.addRow("r1", b.ID, home, false)
	dup := f.write("copy/book.mp3", "other bytes")
	own := f.storedAt(dup)
	f.addRow("r2", own.ID, dup, false)

	_, err := saveBookToDatabase(context.Background(), &Book{Title: "Stored Title", FilePath: dup, Format: ".mp3", BookOrganizerID: b.ID})
	require.NoError(t, err)
	require.Equal(t, home, f.byID(b.ID).FilePath)
	require.Equal(t, dup, f.byID(own.ID).FilePath)
}

// A book an earlier scan pointed at the copy goes back to the file its record
// describes, and then stays there.
func TestRelink_BookReturnsToItsRecordedFile(t *testing.T) {
	f := newHoldFixture(t)
	home := f.write("home/book.mp3", "bytes")
	dup := f.write("copy/book.mp3", "other bytes")
	b := f.storedAt(dup)
	f.addRow("r1", b.ID, home, false)
	scan := func(p string) error {
		_, err := saveBookToDatabase(context.Background(), &Book{Title: "Stored Title", FilePath: p, Format: ".mp3", BookOrganizerID: b.ID})
		return err
	}

	require.NoError(t, scan(home))
	require.Equal(t, home, f.byID(b.ID).FilePath)
	require.ErrorIs(t, scan(dup), errFileOwnedByOtherBook)
	require.Equal(t, home, f.byID(b.ID).FilePath)
}

// "Cannot tell" is not "gone": a stored path that fails to stat for any other
// reason fails the save closed instead of moving the book.
func TestRelink_UnreadableStoredPathFailsClosed(t *testing.T) {
	f := newHoldFixture(t)
	blocker := f.write("file", "x")
	b := f.storedAt(filepath.Join(blocker, "under-a-file.mp3")) // ENOTDIR
	_, serr := os.Stat(b.FilePath)
	require.False(t, os.IsNotExist(serr))
	moved := f.write("new/book.mp3", "bytes")

	_, err := saveBookToDatabase(context.Background(), &Book{Title: "Stored Title", FilePath: moved, Format: ".mp3", BookOrganizerID: b.ID})
	require.Error(t, err)
	require.Equal(t, filepath.Join(blocker, "under-a-file.mp3"), f.byID(b.ID).FilePath)
}

// file: internal/plugins/maintenance/repoint_book_file_rows_swap_test.go
// guid: 8ceae2cf-5ab6-4b33-82a4-733a72b03a87

package maintenance

import (
	"errors"
	"os"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

const rbfHolderRow = "01RBFHOLD0000000000000000AE"

// newRBFSwapFixture is a listed book that plays an iTunes file, and a hidden one
// whose row and own path hold the library's copy of it.
func newRBFSwapFixture(t *testing.T) (rbfFixture, rbfRepoint, string) {
	t.Helper()
	itunes, library := rbfMP3(20, 'a', 0x55), rbfMP3(90, 'b', 0x55)
	f, it, path := newRBFITunesFixture(t, itunes, library)
	yes, no, state := true, false, "organized"
	_, err := f.s.ModifyBook(f.book, func(b *database.Book) error {
		b.IsPrimaryVersion, b.LibraryState, b.FilePath = &yes, &state, path
		return nil
	})
	require.NoError(t, err)
	_, err = f.s.CreateBook(&database.Book{ID: rbfOtherBook, Title: "The hidden one", FilePath: f.newPath,
		IsPrimaryVersion: &no, LibraryState: &state})
	require.NoError(t, err)
	require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: rbfHolderRow, BookID: rbfOtherBook, FilePath: f.newPath,
		Duration: database.Secs(600), FileSize: int64(len(library)), FileHash: "holder-hash"}))
	it.MoveBookPath = true
	it.SwapWithRowID, it.SwapWithBookID = rbfHolderRow, rbfOtherBook
	return f, it, path
}

func rbfRowAt(t *testing.T, f rbfFixture, book, row string) *database.BookFile {
	t.Helper()
	got, err := f.s.GetBookFileByID(book, row)
	require.NoError(t, err)
	require.NotNil(t, got)
	return got
}

// requireRBFHeld checks which file each row and book names, and that the path
// index answers each file with its one holder.
func requireRBFHeld(t *testing.T, f rbfFixture, listed, hidden string) {
	t.Helper()
	require.Equal(t, listed, rbfRowAt(t, f, f.book, f.row).FilePath)
	require.Equal(t, hidden, rbfRowAt(t, f, rbfOtherBook, rbfHolderRow).FilePath)
	for path, row := range map[string]string{listed: f.row, hidden: rbfHolderRow} {
		got, err := f.s.GetBookFileByPath(path)
		require.NoError(t, err)
		require.NotNil(t, got)
		require.Equal(t, row, got.ID)
	}
	for book, path := range map[string]string{f.book: listed, rbfOtherBook: hidden} {
		b, err := f.s.GetBookByID(book)
		require.NoError(t, err)
		require.Equal(t, path, b.FilePath)
	}
}

func TestRepointSwap_TradesFilesAndUndoes(t *testing.T) {
	f, it, itunes := newRBFSwapFixture(t)
	holder := rbfRowAt(t, f, rbfOtherBook, rbfHolderRow)

	rep := runRBF(t, f.s, false, nil, it)
	require.Equal(t, 1, rep.Planned, rep.Repoints[0].Reason)
	require.Equal(t, rbfHolderRow, rep.Repoints[0].SwapRowID)
	require.Equal(t, "The hidden one", rep.Repoints[0].SwapBookTitle)
	require.Len(t, rep.Before, 2)
	requireRBFHeld(t, f, itunes, f.newPath)

	rep = runRBF(t, f.s, true, &opIDReporter{id: rbfUndoneRun}, it)
	require.Equal(t, 1, rep.Repointed, rep.Repoints[0].Reason+rep.Repoints[0].Error)
	require.Empty(t, rep.Repoints[0].Error)
	requireRBFHeld(t, f, f.newPath, itunes)
	moved := rbfRowAt(t, f, rbfOtherBook, rbfHolderRow)
	info, err := os.Stat(itunes)
	require.NoError(t, err)
	require.Equal(t, info.Size(), moved.FileSize)
	require.NotEqual(t, holder.FileHash, moved.FileHash)
	require.Equal(t, holder.Duration, moved.Duration)

	for _, half := range []string{f.row, rbfHolderRow} {
		rep = runRBFUndo(t, f.s, true, rbfUndoRun, rbfUndoneRun, half)
		require.Equal(t, 1, rep.Refused)
		require.Contains(t, rep.Repoints[0].Reason, "must be put back with it")
	}
	requireRBFHeld(t, f, f.newPath, itunes)

	// Named in the unsafe order on purpose.
	rep = runRBFUndo(t, f.s, true, rbfUndoRun, rbfUndoneRun, rbfHolderRow, f.row)
	require.Equal(t, 2, rep.Undone, rep.Repoints)
	require.Equal(t, f.row, rep.Repoints[0].RowID, "the library file is freed first")
	requireRBFHeld(t, f, itunes, f.newPath)
	require.Equal(t, holder.FileHash, rbfRowAt(t, f, rbfOtherBook, rbfHolderRow).FileHash)
}

func TestRepointSwap_TakesTheFileFromATrashedEntry(t *testing.T) {
	f, it, itunes := newRBFSwapFixture(t)
	_, err := f.s.ModifyBook(rbfOtherBook, func(b *database.Book) error {
		yes := true
		b.IsPrimaryVersion, b.MarkedForDeletion = &yes, &yes
		return nil
	})
	require.NoError(t, err)
	rep := runRBF(t, f.s, true, nil, it)
	require.Equal(t, 1, rep.Repointed, rep.Repoints[0].Reason+rep.Repoints[0].Error)
	requireRBFHeld(t, f, f.newPath, itunes)
}

const rbfThirdRow = "01RBFTHIRD00000000000000AG"

// rbfThirdEntry adds an entry whose row also records path.
func rbfThirdEntry(t *testing.T, f rbfFixture, path string, listed bool) {
	t.Helper()
	state, book := "organized", "01RBFTHIRDBOOK000000000000"
	_, err := f.s.CreateBook(&database.Book{ID: book, Title: "A third one", FilePath: path, IsPrimaryVersion: &listed, LibraryState: &state})
	require.NoError(t, err)
	require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: rbfThirdRow, BookID: book, FilePath: path}))
}

// The iTunes file already had the row of another hidden entry beside the listed
// book's: that one stays, whichever row the path index answers with.
func TestRepointSwap_LeavesOtherHiddenEntriesOnTheITunesFile(t *testing.T) {
	f, it, itunes := newRBFSwapFixture(t)
	rbfThirdEntry(t, f, itunes, false)
	check := func(listed, hidden string) {
		t.Helper()
		require.Equal(t, listed, rbfRowAt(t, f, f.book, f.row).FilePath)
		require.Equal(t, hidden, rbfRowAt(t, f, rbfOtherBook, rbfHolderRow).FilePath)
		third, err := f.s.GetBookFileByID("01RBFTHIRDBOOK000000000000", rbfThirdRow)
		require.NoError(t, err)
		require.Equal(t, itunes, third.FilePath)
		for _, path := range []string{listed, hidden} {
			got, err := f.s.GetBookFileByPath(path)
			require.NoError(t, err)
			require.NotNil(t, got, path)
			require.Equal(t, path, got.FilePath)
		}
	}

	rep := runRBF(t, f.s, true, &opIDReporter{id: rbfUndoneRun}, it)
	require.Equal(t, 1, rep.Repointed, rep.Repoints[0].Reason+rep.Repoints[0].Error)
	require.Contains(t, rep.Repoints[0].Warnings, "1 row(s) of other hidden or trashed entries also record the iTunes file; they are left unchanged")
	check(f.newPath, itunes)
	lib, err := f.s.GetBookFileByPath(f.newPath)
	require.NoError(t, err)
	require.Equal(t, f.row, lib.ID)

	rep = runRBFUndo(t, f.s, true, rbfUndoRun, rbfUndoneRun, f.row, rbfHolderRow)
	require.Equal(t, 2, rep.Undone, rep.Repoints)
	check(itunes, f.newPath)
}

func TestRepointSwap_Refusals(t *testing.T) {
	modifyBook := func(t *testing.T, f rbfFixture, id string, fn func(*database.Book)) {
		_, err := f.s.ModifyBook(id, func(b *database.Book) error { fn(b); return nil })
		require.NoError(t, err)
	}
	for name, tc := range map[string]struct {
		change func(t *testing.T, f rbfFixture, it *rbfRepoint, itunes string)
		reason string
	}{
		"not asked for": {func(_ *testing.T, _ rbfFixture, it *rbfRepoint, _ string) {
			it.SwapWithRowID, it.SwapWithBookID, it.MoveBookPath = "", "", false
		}, "owned by row"},
		"half named":         {func(_ *testing.T, _ rbfFixture, it *rbfRepoint, _ string) { it.SwapWithBookID = "" }, "another book has file_path"},
		"without same audio": {func(_ *testing.T, _ rbfFixture, it *rbfRepoint, _ string) { it.SameAudioCopy = false }, "present on disk"},
		"another row named": {func(_ *testing.T, f rbfFixture, it *rbfRepoint, _ string) {
			it.SwapWithRowID = f.sibling
		}, "not by swap_with_row_id alone"},
		"the other entry is listed": {func(t *testing.T, f rbfFixture, _ *rbfRepoint, _ string) {
			modifyBook(t, f, rbfOtherBook, func(b *database.Book) { yes := true; b.IsPrimaryVersion = &yes })
		}, "is listed itself"},
		"the row's book is hidden": {func(t *testing.T, f rbfFixture, _ *rbfRepoint, _ string) {
			modifyBook(t, f, f.book, func(b *database.Book) { no := false; b.IsPrimaryVersion = &no })
		}, "is not listed"},
		"a second owner": {func(t *testing.T, f rbfFixture, _ *rbfRepoint, _ string) {
			require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: "01RBFSECOND00000000000000AF", BookID: rbfOtherBook, FilePath: f.newPath}))
		}, "not by swap_with_row_id alone"},
		"the other entry also has the iTunes file": {func(t *testing.T, f rbfFixture, _ *rbfRepoint, itunes string) {
			require.NoError(t, f.s.CreateBookFile(&database.BookFile{ID: "01RBFSECOND00000000000000AF", BookID: rbfOtherBook, FilePath: itunes}))
		}, "one of the two books"},
		"another listed book has the iTunes file": {func(t *testing.T, f rbfFixture, _ *rbfRepoint, itunes string) {
			rbfThirdEntry(t, f, itunes, true)
		}, "another listed book"},
		"other audio": {func(t *testing.T, f rbfFixture, _ *rbfRepoint, _ string) {
			writeRBFFile(t, f.newPath, rbfMP3(90, 'b', 0x56))
		}, "not proven to hold the same audio"},
	} {
		t.Run(name, func(t *testing.T) {
			f, it, itunes := newRBFSwapFixture(t)
			tc.change(t, f, &it, itunes)
			rep := runRBF(t, f.s, true, nil, it)
			require.Equal(t, 1, rep.Refused)
			require.Contains(t, rep.Repoints[0].Reason, tc.reason)
			require.Equal(t, itunes, rbfRowAt(t, f, f.book, f.row).FilePath)
			require.Equal(t, f.newPath, rbfRowAt(t, f, rbfOtherBook, rbfHolderRow).FilePath)
		})
	}
}

// rbfFailRowStore refuses the first write of one row, before anything is stored.
type rbfFailRowStore struct {
	*database.PebbleStore
	row    string
	failed bool
}

func (s *rbfFailRowStore) ModifyBookFile(book, row string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	if row == s.row && !s.failed {
		s.failed = true
		return nil, errors.Join(errRBFNothingWritten, errors.New("refused by the test"))
	}
	return s.PebbleStore.ModifyBookFile(book, row, fn)
}

func TestRepointSwap_AFailedHalfLeavesBothRowsAsTheyWere(t *testing.T) {
	for _, row := range []string{rbfRowID, rbfHolderRow} {
		f, it, itunes := newRBFSwapFixture(t)
		holder := rbfRowAt(t, f, rbfOtherBook, rbfHolderRow)
		rep := runRBF(t, &rbfFailRowStore{PebbleStore: f.s, row: row}, true, &opIDReporter{id: rbfUndoneRun}, it)
		require.Equal(t, 1, rep.Failed)
		require.Contains(t, rep.Repoints[0].Error, "refused by the test")
		requireRBFHeld(t, f, itunes, f.newPath)
		require.Equal(t, holder.FileHash, rbfRowAt(t, f, rbfOtherBook, rbfHolderRow).FileHash)

		rep = runRBFUndo(t, f.s, false, rbfUndoRun, rbfUndoneRun, f.row, rbfHolderRow)
		require.Equal(t, 2, rep.Refused, "no journal row claims a move that did not stand")
	}
}

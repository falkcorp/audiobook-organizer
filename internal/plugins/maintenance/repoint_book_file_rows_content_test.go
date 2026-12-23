// file: internal/plugins/maintenance/repoint_book_file_rows_content_test.go
// guid: 610bf93c-296b-4dd9-af8c-f1bceba18feb

package maintenance

import (
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// newRBFContentFixture is a single-file book whose row records the wrong file it
// was organized from: the file at its path has the recorded size and hash. The
// returned item names both contents.
func newRBFContentFixture(t *testing.T) (rbfFixture, rbfRepoint) {
	t.Helper()
	wrong := []byte("another book's audio")
	f := newRBFFixture(t, int64(len(wrong)), "")
	writeRBFFile(t, f.oldPath, wrong)
	wrongHash, err := filehash.BookFileHash(f.oldPath)
	require.NoError(t, err)
	_, err = f.s.ModifyBookFile(f.book, f.row, func(r *database.BookFile) error {
		r.FileHash, r.Missing = wrongHash, false
		return nil
	})
	require.NoError(t, err)
	setRBFBookPath(t, f, f.oldPath)
	it := f.item()
	it.ReplaceWrongFile, it.MoveBookPath = true, true
	it.NewFileHash, it.OldFileHash = f.contentHash, wrongHash
	return f, it
}

func setRBFBookPath(t *testing.T, f rbfFixture, path string) {
	t.Helper()
	_, err := f.s.ModifyBook(f.book, func(b *database.Book) error { b.FilePath = path; return nil })
	require.NoError(t, err)
}

func (f rbfFixture) bookPath(t *testing.T) string {
	t.Helper()
	b, err := f.s.GetBookByID(f.book)
	require.NoError(t, err)
	return b.FilePath
}

func TestRepointContentProof_MovesRowAndBookPathAndUndoes(t *testing.T) {
	f, it := newRBFContentFixture(t)
	before := f.storedRow(t)

	rep := runRBF(t, f.s, false, nil, it)
	require.Equal(t, 1, rep.Planned, rep.Repoints[0].Reason)
	require.True(t, rep.Repoints[0].BookPathMove)
	require.Equal(t, f.oldPath, f.storedRow(t).FilePath, "a preview writes nothing")
	require.Equal(t, f.oldPath, f.bookPath(t))

	rep = runRBF(t, f.s, true, &opIDReporter{id: rbfUndoneRun}, it)
	require.Equal(t, 1, rep.Repointed, rep.Repoints[0].Error)
	row := f.storedRow(t)
	require.Equal(t, f.newPath, row.FilePath)
	require.Equal(t, int64(len(f.content)), row.FileSize)
	require.Equal(t, f.contentHash, row.FileHash)
	require.Zero(t, row.Duration, "the length was the wrong file's")
	require.Equal(t, f.newPath, f.bookPath(t))
	require.FileExists(t, f.oldPath)

	rep = runRBFUndo(t, f.s, true, rbfUndoRun, rbfUndoneRun, f.row)
	require.Equal(t, 1, rep.Undone, rep.Repoints[0].Error)
	row = f.storedRow(t)
	require.Equal(t, f.oldPath, row.FilePath)
	require.Equal(t, before.FileSize, row.FileSize)
	require.Equal(t, before.Duration, row.Duration)
	require.Equal(t, f.oldPath, f.bookPath(t))

	rep = runRBFUndo(t, f.s, true, "01RBFOPREDO00000000000000Z", rbfUndoRun, f.row)
	require.Equal(t, 1, rep.Undone, rep.Repoints[0].Error)
	require.Equal(t, f.newPath, f.bookPath(t))
}

func TestRepointContentProof_MissingOldFileNeedsOnlyTheNewHash(t *testing.T) {
	f := newRBFFixture(t, 5, "recorded-from-another-tagging")
	it := f.item()
	it.NewFileHash = f.contentHash
	rep := runRBF(t, f.s, true, nil, it)
	require.Equal(t, 1, rep.Repointed, rep.Repoints[0].Reason+rep.Repoints[0].Error)
	require.Equal(t, int64(len(f.content)), f.storedRow(t).FileSize)
	require.NotEqual(t, f.newPath, f.bookPath(t), "the book's path moves only when asked")
}

func TestRepointContentProof_Refusals(t *testing.T) {
	for name, c := range map[string]struct {
		change func(t *testing.T, f rbfFixture, it *rbfRepoint)
		want   string
	}{
		"new file is other content": {func(_ *testing.T, _ rbfFixture, it *rbfRepoint) { it.NewFileHash = "other" }, "new_file_hash names"},
		"old file is other content": {func(_ *testing.T, _ rbfFixture, it *rbfRepoint) { it.OldFileHash = "other" }, "old_file_hash names"},
		"old file not named":        {func(_ *testing.T, _ rbfFixture, it *rbfRepoint) { it.OldFileHash = "" }, "needs old_file_hash"},
		"same content twice":        {func(_ *testing.T, _ rbfFixture, it *rbfRepoint) { it.OldFileHash = it.NewFileHash }, "same content"},
		"no new hash":               {func(_ *testing.T, _ rbfFixture, it *rbfRepoint) { it.NewFileHash = "" }, ""},
		"no replace flag":           {func(_ *testing.T, _ rbfFixture, it *rbfRepoint) { it.ReplaceWrongFile = false }, ""},
		"old file gone": {func(t *testing.T, f rbfFixture, _ *rbfRepoint) { require.NoError(t, os.Remove(f.oldPath)) },
			"only for a file present"},
		"book is at another path": {func(t *testing.T, f rbfFixture, _ *rbfRepoint) { setRBFBookPath(t, f, filepath.Dir(f.oldPath)) },
			"not the row's path"},
		"another book is at new_path": {func(t *testing.T, f rbfFixture, _ *rbfRepoint) {
			_, err := f.s.CreateBook(&database.Book{ID: rbfOtherBook, Title: "Other", FilePath: f.newPath})
			require.NoError(t, err)
		}, "another book has file_path"},
	} {
		t.Run(name, func(t *testing.T) {
			f, it := newRBFContentFixture(t)
			c.change(t, f, &it)
			before := f.bookPath(t)
			rep := runRBF(t, f.s, true, nil, it)
			require.Equal(t, rbfStatusRefused, rep.Repoints[0].Status)
			require.NotEmpty(t, rep.Repoints[0].Reason)
			require.Contains(t, rep.Repoints[0].Reason, c.want)
			require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
			require.Equal(t, before, f.bookPath(t))
		})
	}
}

// A book path changed after the repoint is not the run's to put back.
func TestRepointContentProof_UndoLeavesALaterBookPath(t *testing.T) {
	f, it := newRBFContentFixture(t)
	require.Equal(t, 1, runRBF(t, f.s, true, &opIDReporter{id: rbfUndoneRun}, it).Repointed)
	later := filepath.Join(f.root, "later.mp3")
	setRBFBookPath(t, f, later)
	rep := runRBFUndo(t, f.s, true, rbfUndoRun, rbfUndoneRun, f.row)
	require.Equal(t, 1, rep.Undone, rep.Repoints[0].Error)
	require.Contains(t, rep.Repoints[0].Warnings[len(rep.Repoints[0].Warnings)-1], "left as it is")
	require.Equal(t, f.oldPath, f.storedRow(t).FilePath)
	require.Equal(t, later, f.bookPath(t))
}

// A refused path move leaves no standing journal row.
func TestRBFMoveBookPath_RefusalLeavesNoJournal(t *testing.T) {
	f := newRBFFixture(t, 5, "-")
	err := rbfMoveBookPath(f.s, f.book, filepath.Join(f.root, "elsewhere"), f.newPath, rbfUndoneRun)
	require.ErrorIs(t, err, errRBFBookPathChanged)
	changes, err := f.s.GetOperationChanges(rbfUndoneRun)
	require.NoError(t, err)
	for _, c := range changes {
		require.False(t, c.ChangeType == undo.ChangeTypeBookPathUpdate && !c.Voided)
	}
}

// A row naming a wrong file in the iTunes tree may leave the tree only when the
// caller names both contents; nothing may be pointed into it.
func TestRepointContentProof_RowLeavesTheITunesTree(t *testing.T) {
	f, it := newRBFContentFixture(t)
	it.MoveBookPath = false
	wrong, err := os.ReadFile(f.oldPath)
	require.NoError(t, err)
	itunes := filepath.Join(f.root, "books", "itunes", "Author", "01.mp3")
	writeRBFFile(t, itunes, wrong)
	_, err = f.s.ModifyBookFile(f.book, f.row, func(r *database.BookFile) error { r.FilePath = itunes; return nil })
	require.NoError(t, err)

	bySize := it
	bySize.NewFileHash, bySize.OldFileHash = "", ""
	_, err = f.s.ModifyBookFile(f.book, f.row, func(r *database.BookFile) error { r.FileSize = int64(len(f.content)); return nil })
	require.NoError(t, err)
	rep := runRBF(t, f.s, true, nil, bySize)
	require.Contains(t, rep.Repoints[0].Reason, "itunes-path", "a size is not enough")

	into := it
	into.NewPath = filepath.Join(filepath.Dir(itunes), "02.mp3")
	writeRBFFile(t, into.NewPath, f.content)
	require.Contains(t, runRBF(t, f.s, true, nil, into).Repoints[0].Reason, "itunes-path")

	rep = runRBF(t, f.s, true, &opIDReporter{id: rbfUndoneRun}, it)
	require.Equal(t, 1, rep.Repointed, rep.Repoints[0].Reason+rep.Repoints[0].Error)
	require.Equal(t, f.newPath, f.storedRow(t).FilePath)
	kept, err := os.ReadFile(itunes)
	require.NoError(t, err)
	require.Equal(t, wrong, kept)

	rep = runRBFUndo(t, f.s, true, rbfUndoRun, rbfUndoneRun, f.row)
	require.Equal(t, 1, rep.Undone, rep.Repoints[0].Reason+rep.Repoints[0].Error)
	require.Equal(t, itunes, f.storedRow(t).FilePath)
}

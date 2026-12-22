// file: internal/plugins/maintenance/repoint_book_file_rows_undo_test.go
// guid: f168f0d0-44a6-4f62-a346-0de4ca7faa86

package maintenance

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

const (
	rbfUndoneRun = "01RBFOPDONE00000000000000Z"
	rbfUndoRun   = "01RBFOPUNDO00000000000000Z"
)

func runRBFUndo(t *testing.T, store rbfStore, live bool, opID, fromOp string, ids ...string) *rbfReport {
	t.Helper()
	dry := !live
	rep, err := repointBookFileRows(context.Background(), rbfEnv{store: store}, rbfParams{
		rbfUndoParams: rbfUndoParams{UndoFromOp: fromOp, UndoRowIDs: ids}, DryRunSnake: &dry}, &opIDReporter{id: opID})
	require.NoError(t, err)
	return rep
}

func TestRepointUndo_PutsTheRowBackAndCanBeUndone(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	before := f.storedRow(t)
	require.Equal(t, 1, runRBF(t, f.s, true, &opIDReporter{id: rbfUndoneRun}, f.item()).Repointed)

	rep := runRBFUndo(t, f.s, false, rbfUndoRun, rbfUndoneRun, f.row, f.sibling)
	require.Equal(t, 1, rep.Planned)
	require.Equal(t, 1, rep.Refused)
	require.Contains(t, rep.Repoints[1].Reason, "no standing repoint")
	require.Equal(t, f.newPath, f.storedRow(t).FilePath, "a preview writes nothing")

	rep = runRBFUndo(t, f.s, true, rbfUndoRun, rbfUndoneRun, f.row)
	require.Equal(t, 1, rep.Undone, rep.Repoints[0].Error)
	row := f.storedRow(t)
	require.Equal(t, before.FilePath, row.FilePath)
	require.Equal(t, before.Missing, row.Missing)
	require.Equal(t, before.FileHash, row.FileHash)
	require.Equal(t, before.Duration, row.Duration)

	rep = runRBFUndo(t, f.s, true, "01RBFOPREDO00000000000000Z", rbfUndoRun, f.row)
	require.Equal(t, 1, rep.Undone, rep.Repoints[0].Error)
	require.Equal(t, f.newPath, f.storedRow(t).FilePath)
}

// A wrong-file repoint clears what was measured; its undo brings that back.
func TestRepointUndo_RestoresWhatAWrongFileRepointCleared(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	writeRBFFile(t, f.oldPath, []byte("another book's audio"))
	_, err := f.s.ModifyBookFile(f.book, f.row, func(r *database.BookFile) error {
		r.AcoustIDFingerprint, r.AcoustIDFPVersion, r.Codec = []byte{1, 2, 3, 4}, 1, "mp3"
		return nil
	})
	require.NoError(t, err)
	it := f.item()
	it.ReplaceWrongFile = true
	require.Equal(t, 1, runRBF(t, f.s, true, &opIDReporter{id: rbfUndoneRun}, it).Repointed)
	require.Nil(t, f.storedRow(t).Duration)

	require.Equal(t, 1, runRBFUndo(t, f.s, true, rbfUndoRun, rbfUndoneRun, f.row).Undone)
	row := f.storedRow(t)
	require.Equal(t, f.oldPath, row.FilePath)
	require.Equal(t, []byte{1, 2, 3, 4}, row.AcoustIDFingerprint)
	require.Equal(t, "mp3", row.Codec)
	require.NotNil(t, row.Duration)
}

func TestRepointUndo_ARowMovedSinceIsLeftAlone(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	require.Equal(t, 1, runRBF(t, f.s, true, &opIDReporter{id: rbfUndoneRun}, f.item()).Repointed)
	later := filepath.Join(f.root, "organized.mp3")
	_, err := f.s.ModifyBookFile(f.book, f.row, func(r *database.BookFile) error { r.FilePath = later; return nil })
	require.NoError(t, err)
	r := runRBFUndo(t, f.s, true, rbfUndoRun, rbfUndoneRun, f.row).Repoints[0]
	require.Equal(t, rbfStatusRefused, r.Status)
	require.Contains(t, r.Reason, "no longer points")
	require.Equal(t, later, f.storedRow(t).FilePath)
}

func TestRepointUndo_ParamsThatContradictAreRefused(t *testing.T) {
	f := newRBFFixture(t, -1, "-")
	for name, p := range map[string]rbfParams{
		"no rows":       {rbfUndoParams: rbfUndoParams{UndoFromOp: rbfUndoneRun}},
		"no run":        {rbfUndoParams: rbfUndoParams{UndoRowIDs: []string{f.row}}},
		"with repoints": {rbfUndoParams: rbfUndoParams{UndoFromOp: rbfUndoneRun, UndoRowIDs: []string{f.row}}, Repoints: []rbfRepoint{f.item()}},
	} {
		t.Run(name, func(t *testing.T) {
			_, err := repointBookFileRows(context.Background(), rbfEnv{store: f.s}, p, &opIDReporter{id: rbfUndoRun})
			require.ErrorContains(t, err, "undo_from_op")
		})
	}
}

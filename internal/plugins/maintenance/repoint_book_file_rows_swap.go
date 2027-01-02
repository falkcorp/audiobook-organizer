// file: internal/plugins/maintenance/repoint_book_file_rows_swap.go
// guid: 82c44fd8-9909-481a-a412-d737a02f8295

package maintenance

import (
	"encoding/json"
	"errors"
	"fmt"
	"path/filepath"
	"slices"

	"github.com/oklog/ulid/v2"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The swap_with_row_id item of repoint-book-file-rows; see SWAP in
// repoint_book_file_rows.go.
//
// Some listed books play a file under books/itunes while the library's copy of
// the same audio is recorded by a hidden or trashed entry: 27 on 2027-01-01.
// Listing that entry instead would lose the better details of the listed one,
// and sharing the library file would let a purge of the trashed entry delete
// it. So the two rows trade files: each still has one, and nothing is removed.

func (rp rbfRepoint) swaps() bool { return rp.SwapWithRowID != "" || rp.SwapWithBookID != "" }

// rbfListed reports whether Audiobookshelf can list b.
func rbfListed(b *database.Book) bool {
	return b != nil && !database.IsInTrash(b) && database.ABSLibraryFilter().Matches(b)
}

// rbfSwapGate returns why row may not trade files with the row the item names.
// owners are the rows that hold new_path, claims every row on either path.
func rbfSwapGate(env rbfEnv, rp rbfRepoint, row *database.BookFile, owners []string, claims map[string][]rbfClaim, r *rbfResult) string {
	switch {
	case rp.SwapWithRowID == "" || rp.SwapWithBookID == "":
		return "swap_with_row_id and swap_with_book_id go together"
	case !rp.SameAudioCopy:
		return "a swap needs same_audio_copy, which proves that both files hold the same audio"
	case rp.SwapWithBookID == rp.BookID:
		return "a swap is between two books"
	case len(owners) != 1 || owners[0] != rp.SwapWithRowID:
		return fmt.Sprintf("new_path is owned by row(s) %v, not by swap_with_row_id alone", owners)
	}
	if reason := rbfSwapOthersGate(env, rp, row, claims, r); reason != "" {
		return reason
	}
	holder, err := env.store.GetBookFileByID(rp.SwapWithBookID, rp.SwapWithRowID)
	switch {
	case err != nil:
		return "read swap_with_row_id: " + err.Error()
	case holder == nil:
		return "swap_with_row_id is not a row of swap_with_book_id"
	case holder.Retired:
		return "swap_with_row_id is a retired version's row"
	case filepath.Clean(holder.FilePath) != filepath.Clean(rp.NewPath):
		return "swap_with_row_id is not at new_path: " + holder.FilePath
	}
	book, err := env.store.GetBookByID(rp.BookID)
	if err != nil {
		return "read the row's book: " + err.Error()
	}
	if !rbfListed(book) {
		return "a swap gives the library file to a listed book, and the row's book is not listed"
	}
	other, err := env.store.GetBookByID(rp.SwapWithBookID)
	if err != nil {
		return "read swap_with_book_id: " + err.Error()
	}
	if other == nil || rbfListed(other) {
		return "swap_with_book_id is listed itself; a swap takes a file only from a hidden or trashed entry"
	}
	r.SwapRowID, r.SwapBookID, r.SwapBookTitle = rp.SwapWithRowID, rp.SwapWithBookID, other.Title
	r.SwapBookPathMove = rbfFilePathKey(other.FilePath) == rbfFilePathKey(rp.NewPath)
	return ""
}

// rbfSwapOthersGate looks at the rows beside row that record its iTunes file.
// Those of other hidden or trashed entries stay: the file had them and row, and
// has them and the holder's row afterwards. A swap is refused when one belongs to
// a listed book, which would share its file with a hidden entry instead of a
// listed one, or to either book of the swap, which would keep the iTunes file or
// play the same audio twice.
func rbfSwapOthersGate(env rbfEnv, rp rbfRepoint, row *database.BookFile, claims map[string][]rbfClaim, r *rbfResult) string {
	kept := 0
	for _, c := range claims[filepath.Clean(row.FilePath)] {
		if c.RowID == row.ID {
			continue
		}
		if c.BookID == rp.BookID || c.BookID == rp.SwapWithBookID {
			return "another row of one of the two books also records the row's file: " + c.RowID
		}
		b, err := env.store.GetBookByID(c.BookID)
		if err != nil {
			return fmt.Sprintf("read book %s, which also records the row's file: %v", c.BookID, err)
		}
		if rbfListed(b) {
			return fmt.Sprintf("another listed book (%s) also records the row's file", c.BookID)
		}
		kept++
	}
	if kept > 0 {
		r.addWarning(fmt.Sprintf("%d row(s) of other hidden or trashed entries also record the iTunes file; they are left unchanged", kept))
	}
	return ""
}

// rbfSwapMove is the first half of a swap: the holder's row leaves newPath for
// the iTunes file. Between the halves both rows name the iTunes file and none
// the library's, so a run that stops there leaves no file that a purge of the
// holder could take from the listed book.
type rbfSwapMove struct {
	before    database.BookFile
	journaled *database.OperationChange
}

// rbfMoveHolder moves the holder's row from r.NewPath to r.OldPath, journaled
// like any repoint. A non-empty reason means the swap must not go on.
func rbfMoveHolder(env rbfEnv, r *rbfResult, opID string) (*rbfSwapMove, string) {
	hash, err := rbfHash(r.OldPath)
	if err != nil {
		return nil, "hash the iTunes file: " + err.Error()
	}
	info, err := rbfStat(r.OldPath)
	if err != nil {
		return nil, "read the iTunes file: " + err.Error()
	}
	m := &rbfSwapMove{}
	changeID := ulid.Make().String() // one id for the whole write: see rbfApplyOne
	updated, err := env.store.ModifyBookFile(r.SwapBookID, r.SwapRowID, func(f *database.BookFile) error {
		if f.Retired {
			return errRBFRowRetired
		}
		if filepath.Clean(f.FilePath) != filepath.Clean(r.NewPath) {
			return errRBFRowChanged
		}
		blob, err := json.Marshal(f)
		if err != nil {
			return fmt.Errorf("%w: serialize row for the undo ledger: %w", errRBFNothingWritten, err)
		}
		change := &database.OperationChange{ID: changeID, OperationID: opID, BookID: f.BookID, ChangeType: rbfChangeType,
			FieldName: f.ID, OldValue: string(blob), NewValue: r.OldPath}
		if err := database.RecordOperationChange(env.store, change); err != nil {
			return fmt.Errorf("%w: journal row: %w", errRBFNothingWritten, err)
		}
		m.before, m.journaled = *f, change
		f.FilePath, f.Missing, f.FileHash, f.FileSize = r.OldPath, false, hash, info.Size()
		return nil
	})
	if err == nil && updated != nil {
		return m, ""
	}
	if err == nil {
		err = errors.Join(errors.New("row vanished"), rbfVoidJournal(env.store, m.journaled))
	} else if rbfProvablyUnwritten(err) {
		err = errors.Join(err, rbfVoidJournal(env.store, m.journaled))
	}
	return nil, "move the other entry's row: " + err.Error()
}

// rbfPutHolderBack undoes rbfMoveHolder after the second half wrote nothing.
func rbfPutHolderBack(env rbfEnv, r *rbfResult, m *rbfSwapMove) error {
	updated, err := env.store.ModifyBookFile(r.SwapBookID, r.SwapRowID, func(f *database.BookFile) error {
		if f.Retired || f.FilePath != r.OldPath {
			return errRBFRowChanged
		}
		f.FilePath, f.Missing, f.FileHash, f.FileSize = m.before.FilePath, m.before.Missing, m.before.FileHash, m.before.FileSize
		return nil
	})
	if err == nil && updated == nil {
		err = errors.New("row vanished")
	}
	if err != nil {
		// The journal row stays: it is what puts the row back later.
		return fmt.Errorf("the other entry's row %s is still on the iTunes file; undo this run to put it back: %w", r.SwapRowID, err)
	}
	// Both rows named the iTunes file for a moment, and the path index holds one
	// of them: it went with the holder's row. Writing the other row again puts it
	// back in.
	_, err = env.store.ModifyBookFile(r.BookID, r.RowID, func(*database.BookFile) error { return nil })
	if err != nil {
		err = fmt.Errorf("the row could not be written again to restore its path index: %w", err)
	}
	return errors.Join(err, rbfVoidJournal(env.store, m.journaled))
}

// rbfFinishSwap refreshes the holder's book once both rows have moved.
func rbfFinishSwap(env rbfEnv, r *rbfResult, opID string) {
	if err := env.store.RecomputeBookAggregates(r.SwapBookID); err != nil {
		r.addWarning("rows swapped; the other entry's totals could not be recomputed: " + err.Error())
	}
	if !r.SwapBookPathMove {
		return
	}
	if err := rbfMoveBookPath(env.store, r.SwapBookID, r.NewPath, r.OldPath, opID); err != nil {
		r.addWarning("rows swapped, but the other entry's file_path still names the library file: " + err.Error())
	}
}

// rbfSwapPartner returns the row that traded files with the one c moved in the
// same run, or "".
func rbfSwapPartner(journaled map[string]*database.OperationChange, c *database.OperationChange, old database.BookFile) string {
	for id, p := range journaled {
		if id == c.FieldName || rbfFilePathKey(p.NewValue) != rbfFilePathKey(old.FilePath) {
			continue
		}
		var was database.BookFile
		if json.Unmarshal([]byte(p.OldValue), &was) == nil && rbfFilePathKey(was.FilePath) == rbfFilePathKey(c.NewValue) {
			return id
		}
	}
	return ""
}

// rbfOrderSwapUndo refuses half of a swap, and puts the half that returns to the
// iTunes file first: the library file must be free before the other entry takes
// it back.
func rbfOrderSwapUndo(env rbfEnv, report *rbfReport) {
	status := map[string]string{}
	for _, r := range report.Repoints {
		status[r.RowID] = r.Status
	}
	for i := range report.Repoints {
		r := &report.Repoints[i]
		if r.SwapRowID == "" || r.Status != rbfStatusPlanned || status[r.SwapRowID] == rbfStatusPlanned {
			continue
		}
		r.Status = rbfStatusRefused
		r.Reason = "the run swapped this row with row " + r.SwapRowID + ", which must be put back with it"
		report.Planned--
		report.Refused++
	}
	slices.SortStableFunc(report.Repoints, func(a, b rbfResult) int {
		rank := func(r rbfResult) int {
			if r.SwapRowID != "" && !rbfIsITunes(env, r.NewPath) {
				return 1
			}
			return 0
		}
		return rank(a) - rank(b)
	})
}

// rbfSwapUndoReady reports whether the other half of r's swap is back, when r is
// the half that waits for it.
func rbfSwapUndoReady(env rbfEnv, report *rbfReport, r *rbfResult) bool {
	if r.SwapRowID == "" || rbfIsITunes(env, r.NewPath) {
		return true
	}
	return slices.ContainsFunc(report.Repoints, func(o rbfResult) bool {
		return o.RowID == r.SwapRowID && o.Status == rbfStatusUndone
	})
}

// file: internal/plugins/maintenance/repoint_book_file_rows_undo.go
// guid: b51392af-5fc4-4b27-9949-843e23025fae

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"strings"

	"github.com/oklog/ulid/v2"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// rbfStatusUndone is a row put back by undo_from_op.
const rbfStatusUndone = "undone"

// rbfUndoParams put rows an earlier run repointed back as that run found them.
type rbfUndoParams struct {
	UndoFromOp string   `json:"undo_from_op,omitempty"`
	UndoRowIDs []string `json:"undo_row_ids,omitempty"`
}

func (p rbfUndoParams) undoing() bool { return p.UndoFromOp != "" || len(p.UndoRowIDs) > 0 }

// rbfUndo restores each named row from the journal of UndoFromOp. A row is put
// back only when it still points at the path that run moved it to: a row someone
// has moved since is not that run's to undo. The undo journals the row it
// replaces like any repoint, so it can itself be undone.
//
// The old path is not checked: it was missing, or held another file, when the
// run moved the row away, and an undo returns to exactly that.
func rbfUndo(ctx context.Context, env rbfEnv, params rbfParams, dryRun bool, core t6g6Env) (*rbfReport, error) {
	switch {
	case params.UndoFromOp == "" || len(params.UndoRowIDs) == 0:
		return nil, fmt.Errorf("%s: undo_from_op and undo_row_ids go together", rbfOpName)
	case len(params.Repoints) > 0:
		return nil, fmt.Errorf("%s: undo_from_op cannot be combined with repoints", rbfOpName)
	case len(params.UndoRowIDs) > rbfMaxRepoints:
		return nil, fmt.Errorf("%s: %d rows exceeds the limit of %d", rbfOpName, len(params.UndoRowIDs), rbfMaxRepoints)
	case env.journal == nil:
		return nil, fmt.Errorf("%s: no reader for the undo journal", rbfOpName)
	}
	changes, err := env.journal(params.UndoFromOp)
	if err != nil {
		return nil, fmt.Errorf("%s: read the journal of %s: %w", rbfOpName, params.UndoFromOp, err)
	}
	journaled := map[string]*database.OperationChange{}
	for _, c := range changes {
		if c.ChangeType == rbfChangeType && !c.Voided && c.RevertedAt == nil {
			journaled[c.FieldName] = c
		}
	}

	report := &rbfReport{DryRun: dryRun}
	olds := map[string]database.BookFile{}
	seen := map[string]bool{}
	var touched []string
	for _, id := range params.UndoRowIDs {
		if id = strings.TrimSpace(id); id == "" || seen[id] {
			continue
		}
		seen[id] = true
		r, old, err := rbfPlanUndo(env, journaled[id], id)
		if err != nil {
			return report, err
		}
		if r.Status == rbfStatusPlanned && rbfJournaledBookPath(changes, journaled[id], old.FilePath) != nil {
			if r.BookPathMove, err = rbfPlanBookPathUndo(env, &r); err != nil {
				return report, err
			}
		}
		if r.Status == rbfStatusPlanned {
			r.SwapRowID = rbfSwapPartner(journaled, journaled[id], old)
			report.Planned++
			olds[id] = old
			touched = append(touched, r.BookID)
		} else {
			report.Refused++
		}
		report.Repoints = append(report.Repoints, r)
	}
	rbfOrderSwapUndo(env, report)
	touched = uniqueSorted(touched)
	report.Before = rbfBookStates(env.store, touched)
	if dryRun || report.Planned == 0 {
		return report, nil
	}

	if core.StandDown == nil {
		return report, fmt.Errorf("%s: scan stand-down: none available, refusing to apply without it", rbfOpName)
	}
	hold, err := core.StandDown(ctx, rbfOpName+" undo")
	if err != nil {
		return report, fmt.Errorf("%s: scan stand-down: %w", rbfOpName, err)
	}
	defer hold.Release()

	for i := range report.Repoints {
		r := &report.Repoints[i]
		if r.Status != rbfStatusPlanned {
			continue
		}
		core.Progress(i, len(report.Repoints), "putting back row "+r.RowID)
		if ctx.Err() != nil || hold.Lost() {
			r.Status = rbfStatusNotAttempt
			r.Error = "run canceled or scan stand-down lost before this row"
			continue
		}
		if !rbfSwapUndoReady(env, report, r) {
			r.Status = rbfStatusNotAttempt
			r.Error = "row " + r.SwapRowID + ", which it was swapped with, was not put back"
			continue
		}
		release, err := booklock.Hold(ctx, r.BookID)
		if err != nil {
			return report, err
		}
		reason := rbfUndoOne(env, r, olds[r.RowID], core.OpID)
		release()
		if reason != "" {
			r.Status, r.Error = rbfStatusFailed, reason
			report.Failed++
			continue
		}
		r.Status = rbfStatusUndone
		report.Undone++
	}
	report.After = rbfBookStates(env.store, touched)
	return report, nil
}

// rbfPlanUndo decides one row. OldPath is where the row is, NewPath where the
// undo puts it. The error is a store read failure; a failed check is a refusal.
func rbfPlanUndo(env rbfEnv, c *database.OperationChange, id string) (rbfResult, database.BookFile, error) {
	r := rbfResult{RowID: id, Gates: newRBFGates(), Status: rbfStatusRefused}
	var old database.BookFile
	if c == nil {
		r.Reason = "the named run has no standing repoint of this row"
		return r, old, nil
	}
	r.BookID = c.BookID
	if err := json.Unmarshal([]byte(c.OldValue), &old); err != nil {
		r.Reason = "the journaled row cannot be read: " + err.Error()
		return r, old, nil
	}
	if old.ID != id || old.BookID == "" || old.BookID != c.BookID || old.FilePath == "" {
		r.Reason = "the journaled row does not match its journal entry"
		return r, old, nil
	}
	r.OldPath, r.NewPath = c.NewValue, old.FilePath
	r.Track, r.RowSize, r.RowHash = old.TrackNumber, old.FileSize, old.FileHash
	row, err := env.store.GetBookFileByID(c.BookID, id)
	if err != nil {
		return r, old, fmt.Errorf("%s: read row %s: %w", rbfOpName, id, err)
	}
	switch {
	case row == nil:
		r.Gates.RowFound = rbfGateFail
		r.Reason = "row not found under book " + c.BookID
	case row.Retired:
		r.Gates.RowFound = rbfGateFail
		r.Reason = "row is a retired version"
	case row.FilePath != c.NewValue:
		r.Gates.RowFound = rbfGateFail
		r.Reason = "row no longer points where the run moved it: " + row.FilePath
	default:
		r.Gates.RowFound = rbfGatePass
		r.Status = rbfStatusPlanned
		if len(old.AcoustIDFingerprint) == 0 && row.AcoustIDFingerprintDurationSec > 0 {
			// ModifyBookFile reads an empty fingerprint as "not loaded" and keeps
			// the stored one.
			r.addWarning("the row was fingerprinted after the repoint; that fingerprint stays on it")
		}
	}
	return r, old, nil
}

// rbfUndoOne writes old over the stored row, journaling the stored row first.
// It returns "" on success, else why nothing was written or what is stale.
func rbfUndoOne(env rbfEnv, r *rbfResult, old database.BookFile, opID string) string {
	// One journal id for the whole write: see rbfApplyOne.
	changeID := ulid.Make().String()
	var journaled *database.OperationChange
	updated, err := env.store.ModifyBookFile(r.BookID, r.RowID, func(f *database.BookFile) error {
		if f.Retired {
			return errRBFRowRetired
		}
		if f.FilePath != r.OldPath {
			return errRBFRowChanged
		}
		blob, err := json.Marshal(f)
		if err != nil {
			return fmt.Errorf("%w: serialize row for the undo ledger: %w", errRBFNothingWritten, err)
		}
		change := &database.OperationChange{ID: changeID, OperationID: opID, BookID: f.BookID, ChangeType: rbfChangeType,
			FieldName: f.ID, OldValue: string(blob), NewValue: old.FilePath}
		if err := database.RecordOperationChange(env.store, change); err != nil {
			return fmt.Errorf("%w: journal row: %w", errRBFNothingWritten, err)
		}
		journaled = change
		*f = old
		return nil
	})
	if err == nil && updated == nil {
		err = errors.New("row vanished since the plan")
		return errors.Join(err, rbfVoidJournal(env.store, journaled)).Error()
	}
	if err != nil {
		if rbfProvablyUnwritten(err) {
			err = errors.Join(err, rbfVoidJournal(env.store, journaled))
		}
		return err.Error()
	}
	if err := env.store.RecomputeBookAggregates(r.BookID); err != nil {
		return "row put back, but the book's totals could not be recomputed: " + err.Error()
	}
	if r.BookPathMove {
		if err := rbfMoveBookPath(env.store, r.BookID, r.OldPath, r.NewPath, opID); err != nil {
			return "row put back, but the book's file_path was not: " + err.Error()
		}
	}
	return ""
}

// rbfPlanBookPathUndo reports whether the book's file_path goes back with the
// row. A path someone has changed since is left alone, with a warning.
func rbfPlanBookPathUndo(env rbfEnv, r *rbfResult) (bool, error) {
	b, err := env.store.GetBookByID(r.BookID)
	if err != nil {
		return false, fmt.Errorf("%s: read book %s: %w", rbfOpName, r.BookID, err)
	}
	if b == nil || rbfFilePathKey(b.FilePath) != rbfFilePathKey(r.OldPath) {
		r.addWarning("the book's file_path is no longer where the run moved it; it is left as it is")
		return false, nil
	}
	return true, nil
}

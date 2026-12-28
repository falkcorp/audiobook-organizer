// file: internal/plugins/maintenance/dedupe_book_file_rows_wrongfile.go
// guid: 45a37ac3-374d-4057-a1d8-e41316b93226

package maintenance

import (
	"encoding/json"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"log/slog"
	"os"
	"slices"
	"sort"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
)

// Two modes of dedupe-book-file-rows that act on named rows only:
//
//   - remove_row_ids + wrong_file:true removes an extra row that points at other
//     audio, in a book whose right file another row already holds. Repointing
//     such a row (repoint-book-file-rows) would list one file twice.
//   - restore_from_op + restore_row_ids puts rows an earlier run deleted back,
//     from the whole-row journal journalAndDeleteBookFiles writes.
//
// Neither touches a file on disk.

const (
	decisionModeRestoreRow = "restore_row"
	decisionWouldRestore   = "would_restore"
	decisionRestored       = "restored"

	// wrongFileSizeSlack is how far the keeper's size may be from the removed
	// row's recorded size: a tag edit after the row was recorded changes a file
	// by some hundred bytes, while two different recordings never land this
	// close by anything but chance.
	wrongFileSizeSlack = 4 << 10
)

// checkNamedModes refuses parameter combinations whose meaning is unclear.
func (p DedupeBookFileRowsParams) checkNamedModes() error {
	switch {
	case p.WrongFile && len(p.RemoveRowIDs) == 0:
		return errors.New("dedupe-book-file-rows: wrong_file needs remove_row_ids")
	case p.WrongFile && p.ConfirmedDuplicate:
		return errors.New("dedupe-book-file-rows: wrong_file and confirmed_duplicate are different reasons to remove a row; pass one")
	case len(p.WrongFileProof) > 0 && !p.WrongFile:
		return errors.New("dedupe-book-file-rows: wrong_file_proof needs wrong_file")
	case (p.RestoreFromOp != "") != (len(p.RestoreRowIDs) > 0):
		return errors.New("dedupe-book-file-rows: restore_from_op and restore_row_ids go together")
	case p.RestoreFromOp != "" && (len(p.RemoveRowIDs) > 0 || p.CrossFolder):
		return errors.New("dedupe-book-file-rows: restore_from_op cannot be combined with a mode that removes rows")
	}
	for id := range p.WrongFileProof {
		if !slices.ContainsFunc(p.RemoveRowIDs, func(r string) bool { return strings.TrimSpace(r) == id }) {
			return fmt.Errorf("dedupe-book-file-rows: wrong_file_proof names row %s, which remove_row_ids does not", id)
		}
	}
	return nil
}

// WrongFileProof names the content that proves one wrong_file removal: the hash
// of the file at the removed row's path, and the row that holds the book's right
// file with that file's hash (filehash.BookFileHash digests).
type WrongFileProof struct {
	FileHash    string `json:"file_hash"`
	KeeperRowID string `json:"keeper_row_id"`
	KeeperHash  string `json:"keeper_hash"`
}

// wrongFileKeeper is the content proof when the caller gave one for f, else the
// size proof.
func (p DedupeBookFileRowsParams) wrongFileKeeper(f database.BookFile, files []database.BookFile, targets map[string]bool,
	stat func(string) (os.FileInfo, error)) (*database.BookFile, string) {
	if proof, ok := p.WrongFileProof[f.ID]; ok {
		return wrongFileKeeperByContent(f, files, targets, proof, stat)
	}
	return wrongFileKeeper(f, files, targets, stat)
}

// wrongFileKeeperByContent checks proof against the disk. The recorded sizes
// play no part, so both files are hashed and must be exactly what the caller
// named, and different from each other.
func wrongFileKeeperByContent(f database.BookFile, files []database.BookFile, targets map[string]bool, proof WrongFileProof,
	stat func(string) (os.FileInfo, error)) (*database.BookFile, string) {
	switch {
	case f.Retired:
		return nil, "the row is a retired version, which only its own undo handles"
	case proof.FileHash == "" || proof.KeeperRowID == "" || proof.KeeperHash == "":
		return nil, "wrong_file_proof needs file_hash, keeper_row_id and keeper_hash"
	case proof.FileHash == proof.KeeperHash:
		return nil, "wrong_file_proof names the same content twice; the row's file is not wrong"
	}
	i := slices.IndexFunc(files, func(g database.BookFile) bool { return g.ID == proof.KeeperRowID })
	if i < 0 || files[i].ID == f.ID || targets[files[i].ID] || files[i].Retired || files[i].FilePath == f.FilePath {
		return nil, "the keeper row is not another live row of the book that stays: " + proof.KeeperRowID
	}
	keeper := files[i]
	for _, c := range []struct{ what, path, want string }{
		{"the row's file", f.FilePath, proof.FileHash},
		{"the keeper's file", keeper.FilePath, proof.KeeperHash},
	} {
		fi, err := stat(c.path)
		if err != nil {
			return nil, c.what + " cannot be read, so nothing is proven: " + err.Error()
		}
		if !fi.Mode().IsRegular() {
			return nil, c.what + " is not a regular file"
		}
		hash, err := filehash.BookFileHash(c.path)
		if err != nil {
			return nil, "hash " + c.what + ": " + err.Error()
		}
		if hash != c.want {
			return nil, c.what + " is not the content wrong_file_proof names"
		}
	}
	return &keeper, "wrong_file: both files have the content wrong_file_proof names"
}

// wrongFileKeeper decides a wrong_file removal of row f. It returns the row that
// holds the audio f once described and why f may go, or nil and why it stays.
//
// The proof is the recorded size: the file at f's path must be present and NOT
// have it, and exactly one other row, not itself named for removal, must have a
// present file of its own recorded size within wrongFileSizeSlack of f's.
func wrongFileKeeper(f database.BookFile, files []database.BookFile, targets map[string]bool,
	stat func(string) (os.FileInfo, error)) (*database.BookFile, string) {
	if f.Retired {
		return nil, "the row is a retired version, which only its own undo handles"
	}
	if f.FileSize <= 0 {
		return nil, "the row has no recorded size, so nothing proves its file is the wrong one"
	}
	fi, err := stat(f.FilePath)
	switch {
	case err != nil:
		return nil, "the row's file cannot be read, so it is not proven wrong: " + err.Error()
	case !fi.Mode().IsRegular():
		return nil, "the row's path is not a regular file"
	case fi.Size() == f.FileSize:
		return nil, "the row's file has the row's recorded size; it is not proven wrong"
	}
	var keepers []database.BookFile
	for _, g := range files {
		if g.ID == f.ID || targets[g.ID] || g.Retired || g.FileSize <= 0 || g.FilePath == f.FilePath {
			continue
		}
		if diff := g.FileSize - f.FileSize; diff > wrongFileSizeSlack || diff < -wrongFileSizeSlack {
			continue
		}
		if gi, gerr := stat(g.FilePath); gerr == nil && gi.Mode().IsRegular() && gi.Size() == g.FileSize {
			keepers = append(keepers, g)
		}
	}
	if len(keepers) != 1 {
		return nil, fmt.Sprintf("%d other rows have a present file of the row's recorded size; exactly one is needed", len(keepers))
	}
	return &keepers[0], fmt.Sprintf("wrong_file: the file is %d bytes, the row records %d, and another row holds the file of %d bytes",
		fi.Size(), f.FileSize, keepers[0].FileSize)
}

// restoreRowsStore is what the restore mode reads and writes.
type restoreRowsStore interface {
	GetOperationChanges(operationID string) ([]*database.OperationChange, error)
	GetBookFiles(bookID string) ([]database.BookFile, error)
	CreateBookFile(file *database.BookFile) error
	RecomputeBookAggregates(bookID string) error
	MarkOperationChangesReverted(operationID string, changeIDs []string) error
	database.ScanSkipWriter
}

// finishRestoreNamedRows runs the restore mode and reports it like the removal.
func (p *Plugin) finishRestoreNamedRows(store restoreRowsStore, params DedupeBookFileRowsParams, reportPath string, reporter taskkit.Reporter) error {
	decisions, err := restoreNamedBookFileRows(store, params, reporter.Logger())
	if err != nil {
		return err
	}
	counts := map[string]int{}
	for _, d := range decisions {
		counts[d.Action]++
	}
	note := p.emitRowDecisions(decisions, decisionsReportPath(reportPath), reporter)
	summary := fmt.Sprintf("dedupe-book-file-rows restore_from_op %s: %d named, %d would be restored, %d restored, %d skipped, %d failed | %s",
		params.RestoreFromOp, len(params.RestoreRowIDs), counts[decisionWouldRestore], counts[decisionRestored],
		counts[decisionSkip], counts[decisionFailed], note)
	_ = reporter.Log(slog.LevelInfo, summary)
	_ = reporter.UpdateProgress(1, 1, summary)
	return nil
}

// restoreNamedBookFileRows puts each named row back exactly as the run
// params.RestoreFromOp journaled it, and marks its journal row reverted. The list
// is typed by an operator, so it is walked in order without a pool. What the
// delete cascaded with the row (fingerprint windows, sync ids) is derived data
// and is not brought back.
func restoreNamedBookFileRows(store restoreRowsStore, params DedupeBookFileRowsParams, log *slog.Logger) ([]bookFileRowDecision, error) {
	changes, err := store.GetOperationChanges(params.RestoreFromOp)
	if err != nil {
		return nil, fmt.Errorf("dedupe-book-file-rows: read the journal of %s: %w", params.RestoreFromOp, err)
	}
	journaled := map[string]*database.OperationChange{}
	for _, c := range changes {
		if c.ChangeType == "book_file_delete" && !c.Voided && c.RevertedAt == nil {
			journaled[c.FieldName] = c
		}
	}
	ids := map[string]bool{}
	for _, id := range params.RestoreRowIDs {
		if id = strings.TrimSpace(id); id != "" {
			ids[id] = true
		}
	}
	sorted := make([]string, 0, len(ids))
	for id := range ids {
		sorted = append(sorted, id)
	}
	sort.Strings(sorted)

	out := make([]bookFileRowDecision, 0, len(sorted))
	for _, id := range sorted {
		d := bookFileRowDecision{Mode: decisionModeRestoreRow, Action: decisionSkip, RowID: id}
		row, why := restorableRow(store, journaled[id], id)
		if row != nil {
			d.BookID, d.Path, d.Size = row.BookID, row.FilePath, row.FileSize
		}
		switch {
		case why != "":
			d.Reason = why
		case !params.Apply:
			d.Action, d.Reason = decisionWouldRestore, "journaled by "+params.RestoreFromOp
		default:
			d.Action, d.Reason = decisionRestored, "journaled by "+params.RestoreFromOp
			if cerr := store.CreateBookFile(row); cerr != nil {
				d.Action, d.Reason = decisionFailed, cerr.Error()
				break
			}
			if rerr := store.RecomputeBookAggregates(row.BookID); rerr != nil {
				log.Warn("dedupe-book-file-rows: RecomputeBookAggregates failed after a restore", "book_id", row.BookID, "err", rerr)
				d.Reason += "; the book's totals could not be recomputed: " + rerr.Error()
			}
			if serr := store.RemoveScanSkips([]string{row.FilePath}); serr != nil {
				d.Reason += "; the file could not be taken off the scan skip list: " + serr.Error()
			}
			if merr := store.MarkOperationChangesReverted(params.RestoreFromOp, []string{journaled[id].ID}); merr != nil {
				d.Reason += "; the journal row could not be marked reverted: " + merr.Error()
			}
		}
		out = append(out, d)
	}
	return out, nil
}

// restorableRow decodes the journaled row c (nil: none) for id and says why it
// cannot go back, "" when it can.
func restorableRow(store restoreRowsStore, c *database.OperationChange, id string) (*database.BookFile, string) {
	if c == nil {
		return nil, "the named run has no standing deletion of this row"
	}
	var row database.BookFile
	if err := json.Unmarshal([]byte(c.OldValue), &row); err != nil {
		return nil, "the journaled row cannot be read: " + err.Error()
	}
	if row.ID != id || row.BookID == "" || row.BookID != c.BookID {
		return nil, "the journaled row does not match its journal entry"
	}
	files, err := store.GetBookFiles(row.BookID)
	if err != nil {
		return &row, "GetBookFiles: " + err.Error()
	}
	for _, f := range files {
		if f.ID == id {
			return &row, "the row is still in the book"
		}
		if f.FilePath == row.FilePath {
			return &row, "row " + f.ID + " of the book has this path now; restoring would list the file twice"
		}
	}
	return &row, ""
}

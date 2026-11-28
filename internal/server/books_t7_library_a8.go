// file: internal/server/books_t7_library_a8.go
// version: 1.0.0
// guid: 4e1b7c28-9a35-4d62-8f03-b5c6d1e2a974
// last-edited: 2026-11-28

package server

// Group A's eighth cluster: ai.author-scan-apply. The scan's own store
// (Server.aiScanStore) and its pipeline manager are not the books store, so the
// four claim and mark writes are gated with the ai_scans resource; the merge of one
// result is the coarse applyScanResult over the server's ops store, gated with
// the union of what a merge and a reclassify can write. The undo note is two
// gated CreateOperationChange writes (the note, and its void), not one coarse
// write.

import (
	"context"
	"fmt"
	"strconv"

	"github.com/falkcorp/mediacore/entity"

	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	"github.com/falkcorp/audiobook-organizer/internal/authormerge"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7AIScanApplyLocalRows are the rows the shared table has no entry for.
// ClaimScanForApply, ReleaseScanApply and MarkResultApplied write the AI scan
// store's claim and result rows (database.AIScanStore, its own Pebble database,
// ai_scan_store.go), and EnsureKeepIDs writes the results' keep ids to it
// (aiscan.PipelineManager.EnsureKeepIDs -> SetResultKeepIDs, keep.go:198): the
// ai_scans resource, no books row.
//
// ApplyScanResult is applyScanResult (ai_scan_apply_op.go): mergeAuthorsInto
// (entities_ops.go:332) moves each book's credits through authormerge.MoveCredits
// and merge-deletes the author through authormerge.MergeDelete, and
// entities.ReclassifyAuthorAsNarrator moves a flagged narrator. Its row is the union
// of the shared MoveCredits row, the shared MergeDeleteAuthor row and the
// reclassify's row (books_t7_library_a7.go).
func booksT7AIScanApplyLocalRows() writer.Rows {
	shared := writer.SharedRows()
	scans := []ops.Resource{ops.ResAIScans}
	return writer.Rows{
		"ClaimScanForApply": scans,
		"ReleaseScanApply":  scans,
		"MarkResultApplied": scans,
		"EnsureKeepIDs":     scans,
		"ApplyScanResult":   resources.Union(shared["MoveCredits"], shared["MergeDeleteAuthor"], booksT7AuthorReclassifyRow()),
	}
}

// booksT7AIScanApplyRow is the union of the gated rows and the undo note's
// (CreateOperationChange): what the kind declares. HEAD declared books, authors,
// operations and ai_scans: indexes and metadata_cache are the under-declarations
// (the credit move and the primary repoint stamp both).
func booksT7AIScanApplyRow() []ops.Resource {
	rows := booksT7AIScanApplyLocalRows()
	return resources.Union(rows["ClaimScanForApply"], rows["ApplyScanResult"], writer.SharedRows()["CreateOperationChange"])
}

// booksT7LibraryRowsA8 are this file's gated methods, by method.
func booksT7LibraryRowsA8() writer.Rows { return booksT7AIScanApplyLocalRows() }

// ScanApplyAvailable, GetScan, GetScanResults and LoadRawRoleFlags read the AI scan
// store as headAIScanApply does.
func (a *booksT7Store) ScanApplyAvailable() bool {
	return headAIScanApply{s: a.a.s}.ScanApplyAvailable()
}

func (a *booksT7Store) GetScan(id int) (*database.Scan, error) {
	if err := a.a.need("GetScan", "aiScanStore"); err != nil {
		return nil, err
	}
	return headAIScanApply{s: a.a.s}.GetScan(id)
}

func (a *booksT7Store) GetScanResults(scanID int) ([]database.ScanResult, error) {
	if err := a.a.need("GetScanResults", "aiScanStore"); err != nil {
		return nil, err
	}
	return headAIScanApply{s: a.a.s}.GetScanResults(scanID)
}

func (a *booksT7Store) LoadRawRoleFlags(scanID int) (aiscan.RawRoleFlags, error) {
	if err := a.a.need("LoadRawRoleFlags", "aiScanStore"); err != nil {
		return aiscan.RawRoleFlags{}, err
	}
	return headAIScanApply{s: a.a.s}.LoadRawRoleFlags(scanID)
}

func scanRef(scanID int) entity.Ref { return writer.Ref(string(ops.ResAIScans), strconv.Itoa(scanID)) }

// ClaimScanForApply, ReleaseScanApply, MarkResultApplied and EnsureKeepIDs are each
// one gated write of the scan store.
func (a *booksT7Writer) ClaimScanForApply(scanID int, claimID string) error {
	if err := a.a.need("ClaimScanForApply", "aiScanStore"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "ClaimScanForApply", scanRef(scanID), func() error {
		return headAIScanApply{s: a.a.s}.ClaimScanForApply(scanID, claimID)
	})
}

func (a *booksT7Writer) ReleaseScanApply(scanID int, claimID string) error {
	if err := a.a.need("ReleaseScanApply", "aiScanStore"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "ReleaseScanApply", scanRef(scanID), func() error {
		return headAIScanApply{s: a.a.s}.ReleaseScanApply(scanID, claimID)
	})
}

func (a *booksT7Writer) MarkResultApplied(scanID, resultID int) error {
	if err := a.a.need("MarkResultApplied", "aiScanStore"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "MarkResultApplied", scanRef(scanID), func() error {
		return headAIScanApply{s: a.a.s}.MarkResultApplied(scanID, resultID)
	})
}

func (a *booksT7Writer) EnsureKeepIDs(scanID int) error {
	if err := a.a.need("EnsureKeepIDs", "pipelineManager"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "EnsureKeepIDs", scanRef(scanID), func() error {
		return headAIScanApply{s: a.a.s}.EnsureKeepIDs(scanID)
	})
}

// JournalAppliedResult writes the undo note that ties an applied result to the run,
// and returns the function that voids it, as journalAppliedResult does, over this
// writer: the note and its void are each one gated CreateOperationChange.
func (a *booksT7Writer) JournalAppliedResult(opID string, scanID, resultID int) (void func() error, err error) {
	row, err := undo.NewAIScanResultAppliedRow(scanID, resultID)
	if err != nil {
		return nil, err
	}
	return authormerge.Step(a, opID, row)
}

// ApplyScanResult merges one result's authors and reclassifies its flagged narrators
// as headAIScanApply does. A preview (dryRun) writes nothing (mergeAuthorsInto skips
// every write under DryRun, and the reclassify is skipped), so it runs on the read
// path with no gate: the tasks gate refuses a preview run's every write, which would
// turn a preview into a refusal. A live run is one gated write of the merge's row.
// The result has no error slot, so a refusal is reported in the result's Errors,
// which leaves it not applied.
func (a *booksT7Writer) ApplyScanResult(ctx context.Context, opID string, r database.ScanResult, flags aiscan.RawRoleFlags, dryRun bool, lease scanLeaseRenewer, canceled func() bool) (scanApplyResult, bool) {
	if err := a.a.need("ApplyScanResult", "store"); err != nil {
		return scanApplyResult{ResultID: r.ID, Errors: []string{err.Error()}}, false
	}
	head := headAIScanApply{s: a.a.s}
	if dryRun {
		return head.ApplyScanResult(ctx, opID, r, flags, true, lease, canceled)
	}
	var (
		res       scanApplyResult
		cancelled bool
	)
	gerr := a.gate.Err(ctx, "ApplyScanResult", writer.Ref(string(ops.ResAuthors), strconv.Itoa(r.Suggestion.KeepID)), func() error {
		res, cancelled = head.ApplyScanResult(ctx, opID, r, flags, false, lease, canceled)
		return nil
	})
	if gerr != nil {
		return scanApplyResult{ResultID: r.ID, Errors: []string{fmt.Sprintf("result %d not applied: %v", r.ID, gerr)}}, false
	}
	return res, cancelled
}

func init() {
	for _, m := range []string{
		"ScanApplyAvailable", "GetScan", "GetScanResults", "LoadRawRoleFlags",
		"ClaimScanForApply", "ReleaseScanApply", "MarkResultApplied", "EnsureKeepIDs",
		"JournalAppliedResult", "ApplyScanResult",
	} {
		booksT7Built[m] = true
	}
}

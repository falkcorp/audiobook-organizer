// file: internal/server/books_t7_library_a11.go
// version: 1.0.0
// guid: 6d1f8b34-2e70-4a95-b3c8-0f5a9e7d2c41
// last-edited: 2026-11-28

package server

// Group A's eleventh cluster: library.scan, library.scan-full and library.import.
// The three share one write, PerformScan (scanner.ScanService.PerformScan), and
// library.import adds one read, ValidateImportPath (fileops.ValidateUserPath over
// the store's import paths: no write, no gate).
//
// PerformScan is one opaque pipeline call, so it is one gated write stamped with the
// union of every write the call can make, as PerformOrganize is. What the call
// reaches, by where the trace found it:
//
// The scan's own store writes (the scannerStore interface, scanner/store.go, and
// the helpers it hands the store to):
//
//   - books: CreateBook (scanner.go:3969), ModifyBook (scan_history.go:40; the
//     queued AI parse, ai_parse_async.go; versionprimary.EnsureSinglePrimary,
//     scanner.go:4685 -> versionprimary/ensure.go:700, :746; foldercover.Apply,
//     scanner/folder_cover.go:31 -> foldercover/foldercover.go:326), the history rows
//     RecordMetadataChange (scan_history.go:61), UpdateScanCache (scanner.go:1031,
//     which also stamps the book's single file row), MarkNeedsRescan (scanner.go:1055,
//     file_ownership.go:679), SaveChaptersForBook (file_ownership.go:755,
//     process_file.go:313), CreateWork (scanner.go:3581) and the per-path counters
//     IncrScanFailCount and ResetScanFailCount (scanner.go:901, :919);
//   - book_files: BatchUpsertScannedBookFiles (file_ownership.go:565,
//     same_book_replacement.go:120, scanner.go:2940);
//   - authors and series: CreateAuthor (scanner.go:4407, and authorcredit.Resolve,
//     scanner.go:4363), ModifyBookAuthors (scanner.go:4451), CreateSeries (scanner.go:4544);
//   - the raw rows: the batch AI parse's give-up markers (ai_parse_giveup.go:105), the
//     held identity proposals (scan_identity_hold.go:313, :328) and the AI parse
//     journal (ai_parse_journal.go:223 -> resultjournal/journal.go:184, :202, :253);
//   - indexes: MarkIdentDirty (scanner.go:4147, :4162, database.MarkIdentDirtyBestEffort);
//   - settings: UpdateImportPath (scanner/service.go:677, the import path's book count);
//   - the version link's identity carry, merge.FollowBookIDChange (scanner.go:4201):
//     the user-state and sync-identity writes the organizer's landing also makes, all in
//     booksT7OrganizeLandingWrites;
//   - embeddings: the dedup candidate UpsertCandidate (scanner.go:212);
//   - activity: the per-file batch rows and the flush (scanner/service.go:546, :407)
//     and ScanHooks.OnBookScanned (server_search.go:314). The kind declares ResActivity
//     itself, as HEAD did.
//
// The hooks the scan service calls, each installed at construction (server.go:1368,
// :1393, :1396):
//
//   - AutoOrganizeFn (scanner/service.go:617 -> Server.autoOrganizeScannedBooks,
//     server.go:1635): the whole PerformOrganize pipeline over the scanned books
//     (booksT7LibraryOrganizeWrites), after ensureSingleFileBookFile's CreateBookFile
//     (server.go:1791);
//   - PostScanFn (scanner/service.go:417 -> quarantine.AutoQuarantineFailedScans,
//     quarantine/service.go:891): QuarantineBook's RecordPathChange (:186, :606, :734),
//     ModifyBook (:231) and UpdateBookFile (:800, :842) and the move of the book's files
//     into .failed (QuarantineFileMove, the files resource);
//   - OnImportDedup (scanner.go:4004 -> Server.fireDedupOnImport, server_search.go:402):
//     the dedup engine's CheckBook (dedup/engine.go:894): candidates and embeddings
//     (UpsertCandidate, EmbedBook: embeddings) and, on an exact file-hash match with
//     auto-merge on, MergeBooksJournaled (engine.go:1619) -> MergeBooks, whose row
//     already covers its undo journal, identity and user-state carry. The check runs on
//     the server's own background goroutine, so its writes land after the gated call
//     returns; the row declares them because the scan is what starts them.
//
// Resources this trace had to decide, because no shared table carries the call:
// the scan's three per-path/per-book bookkeeping families (the fail counters, the
// AI parse give-up markers and the held identity proposals) are books, the book
// they belong to; works are books too (a work is the row a book's work_id names and
// HEAD declared no resource for it); the AI parse journal is ai_journal; the import
// path rows are settings (the config group, m6/step.go); MarkIdentDirty is indexes
// (pkg/ops/effects.go defines ResIndexes as the ident: rows).
//
// Not here, and why:
//
//   - scanner.enqueueAIParse (ai_parse_async.go:133) and Server.fireDedupOnImport with
//     dedup.on_import_via_scheduler (server_search.go:406) enqueue operations through
//     the op registry (opsregistry.Registry.EnqueueOp, library_ai_parse_op.go:272),
//     which writes the retired operation: family. Neither is a store write the gate
//     sees. The first is a process-global hook only the server's own registry wires
//     (library_ai_parse_op.go:260); the second is behind a config switch. Both are
//     unresolved call sites for the flip (TASKS-FLIP report), not something this
//     adapter can fix: the hook has to be unwired or replaced by a task enqueue.
//   - The dedup engine's merge reaches the organizer's version hand-over and the
//     pending user-state repair; MergeBooks' row is their union.
//   - merge.MergeBooks reached from organize hooks (a10's note) is the same call.

import (
	"context"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7LibraryScanOwnWrites are the scan's own store and helper writes.
var booksT7LibraryScanOwnWrites = []string{
	"BatchUpsertScannedBookFiles", "CreateAuthor", "CreateBook", "CreateSeries", "CreateWork",
	"DeleteRaw/scan_identity_proposal", "IncrScanFailCount", "MarkIdentDirty", "MarkNeedsRescan",
	"ModifyBook", "ModifyBookAuthors", "RecordMetadataChange", "ResetScanFailCount",
	"SaveChaptersForBook", "SetRaw/aijournal", "SetRaw/scan_identity_proposal",
	"SetRaw/scanner:ai_parse_single_fail", "DeleteRawBatch/aijournal", "UpdateImportPath", "UpdateScanCache",
	"UpsertCandidate",
}

// booksT7LibraryScanHookWrites are the writes of the three hooks the scan service
// calls beyond the organize pipeline: auto-quarantine (RecordPathChange,
// ModifyBook, UpdateBookFile and the files' move), the dedup check on import
// (EmbedBook, UpsertCandidate and MergeBooks) and the organize hook's
// ensureSingleFileBookFile (CreateBookFile).
var booksT7LibraryScanHookWrites = []string{
	"CreateBookFile", "EmbedBook", "MergeBooks", "QuarantineFileMove", "RecordPathChange", "UpdateBookFile",
}

// booksT7LibraryScanWrites are every write PerformScan can make: the scan's own,
// the hooks', and the organize pipeline's (booksT7LibraryOrganizeWrites).
func booksT7LibraryScanWrites() []string {
	var out []string
	out = append(out, booksT7LibraryScanOwnWrites...)
	out = append(out, booksT7LibraryScanHookWrites...)
	out = append(out, booksT7LibraryOrganizeWrites()...)
	slices.Sort(out)
	return slices.Compact(out)
}

// booksT7LibraryScanLocalRows are the calls above that no shared table carries
// (the organize pipeline's own locals ride along).
func booksT7LibraryScanLocalRows() writer.Rows {
	shared := writer.SharedRows()
	rows := booksT7LibraryOrganizeLocalRows()
	// The scanner's variant of the shared batch upsert: a row it stats present
	// is written with Missing cleared, in the same batch.
	rows["BatchUpsertScannedBookFiles"] = slices.Clone(shared["BatchUpsertBookFiles"])
	// A book stamp, mirrored onto the book's single file row.
	rows["UpdateScanCache"] = resources.Union(shared["ModifyBook"], []ops.Resource{ops.ResBookFiles})
	// Per-book and per-path scan bookkeeping, and the work a book belongs to.
	for _, m := range []string{"CreateWork", "IncrScanFailCount", "ResetScanFailCount",
		writer.RawMethod("SetRaw", "scanner:ai_parse_single_fail:"),
		writer.RawMethod("SetRaw", "scan_identity_proposal:"),
		writer.RawMethod("DeleteRaw", "scan_identity_proposal:")} {
		rows[m] = []ops.Resource{ops.ResBooks}
	}
	// The AI parse's result journal (aijournal:<kind>:<key>).
	rows[writer.RawMethod("SetRaw", "aijournal:")] = []ops.Resource{ops.ResAIJournal}
	rows[writer.RawMethod("DeleteRawBatch", "aijournal:")] = []ops.Resource{ops.ResAIJournal}
	rows["MarkIdentDirty"] = []ops.Resource{ops.ResIndexes}
	rows["UpdateImportPath"] = []ops.Resource{ops.ResSettings}
	// The dedup engine's candidate rows and vectors.
	rows["UpsertCandidate"] = []ops.Resource{ops.ResEmbeddings}
	rows["EmbedBook"] = []ops.Resource{ops.ResEmbeddings}
	// Auto-quarantine moves the book's files into .failed.
	rows["QuarantineFileMove"] = []ops.Resource{ops.ResFiles}
	return rows
}

// booksT7LibraryScanRow is the union of the rows of PerformScan's writes.
func booksT7LibraryScanRow() []ops.Resource {
	row, _ := booksT7RowOf(booksT7LibraryScanWrites(), booksT7LibraryScanLocalRows())
	return row
}

// booksT7LibraryRowsA11 are this file's gated methods, by method.
func booksT7LibraryRowsA11() writer.Rows {
	return writer.Rows{"PerformScan": booksT7LibraryScanRow()}
}

// ValidateImportPath canonicalizes path and refuses one outside the configured
// import paths, as headLibraryImport does (fileops.ValidateUserPath over the
// server's store). It reads import paths only.
func (a *booksT7Store) ValidateImportPath(path string) (string, error) {
	if err := a.a.need("ValidateImportPath", "store"); err != nil {
		return "", err
	}
	return headLibraryImport{s: a.a.s}.ValidateImportPath(path)
}

// PerformScan scans the request's folders as headLibraryScan does
// (scanner.ScanService.PerformScan), as one gated write of booksT7LibraryScanRow.
// The run's own error comes back through the gate as it is. The scan creates and
// updates rows and moves files through its organize hook, so a preview run is
// refused before the service is reached.
func (a *booksT7Writer) PerformScan(ctx context.Context, req *scanner.ScanRequest, log logger.Logger) error {
	if err := a.a.need("PerformScan", "scanService"); err != nil {
		return err
	}
	return a.gate.Err(ctx, "PerformScan", writer.Ref(string(ops.ResBooks), ""), func() error {
		return headLibraryScan{s: a.a.s}.PerformScan(ctx, req, log)
	})
}

func init() {
	booksT7Built["PerformScan"] = true
	booksT7Built["ValidateImportPath"] = true
}

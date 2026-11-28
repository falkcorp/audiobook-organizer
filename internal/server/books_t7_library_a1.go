// file: internal/server/books_t7_library_a1.go
// version: 1.0.9
// guid: 0c7d2f4e-6b1a-4e83-9d52-7a3e8b1f4c60
// last-edited: 2026-11-28

package server

// Group A's first cluster of real t7 bodies (see books_t7_library.go for the
// stubs still to come): openlibrary.download, openlibrary.import,
// reconcile.scan, reconcile.apply and library.ai-parse. Each body calls the
// implementation HEAD's head* shell calls (headOLDownloadWriter,
// headOLImportWriter, headReconcile, headLibraryAIParseWriter), and each write
// goes through the run's gate, stamped with the traced row of that call.

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/reconcile"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7ExecuteReconcileRow is what reconcile.ExecuteReconcile can write, from
// its walk (applyMatch, internal/reconcile/apply_file_rows.go):
//   - ModifyBook, :833 (books, metadata_cache, indexes);
//   - ModifyBookFile and ModifyBookFileUnlessPathHeld through fileRowStore,
//     :322 and :332 (the file-row method's row: book_files plus ModifyBook's);
//   - CreateOperationChange for the journal rows, RecordOperationChange at
//     :417 and :444 (operations, the opchange: family, which stays);
//   - MarkOperationChangesReverted to void a match's journal rows, :611
//     (operations).
//
// It moves nothing on disk (no os or fileops call in the path), so there is no
// files resource: HEAD's declaration of one was an over-declaration.
func booksT7ExecuteReconcileRow() []ops.Resource {
	shared := writer.SharedRows()
	return resources.Union(shared["ModifyBook"], shared["ModifyBookFile"], shared["CreateOperationChange"], shared["MarkOperationChangesReverted"])
}

// booksT7ParseBooksRow is what scanner.RunAIParseForBooks can write, from its
// walk (saveAIFieldsToPrimary, internal/scanner/ai_parse_async.go:300, through
// the scanner's package store):
//   - ModifyBook, scan_history.go:40 (books, metadata_cache, indexes);
//   - RecordMetadataChange, scan_history.go:61 via RecordBookEditHistory (books);
//   - CreateAuthor, scanner.go scannerAuthorStore.CreateAuthor (authors);
//   - ModifyBookAuthors, scanner.go:4451 (authors);
//   - CreateSeries, scanner.go:4542 (series);
//   - the scan-cache stamp, scanner.go writeBackScanCache: UpdateScanCache and
//     MarkNeedsRescan, each a ModifyBook and a mirror onto the file row
//     (pebble_store_scancache.go:410, :458), so the file-row method's row
//     (book_files plus ModifyBook's);
//   - the AI result journal, ai_parse_journal.go:148 (journalledParser.Complete)
//     into resultjournal's SetRaw, journal.go:184 (aijournal:llm-filename-parse:
//     rows, the ai_journal resource).
//
// HEAD declared books alone; the rest are corrections from this trace.
func booksT7ParseBooksRow() []ops.Resource {
	shared := writer.SharedRows()
	return resources.Union(shared["ModifyBook"], shared["RecordMetadataChange"], shared["CreateAuthor"],
		shared["ModifyBookAuthors"], shared["CreateSeries"], shared["ModifyBookFile"], []ops.Resource{ops.ResAIJournal})
}

// booksT7OLRow is the files resource: DownloadDump writes a dump file under the
// target directory (openlibrary/downloader.go:88 MkdirAll, :100 downloadFromURL),
// and the service's EnsureStore and Import open and fill the local search store
// there (metafetch/openlibrary.go:233 NewOLStore, :255 Import). Neither touches a
// books store row.
func booksT7OLRow() []ops.Resource { return []ops.Resource{ops.ResFiles} }

// booksT7LibraryRows are the gated methods of this file, by method.
func booksT7LibraryRows() writer.Rows {
	rows := writer.Rows{
		"DownloadOLDump":   booksT7OLRow(),
		"EnsureOLStore":    booksT7OLRow(),
		"ImportOLDumps":    booksT7OLRow(),
		"ExecuteReconcile": booksT7ExecuteReconcileRow(),
		"ParseBooks":       booksT7ParseBooksRow(),
	}
	for m, row := range booksT7LibraryRowsA3() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA2() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA4() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA5() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA6() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA7() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA8() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA9() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA10() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA11() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA12() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA4() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA5() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA6() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA7() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA8() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA9() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA10() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA11() {
		rows[m] = row
	}
	for m, row := range booksT7LibraryRowsA12() {
		rows[m] = row
	}
	return rows
}

// DownloadOLDump is one gated files write: openlibrary.DownloadDump with the
// service's tracker, as headOLDownloadWriter calls it.
func (a *booksT7Writer) DownloadOLDump(dumpType, targetDir string) error {
	if err := a.a.need("DownloadOLDump", "olService"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "DownloadOLDump", writer.Ref(string(ops.ResFiles), ""), func() error {
		return headOLDownloadWriter{tracker: a.a.s.olService.Tracker}.DownloadOLDump(dumpType, targetDir)
	})
}

// EnsureOLStore opens the local search store under targetDir, as
// headOLImportWriter does (the service's EnsureStore).
func (a *booksT7Writer) EnsureOLStore(targetDir string) error {
	if err := a.a.need("EnsureOLStore", "olService"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "EnsureOLStore", writer.Ref(string(ops.ResFiles), ""), func() error {
		return headOLImportWriter{svc: a.a.s.olService}.EnsureOLStore(targetDir)
	})
}

// ImportOLDumps loads the dumps into the search store, as headOLImportWriter
// does (the service's Import, which imports the types concurrently).
func (a *booksT7Writer) ImportOLDumps(ctx context.Context, progress operations.ProgressReporter, targetDir string, types []string) error {
	if err := a.a.need("ImportOLDumps", "olService"); err != nil {
		return err
	}
	return a.gate.Err(ctx, "ImportOLDumps", writer.Ref(string(ops.ResFiles), ""), func() error {
		return headOLImportWriter{svc: a.a.s.olService}.ImportOLDumps(ctx, progress, targetDir, types)
	})
}

// RunReconcileScan is the reconcile scan engine over the server's store, as
// headReconcile runs it. The scan writes nothing (its walk, internal/reconcile
// RunReconcileScan, reaches no store write), so it is on the read view and the
// kind is ReadOnly.
func (a *booksT7Store) RunReconcileScan(ctx context.Context, saveResult reconcile.SaveResultFunc, progress operations.ProgressReporter, hooks reconcile.ScanHooks) error {
	if err := a.a.need("RunReconcileScan", "store"); err != nil {
		return err
	}
	return headReconcile{s: a.a.s}.RunReconcileScan(ctx, saveResult, progress, hooks)
}

// ExecuteReconcile applies the matches as one gated write of
// booksT7ExecuteReconcileRow, over the server's store as headReconcile does.
func (a *booksT7Writer) ExecuteReconcile(ctx context.Context, opID string, saveResult reconcile.SaveResultFunc, matches []reconcile.ReconcileApplyItem, log logger.Logger) error {
	if err := a.a.need("ExecuteReconcile", "store"); err != nil {
		return err
	}
	return a.gate.Err(ctx, "ExecuteReconcile", writer.Ref(string(ops.ResBooks), ""), func() error {
		return headReconcile{s: a.a.s}.ExecuteReconcile(ctx, opID, saveResult, matches, log)
	})
}

// ParseBooks is the AI filename parse as one gated write of booksT7ParseBooksRow
// (scanner.RunAIParseForBooks writes through the scanner's package store, which
// is the server's, so the gate is the only fence on it). HEAD's shell reads no
// *Server field, so there is no Needs entry.
func (a *booksT7Writer) ParseBooks(ctx context.Context, books []scanner.AIParseCandidate, scanLog logger.Logger) (scanner.AIPhaseSummary, error) {
	return writer.Value(ctx, a.gate, "ParseBooks", writer.Ref(string(ops.ResBooks), ""), func() (scanner.AIPhaseSummary, error) {
		return headLibraryAIParseWriter{}.ParseBooks(ctx, books, scanLog)
	})
}

func init() {
	for _, m := range []string{"DownloadOLDump", "EnsureOLStore", "ImportOLDumps", "RunReconcileScan", "ExecuteReconcile", "ParseBooks"} {
		booksT7Built[m] = true
	}
}

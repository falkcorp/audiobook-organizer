// file: internal/server/books_t7_library_a12.go
// version: 1.0.0
// guid: b94e2d60-5a13-4c7f-8e02-d1f6a3b7c590
// last-edited: 2026-11-28

package server

// Group A's twelfth cluster: library.folder-auto-scan. The kind's core
// (folderAutoScanCore) makes four store-side steps, each one call on the adapter:
//
//   - ScanFolder (scanner.ScanDirectoryParallel): a walk of the folder's files.
//     It reads the disk and reports progress through the run's logger; no store
//     row. Not gated.
//   - ProcessScanned (scanner.ProcessBooksParallel, scanner.go:1357): the metadata
//     pass PerformScan runs over every chunk of a folder, called on its own. The
//     writes are the scan's own (booksT7LibraryScanOwnWrites, traced in a11) less
//     UpdateImportPath, which scanner/service.go:677 makes in the service around
//     the pass, not in it, plus the dedup hook the pass fires per book
//     (scanner.go:4004 -> Server.fireDedupOnImport, server_search.go:402): EmbedBook
//     and MergeBooks (UpsertCandidate is already an own write).
//   - AutoOrganizeScanned (Server.autoOrganizeScannedBooks, server.go:1635): the
//     book_file backfill for single-file books (ensureSingleFileBookFile,
//     server.go:1791: CreateBookFile) and the whole organize pipeline over the
//     scanned books (booksT7LibraryOrganizeWrites, traced in a10). It returns early
//     when auto-organize is off, but the gate cannot know that, so the call is
//     stamped either way.
//   - CheckBookDuplicates (dedup.Engine.CheckBook, dedup/engine.go:894): the
//     exact-hash and embedding checks. Writes: the dedup candidates and vectors
//     (embedStore.UpsertCandidateNew :397, DeleteCandidate :271, :290,
//     UpsertLabeledExample :434, EmbedBook :64: embeddings) and, on an exact
//     file-hash match with auto-merge on, MergeBooksJournaled (:726) -> MergeBooks,
//     whose row already holds its undo journal, identity and user-state carry.
//   - UpdateImportPath (the store's import path row): settings.
//
// The dedup check runs on a goroutine the core starts and does not wait for
// (HEAD: "non-blocking goroutine"), and the shared core is HEAD's, unchanged: a
// dark slice must not change what prod's scan does. Every adapter write is gated,
// and the gate refuses once the run's context is done (executor/writer.go:
// ErrFenced), which is the moment the core returns; so under the flip that
// goroutine's checks are refused after the first instant and logged as warnings
// (the F5-13 seam note). That is a known gap, not a settled behaviour: under the
// flip the dedup pass is to become a declared child run of this kind, started
// with rc.Enqueue after the scan ends, and HEAD's goroutine is removed at the flip
// (todo.d fragment). Both wait on core's declared-children field (not on this base) and on
// a native dedup check kind (none exists on this base).
//
// Not here, and why: scanner.enqueueAIParse (ai_parse_async.go:133) and
// Server.fireDedupOnImport with dedup.on_import_via_scheduler enqueue operations
// through the op registry, which writes the retired operation: family. ProcessScanned
// reaches both exactly as PerformScan does (a11's note); they are unresolved call
// sites for the flip.

import (
	"context"
	"slices"
	"strconv"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7LibraryFolderDedupWrites are the writes of the dedup check on one book.
var booksT7LibraryFolderDedupWrites = []string{"EmbedBook", "MergeBooks", "UpsertCandidate"}

// booksT7LibraryFolderProcessWrites are the writes of the metadata pass: the
// scan's own, without the import path's book count, and the dedup hook's.
func booksT7LibraryFolderProcessWrites() []string {
	out := slices.DeleteFunc(slices.Clone(booksT7LibraryScanOwnWrites), func(m string) bool { return m == "UpdateImportPath" })
	out = append(out, booksT7LibraryFolderDedupWrites...)
	slices.Sort(out)
	return slices.Compact(out)
}

// booksT7LibraryFolderOrganizeWrites are the writes of the auto-organize hook.
func booksT7LibraryFolderOrganizeWrites() []string {
	out := append(booksT7LibraryOrganizeWrites(), "CreateBookFile")
	slices.Sort(out)
	return slices.Compact(out)
}

// booksT7LibraryFolderRows are the rows of the four gated methods of the kind
// (the writes' rows are a11's local table, which carries the scan's and the
// organize pipeline's).
func booksT7LibraryFolderRows() map[string][]ops.Resource {
	locals := booksT7LibraryScanLocalRows()
	row := func(methods []string) []ops.Resource {
		r, _ := booksT7RowOf(methods, locals)
		return r
	}
	return map[string][]ops.Resource{
		"ProcessScanned":      row(booksT7LibraryFolderProcessWrites()),
		"AutoOrganizeScanned": row(booksT7LibraryFolderOrganizeWrites()),
		"CheckBookDuplicates": row(booksT7LibraryFolderDedupWrites),
		"UpdateImportPath":    {ops.ResSettings},
	}
}

// booksT7LibraryFolderRow is the union of the four rows: what the kind declares,
// less the activity log.
func booksT7LibraryFolderRow() []ops.Resource {
	var all []string
	all = append(all, booksT7LibraryFolderProcessWrites()...)
	all = append(all, booksT7LibraryFolderOrganizeWrites()...)
	all = append(all, "UpdateImportPath")
	slices.Sort(all)
	row, _ := booksT7RowOf(slices.Compact(all), booksT7LibraryScanLocalRows())
	return row
}

// booksT7LibraryRowsA12 are this file's gated methods, by method.
func booksT7LibraryRowsA12() writer.Rows {
	rows := writer.Rows{}
	for m, r := range booksT7LibraryFolderRows() {
		rows[m] = r
	}
	return rows
}

// DedupAvailable reports whether a dedup engine is wired, as HEAD does. A server
// with none is valid (the kind then skips the dedup pass), so the door does not
// need the engine and this does not refuse.
func (a *booksT7Store) DedupAvailable() bool {
	return headFolderAutoScan{s: a.a.s}.DedupAvailable()
}

// GetBookByFilePath is HEAD's read of the book at path.
func (a *booksT7Store) GetBookByFilePath(path string) (*database.Book, error) {
	if err := a.a.need("GetBookByFilePath", "store"); err != nil {
		return nil, err
	}
	return headFolderAutoScan{s: a.a.s}.GetBookByFilePath(path)
}

// GetImportPathByID is HEAD's read of an import path row.
func (a *booksT7Store) GetImportPathByID(id int) (*database.ImportPath, error) {
	if err := a.a.need("GetImportPathByID", "store"); err != nil {
		return nil, err
	}
	return headFolderAutoScan{s: a.a.s}.GetImportPathByID(id)
}

// ScanFolder walks folderPath as HEAD does (scanner.ScanDirectoryParallel). It
// reads the disk only.
func (a *booksT7Store) ScanFolder(ctx context.Context, folderPath string, workers int, log logger.Logger) ([]scanner.Book, error) {
	return headFolderAutoScan{s: a.a.s}.ScanFolder(ctx, folderPath, workers, log)
}

// ProcessScanned runs the metadata pass over books as one gated write of the
// pass's row (scanner.ProcessBooksParallel, as HEAD calls it).
func (a *booksT7Writer) ProcessScanned(ctx context.Context, books []scanner.Book, workers int, log logger.Logger, onWarn func(msg string)) error {
	return a.gate.Err(ctx, "ProcessScanned", writer.Ref(string(ops.ResBooks), ""), func() error {
		return headFolderAutoScan{s: a.a.s}.ProcessScanned(ctx, books, workers, log, onWarn)
	})
}

// AutoOrganizeScanned hands the scanned books to the server's auto-organize hook
// as one gated write of the hook's row. The hook has no error result, so a refusal
// (a stopped run, a preview) is logged and the hook is not entered.
func (a *booksT7Writer) AutoOrganizeScanned(ctx context.Context, books []scanner.Book, log logger.Logger) {
	if err := a.a.need("AutoOrganizeScanned", "organizeService", "store"); err != nil {
		log.Error("Auto-organize refused: %v", err)
		return
	}
	if err := a.gate.Err(ctx, "AutoOrganizeScanned", writer.Ref(string(ops.ResBooks), ""), func() error {
		headFolderAutoScan{s: a.a.s}.AutoOrganizeScanned(ctx, books, log)
		return nil
	}); err != nil {
		log.Error("Auto-organize refused: %v", err)
	}
}

// CheckBookDuplicates runs the dedup check on one book as one gated write of the
// check's row (dedup.Engine.CheckBook).
func (a *booksT7Writer) CheckBookDuplicates(ctx context.Context, bookID string) (bool, error) {
	if err := a.a.need("CheckBookDuplicates", "dedupEngine"); err != nil {
		return false, err
	}
	return writer.Value(ctx, a.gate, "CheckBookDuplicates", writer.Ref(string(ops.ResBooks), bookID), func() (bool, error) {
		return headFolderAutoScan{s: a.a.s}.CheckBookDuplicates(ctx, bookID)
	})
}

// UpdateImportPath stores an import path row as one gated settings write.
func (a *booksT7Writer) UpdateImportPath(id int, path *database.ImportPath) error {
	if err := a.a.need("UpdateImportPath", "store"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "UpdateImportPath", writer.Ref(string(ops.ResSettings), strconv.Itoa(id)), func() error {
		return headFolderAutoScan{s: a.a.s}.UpdateImportPath(id, path)
	})
}

func init() {
	for _, m := range []string{"AutoOrganizeScanned", "CheckBookDuplicates", "DedupAvailable", "GetBookByFilePath",
		"GetImportPathByID", "ProcessScanned", "ScanFolder", "UpdateImportPath"} {
		booksT7Built[m] = true
	}
}

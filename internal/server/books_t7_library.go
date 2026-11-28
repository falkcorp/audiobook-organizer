// file: internal/server/books_t7_library.go
// version: 1.6.1
// guid: a3ced322-1920-49c4-bdb7-bbd69ed85636
// last-edited: 2026-11-28

package server

// Group A of the t7 host adapter (see books_t7_adapter.go): the methods that
// only the kinds below reach, by kind file. Group A owns these files and the
// kinds in them (their Effects declarations, their head* shells and their
// cells); group B owns the rest, and no HEAD file belongs to both.
//
//	ai_ops.go                          ai.author-merge-apply, ai.author-review
//	ai_scan_apply_op.go                ai.author-scan-apply
//	aiscan_op.go                       ai.author-scan
//	apply_when_scanned_op.go           library.organize-when-scanned, metadata.apply-when-scanned
//	author_reclassify_op.go            entities.author-reclassify
//	batch_save_op.go                   metadata.batch-save
//	diagnostics_ai_ops.go              diagnostics.ai-analyze
//	folder_autoscan_op.go              library.folder-auto-scan
//	itunes_ops.go                      itunes.import
//	library_ai_parse_op.go             library.ai-parse
//	library_core_ops.go                library.import, library.organize, library.scan, library.scan-full, library.transcode
//	library_size_refresh_op.go         library.size-refresh
//	library_writeback_op.go            library.bulk-write-back
//	openlibrary_ops.go                 openlibrary.download, openlibrary.import
//	purge_soft_deleted_op.go           library.purge-soft-deleted
//	reconcile_ops.go                   reconcile.apply, reconcile.scan
//	series_rename_ops.go               entities.series-rename
//
// A method that a kind of each group reaches is in books_t7_adapter.go. Every
// method here returns a refusal that names it (ErrKindNotBuilt) until its group
// builds it, and the door leaves out every kind that reaches one.

import (
	"context"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
)

func (a *booksT7Store) DedupAvailable() bool {
	booksT7Entered("DedupAvailable")
	return false
}

func (a *booksT7Store) GetBookByFilePath(_ string) (*database.Book, error) {
	return nil, booksT7NotBuilt("GetBookByFilePath")
}

func (a *booksT7Store) GetImportPathByID(_ int) (*database.ImportPath, error) {
	return nil, booksT7NotBuilt("GetImportPathByID")
}

func (a *booksT7Store) ScanFolder(_ context.Context, _ string, _ int, _ logger.Logger) ([]scanner.Book, error) {
	return nil, booksT7NotBuilt("ScanFolder")
}

func (a *booksT7Store) ValidateImportPath(_ string) (string, error) {
	return "", booksT7NotBuilt("ValidateImportPath")
}

func (a *booksT7Writer) AutoOrganizeScanned(_ context.Context, _ []scanner.Book, _ logger.Logger) {
	booksT7Entered("AutoOrganizeScanned")
}

func (a *booksT7Writer) CheckBookDuplicates(_ context.Context, _ string) (bool, error) {
	return false, booksT7NotBuilt("CheckBookDuplicates")
}

func (a *booksT7Writer) PerformOrganize(_ context.Context, _ *OrganizeRequest, _ logger.Logger) error {
	return booksT7NotBuilt("PerformOrganize")
}

func (a *booksT7Writer) PerformScan(_ context.Context, _ *scanner.ScanRequest, _ logger.Logger) error {
	return booksT7NotBuilt("PerformScan")
}

func (a *booksT7Writer) ProcessScanned(_ context.Context, _ []scanner.Book, _ int, _ logger.Logger, _ func(msg string)) error {
	return booksT7NotBuilt("ProcessScanned")
}

func (a *booksT7Writer) RunQueuedApply(_ context.Context, _ metadatahandler.QueuedApply, _ func(msg string)) error {
	return booksT7NotBuilt("RunQueuedApply")
}

func (a *booksT7Writer) RunQueuedOpResultCandidate(_ context.Context, _ metadatahandler.QueuedApply, _ func(msg string)) error {
	return booksT7NotBuilt("RunQueuedOpResultCandidate")
}

func (a *booksT7Writer) RunQueuedOrganize(_ context.Context, _ string, _ func(msg string)) error {
	return booksT7NotBuilt("RunQueuedOrganize")
}

func (a *booksT7Writer) UpdateImportPath(_ int, _ *database.ImportPath) error {
	return booksT7NotBuilt("UpdateImportPath")
}

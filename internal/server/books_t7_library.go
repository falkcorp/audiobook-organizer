// file: internal/server/books_t7_library.go
// version: 1.6.4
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

	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
)

func (a *booksT7Writer) RunQueuedApply(_ context.Context, _ metadatahandler.QueuedApply, _ func(msg string)) error {
	return booksT7NotBuilt("RunQueuedApply")
}

func (a *booksT7Writer) RunQueuedOpResultCandidate(_ context.Context, _ metadatahandler.QueuedApply, _ func(msg string)) error {
	return booksT7NotBuilt("RunQueuedOpResultCandidate")
}

func (a *booksT7Writer) RunQueuedOrganize(_ context.Context, _ string, _ func(msg string)) error {
	return booksT7NotBuilt("RunQueuedOrganize")
}

// file: internal/server/books_t7_library_a4.go
// version: 1.0.1
// guid: 5e2a9c47-1b68-4d03-8f75-c4a1e0d93b28
// last-edited: 2026-11-28

package server

// Group A's fourth cluster: metadata.batch-save. Its three writer methods are
// one pipeline call each into HEAD's metafetch and organizer code, so each is one
// gated write stamped with the union of the store and file writes the call can
// make (the way WriteBackBooks and ImportITunesLibrary are), except
// SetLastWrittenAt, which is one store method and takes that method's own row.

import (
	"context"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7OrganizeLandingWrites are the writes the organize step of a write-back
// can make: organizeAfterWriteBack runs the organizer's OrganizeOneBook and then
// CommitLanding (batch_save_op.go), and metafetch's ensureLibraryCopy reaches the
// same code through CreateOrganizedVersion. Each entry has where a VTA call graph
// of HEAD (rooted at server.organizeAfterWriteBack and at
// metafetch.Service.WriteBackMetadataForBookContext, narrowed by chain and by
// reading the callers) found it:
//
//   - the copy that makes a version (CreateOrganizedVersion): CreateBook
//     organizer/service.go:2529, BatchCreateBookFiles :2586, DeleteBook :2219,
//     SetBookAuthors :2573, RecordPathChange :2544, UpdateBook :2648, ModifyBook
//     :2624, MarkNeedsRescan :2555 and :2556;
//   - the in-place landing (inPlaceLanding, reOrganizeMultiFileInPlace):
//     UpdateBookFile service.go:1152 and inplace_multifile.go:263 and :313,
//     ModifyBook service.go:1228, MarkNeedsRescan :1171, :1178 and
//     inplace_multifile.go:321, UpdateBook service.go:1490;
//   - the undo rows (RecordInPlaceMove inplace_multifile.go:463, recordAdoptChanges
//     journal_record.go:21): RecordOperationChange, the opchange: family, which
//     the tasks flip does not retire;
//   - the file move (organizer/organizer.go:1354): Reflink;
//   - the skip record (apply_failure.go:122 and :159): SetUserPreferenceForUser;
//   - the version hand-over (organizer's followListenerIdentity ->
//     merge.FollowVersionHandover, sync_follow.go:319 :474-:644, user_state_merge.go
//     :297 :299, follow_journaled.go:260): RepointSyncFileToBook, DeleteRaw,
//     NewUserStateProbe, ClearUserPositions, SetUserBookState, SetUserPosition,
//     SetUserPositionAt, and ModifyBook :507 (the winner's progress).
//
// Not here, though the call graph over-approximates to them through interface
// fan-out: merge.MergeBooks and the dedup engine's hash-match handler, the pending
// user-state repair loop (handOffLeftGroups, PendingRepairLoop,
// CompletePendingUserStateRepair), and the purge journal's replay. None is called
// from the organizer's landing code. No store call here writes an M4 source
// family (operation:, op_result:, operationlog:, opsummary:, opstate:, opv2:*).
var booksT7OrganizeLandingWrites = []string{
	"BatchCreateBookFiles", "ClearUserPositions", "CreateBook", "DeleteBook", "DeleteRaw",
	"MarkNeedsRescan", "ModifyBook", "NewUserStateProbe", "RecordOperationChange", "RecordPathChange",
	"Reflink", "RepointSyncFileToBook", "SetBookAuthors", "SetUserBookState", "SetUserPosition",
	"SetUserPositionAt", "SetUserPreferenceForUser", "UpdateBook", "UpdateBookFile",
}

// booksT7WriteBackBookWrites are the writes of metafetch.Service
// .WriteBackMetadataForBookContext beyond the landing's: the landing itself (its
// lockLibraryCopy -> ensureLibraryCopy -> createUsableLibraryCopy runs
// OrganizeOneBook and CommitLanding), plus
//
//   - the tag write and cover embed (fileops/write_tags_safe.go: a temp file and a
//     rename, FileTagWrite; the hashes it changed, UpdateBookFileHashes :366; a
//     provenance event, AppendFileEvent :426);
//   - the book's stamps, metafetch/service_writeback.go:1127 SetLastWrittenAt,
//     :1134 MarkNeedsRescan and :1110 and service.go:816 RecordMetadataChange.
//
// The activity rows (service_writeback.go:~1117, service.go:~830) are not a
// resource a gated call stamps; the kind declares ResActivity itself.
var booksT7WriteBackBookWrites = append(append([]string(nil), booksT7OrganizeLandingWrites...),
	"AppendFileEvent", "FileTagWrite", "RecordMetadataChange", "SetLastWrittenAt", "UpdateBookFileHashes")

// booksT7BatchSaveLocalRows are the calls above that no shared table carries:
// FileTagWrite is a tag and cover write over the book's own file (the files
// resource, as the iTunes enrichment's tag write is).
func booksT7BatchSaveLocalRows() writer.Rows {
	return writer.Rows{"FileTagWrite": {ops.ResFiles}}
}

// booksT7RowOf is the union of the rows of methods, each looked up in the shared
// table, then the metafetch apply rows, the raw family rows and locals. A method
// with no row in any of them is left out of the union and named in missing: the
// adapter files hold no panic, and a call that has no row cannot be stamped, so
// the gate refuses it at run time rather than the union quietly covering it.
// TestBooksT7A4_EffectsAreTheRows fails on any name in missing.
func booksT7RowOf(methods []string, locals writer.Rows) (row []ops.Resource, missing []string) {
	sources := []writer.Rows{writer.SharedRows(), writer.MetafetchApplyRows(), writer.RawRows(), locals}
	var rows [][]ops.Resource
	for _, m := range methods {
		found := false
		for _, src := range sources {
			if r, ok := src[m]; ok {
				rows = append(rows, r)
				found = true
				break
			}
		}
		if !found {
			missing = append(missing, m)
		}
	}
	return resources.Union(rows...), missing
}

// booksT7WriteBackBookRow is the row of WriteBackBook; booksT7OrganizeAfterWriteBackRow
// is the row of OrganizeAfterWriteBack (the landing alone).
func booksT7WriteBackBookRow() []ops.Resource {
	row, _ := booksT7RowOf(booksT7WriteBackBookWrites, booksT7BatchSaveLocalRows())
	return row
}

func booksT7OrganizeAfterWriteBackRow() []ops.Resource {
	row, _ := booksT7RowOf(booksT7OrganizeLandingWrites, booksT7BatchSaveLocalRows())
	return row
}

// booksT7SetLastWrittenAtRow is the store method's own row: the metafetch apply
// rows' entry for it (books, metadata_cache, indexes).
func booksT7SetLastWrittenAtRow() []ops.Resource {
	return writer.MetafetchApplyRows()["SetLastWrittenAt"]
}

// booksT7BatchSaveRow is what the kind's run can write through the gate: the
// union of its three gated methods' rows. The kind declares it plus the activity
// log, so a gated write outside it is refused.
func booksT7BatchSaveRow() []ops.Resource {
	return resources.Union(booksT7WriteBackBookRow(), booksT7OrganizeAfterWriteBackRow(), booksT7SetLastWrittenAtRow())
}

// booksT7LibraryRowsA4 are this file's gated methods, by method.
func booksT7LibraryRowsA4() writer.Rows {
	return writer.Rows{
		"OrganizeAfterWriteBack": booksT7OrganizeAfterWriteBackRow(),
		"SetLastWrittenAt":       booksT7SetLastWrittenAtRow(),
		"WriteBackBook":          booksT7WriteBackBookRow(),
	}
}

// WriteBackBook rewrites bookID's audio tags from its row as headBatchSave does
// (metafetch's WriteBackMetadataForBookContext, unattended), as one gated write
// of booksT7WriteBackBookRow.
func (a *booksT7Writer) WriteBackBook(ctx context.Context, bookID string) (int, error) {
	if err := a.a.need("WriteBackBook", "metadataFetchService"); err != nil {
		return 0, err
	}
	return writer.Value(ctx, a.gate, "WriteBackBook", writer.Ref(string(ops.ResBooks), bookID), func() (int, error) {
		return headBatchSave{s: a.a.s}.WriteBackBook(ctx, bookID)
	})
}

// SetLastWrittenAt stamps the book's last-written time as headBatchSave does,
// as one gated write of the store method's row.
func (a *booksT7Writer) SetLastWrittenAt(bookID string, at time.Time) error {
	if err := a.a.need("SetLastWrittenAt", "store"); err != nil {
		return err
	}
	return a.gate.Err(context.Background(), "SetLastWrittenAt", writer.Ref(string(ops.ResBooks), bookID), func() error {
		return headBatchSave{s: a.a.s}.SetLastWrittenAt(bookID, at)
	})
}

// OrganizeAfterWriteBack organizes one book and commits the landing as
// headBatchSave does (organizeAfterWriteBack with a per-item activity logger), as
// one gated write of booksT7OrganizeAfterWriteBackRow.
func (a *booksT7Writer) OrganizeAfterWriteBack(bookID, operationID string) (bool, error) {
	if err := a.a.need("OrganizeAfterWriteBack", "metadataFetchService", "organizeService", "store"); err != nil {
		return false, err
	}
	return writer.Value(context.Background(), a.gate, "OrganizeAfterWriteBack", writer.Ref(string(ops.ResBooks), bookID), func() (bool, error) {
		return headBatchSave{s: a.a.s}.OrganizeAfterWriteBack(bookID, operationID)
	})
}

func init() {
	booksT7Built["OrganizeAfterWriteBack"] = true
	booksT7Built["SetLastWrittenAt"] = true
	booksT7Built["WriteBackBook"] = true
}

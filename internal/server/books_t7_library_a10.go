// file: internal/server/books_t7_library_a10.go
// version: 1.0.0
// guid: 4a7c2e91-8b35-4d06-9f1a-6e0d3c5b7a28
// last-edited: 2026-11-28

package server

// Group A's tenth cluster: library.organize. PerformOrganize is one opaque
// pipeline call into organizer.Service.PerformOrganizeStats, so it is one gated
// write stamped with the union of the store and file writes the call can make,
// the way WriteBackBooks and ImportITunesLibrary are.
//
// The call is the landing code a4 traced (booksT7OrganizeLandingWrites: the
// organizer's OrganizeOneBook / CommitLanding, the in-place and copy landings,
// the undo rows, the version hand-over's user-state carry and the skip record),
// plus the two steps PerformOrganizeStats runs around it:
//
//   - the database backup that precedes every run (autoBackup, service.go:705:
//     backup.CreateBackupWithCheckpoint or backup.CreateBackup, an archive and a
//     checkpoint directory on disk and the rotation of older archives; no store
//     row): DatabaseBackup, the files resource;
//   - the metadata fetch FetchMetadataFirst runs per book (service.go:363-407
//     through the FetchMetadataForBook callback audiobooks/organize.go:54 wires to
//     metafetch.Service.FetchMetadataForBook, Unattended). It is the same call the
//     iTunes import's enrichment makes, so it has the same writes
//     (booksT7ITunesImportWrites traces them): ModifyBook, ModifyBookAuthors,
//     SetBookNarrators, CreateAuthor (authorcredit.ResolveBook,
//     metafetch/service_apply.go:162), CreateSeries, RecordMetadataChange,
//     Upsert/DeleteMetadataFieldState, the answer cache rows, the cover download and
//     tag write, UpdateBookFileHashes, AppendFileEvent, MarkNeedsRescan and
//     SetLastWrittenAt.
//
// A VTA call graph rooted at organizer.Service.PerformOrganizeStats reached the
// landing's writes and, through that callback, DeleteMetadataFieldState,
// UpsertMetadataFieldState, ModifyBookAuthors, SetLastWrittenAt and
// RecordMetadataChange. It also reaches merge.MergeBooks and the dedup engine
// through interface fan-out, which the organizer never calls (a4's list says
// why). Not here either: Service.PerformOrganizeWithID's operations.ClearState
// (an opstate: row, retired under the tasks flip) is never called, because the
// core calls PerformOrganize; Service.TriggerAutomaticRescan, which enqueues
// library.scan, has no caller in the code the run reaches; OrganizeHooks has no
// setter outside tests.
//
// The run's log lines reach the activity log through logger.InfoCtx in
// libraryOrganizeCore, which the kind declares itself (ResActivity, as HEAD did).

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7LibraryOrganizeEnrichmentWrites are the writes of the metadata fetch
// that FetchMetadataFirst runs, as booksT7ITunesImportWrites lists them for the
// iTunes enrichment, and the backup that precedes the run.
var booksT7LibraryOrganizeEnrichmentWrites = []string{
	"AppendFileEvent", "CreateAuthor", "CreateSeries", "DatabaseBackup", "DeleteMetadataFieldState",
	"DownloadCover", "FileTagWrite", "ModifyBookAuthors", "RecordMetadataChange", "SetBookNarrators",
	"SetLastWrittenAt", "SetRaw/metadata_fetch_cache", "SetRaw/pcache", "UpdateBookFileHashes",
	"UpsertMetadataFieldState",
}

// booksT7LibraryOrganizeWrites are every write PerformOrganize can make.
func booksT7LibraryOrganizeWrites() []string {
	return append(append([]string(nil), booksT7OrganizeLandingWrites...), booksT7LibraryOrganizeEnrichmentWrites...)
}

// booksT7LibraryOrganizeLocalRows are the calls above that no shared table
// carries: the enrichment's two file writes (booksT7ITunesLocalRows) and the
// backup's archive and checkpoint directory.
func booksT7LibraryOrganizeLocalRows() writer.Rows {
	rows := booksT7ITunesLocalRows()
	rows["DatabaseBackup"] = []ops.Resource{ops.ResFiles}
	return rows
}

// booksT7LibraryOrganizeRow is the union of the rows of PerformOrganize's writes.
func booksT7LibraryOrganizeRow() []ops.Resource {
	row, _ := booksT7RowOf(booksT7LibraryOrganizeWrites(), booksT7LibraryOrganizeLocalRows())
	return row
}

// booksT7LibraryRowsA10 are this file's gated methods, by method.
func booksT7LibraryRowsA10() writer.Rows {
	return writer.Rows{"PerformOrganize": booksT7LibraryOrganizeRow()}
}

// PerformOrganize organizes the request's books as headLibraryOrganize does
// (organizer.Service.PerformOrganize), as one gated write of booksT7LibraryOrganizeRow.
// The run's own error, organizer.ErrOrganizeCanceled included, comes back through
// the gate as it is, so the core still tells a cancel from a failure. The organize
// moves files, so a preview run is refused before the service is reached.
func (a *booksT7Writer) PerformOrganize(ctx context.Context, req *OrganizeRequest, log logger.Logger) error {
	if err := a.a.need("PerformOrganize", "organizeService"); err != nil {
		return err
	}
	return a.gate.Err(ctx, "PerformOrganize", writer.Ref(string(ops.ResBooks), ""), func() error {
		return headLibraryOrganize{s: a.a.s}.PerformOrganize(ctx, req, log)
	})
}

func init() { booksT7Built["PerformOrganize"] = true }

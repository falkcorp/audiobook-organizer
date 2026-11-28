// file: internal/server/books_t7_itunes.go
// version: 1.0.0
// guid: 7c3e9a15-4d82-4b60-a1f7-0e5b8d2c6a93
// last-edited: 2026-11-28

package server

// Group A's third cluster: books.itunes.import. The importer holds its store
// itself (itunesservice.Importer), so the import is one opaque pipeline call, not
// a store call: ImportITunesLibrary is one gated write stamped with the union of
// the store and file writes the pipeline can make, the way WriteBackBooks is
// (books_t7_adapter.go). The fence admits that union against the kind's Effects.
//
// The importer's v1 checkpoint (LoadCheckpoint, SaveCheckpoint, ClearState:
// opstate: rows, retired under the tasks flip) is gone from the importer. HEAD
// registers the op with ResumeDrop, so a restart drops the run and nothing ever
// read the checkpoint it wrote; internal/itunes/service/importer.go no longer
// takes a resume index.

import (
	"context"
	"errors"

	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	itunesservice "github.com/falkcorp/audiobook-organizer/internal/itunes/service"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7ITunesImportWrites are the writes the import can make, each with where
// the trace found it. The trace is a read of the importer package plus a VTA call
// graph rooted at every function of internal/itunes/service and at the three
// calls it makes through an interface or a func field: metafetch's
// FetchMetadataForBook (the enrichment, Unattended) and the organizer's
// OrganizeSingleFile and OrganizeBookDirectory. The graph also reaches
// internal/merge, organizer.Service and the maintenance plugin's writers through
// the shared apply code; none is on the import's path, because the enrichment's
// file step is FinishAutoFetchFileWork, which never renames or merges
// (metafetch/service_files.go:655-700), and those methods are left out.
//
//   - the importer's own store writes: CreateBook importer.go:509, CreateBookFile
//     :319, UpdateBookFile :1632 and :1653, ModifyBook :743 :785 :1196 :1353
//     :1733, SetBookAuthors :557 and :564, ModifyBookAuthors :1201, CreateSeries
//     :2217, CreateExternalIDMapping :535, SaveLibraryFingerprint :687;
//   - the author it resolves: CreateAuthor authorcredit/authorcredit.go:1316;
//   - the version-primary hand-off: ModifyBook versionprimary/ensure.go:700 and
//     :746 (its EnsureStore has no other write);
//   - the organize copy: Reflink organizer/organizer.go:1354 (the copy and the
//     removal of a rolled-back copy are file writes);
//   - the enrichment's apply (metafetch.Service.FetchMetadataForBook): ModifyBook
//     apply_history.go:1038 and service_apply.go:1224, SetBookAuthors
//     service_apply.go:551, SetBookNarrators :554, CreateSeries :233,
//     RecordMetadataChange apply_history.go:169 and :367,
//     Upsert/DeleteMetadataFieldState state_snapshot.go:110 and :121 (the
//     fetched-value state, persistFetchedMetadata), the answer cache (pcache: and
//     metadata_fetch_cache: rows, service_fetch.go PutCachedMetadataFetch);
//   - its file step (FinishAutoFetchFileWork): the cover download and embed
//     (saveCover, service_apply.go:1181) and the tag write (WriteTagsSafe,
//     fileops/write_tags_safe.go:285 temp file and :94 rename), which records
//     the hashes it changed (UpdateBookFileHashes :366), a provenance event
//     (AppendFileEvent :426) and the book's rescan and last-written stamps
//     (MarkNeedsRescan, SetLastWrittenAt, RecordMetadataChange
//     metafetch/service_writeback.go:1134, :1127, :1110).
//
// Not here: the ASIN backfill queue the enrichment feeds (queueIdentifierBackfill
// adds to an in-memory queue, asin_backfill_queue.go:107, no store call), the
// activity rows (the activity log is not a resource a gated call stamps; the
// kind's own EmitActivityInfo and FlushActivityOp write it), and the
// plugin.EventBookImported subscribers the importer notifies (separate handlers,
// not part of this body). HEAD also declared settings and user_state: nothing in
// the trace writes either (the import's playlist step only logs tags,
// importer.go:572-576), so both are dropped.
var booksT7ITunesImportWrites = []string{
	"CreateAuthor", "CreateBook", "CreateBookFile", "CreateExternalIDMapping", "CreateSeries",
	"DownloadCover", "FileTagWrite", "MarkNeedsRescan", "ModifyBook", "ModifyBookAuthors",
	"RecordMetadataChange", "Reflink", "SaveLibraryFingerprint", "SetBookAuthors",
	"SetBookNarrators", "SetLastWrittenAt", "UpdateBookFile", "UpdateBookFileHashes",
	"UpsertMetadataFieldState", "DeleteMetadataFieldState", "AppendFileEvent",
	"SetRaw/pcache", "SetRaw/metadata_fetch_cache",
}

// booksT7ITunesLocalRows are the rows of the calls in booksT7ITunesImportWrites
// that neither the shared table nor the metafetch apply rows carry:
// CreateExternalIDMapping writes the ext_id: primary row and its book-keyed
// reverse row (store/pebble_store_externalids.go:33-57), the family
// keyfamilies.go:135 calls "external id mappings" (external_ids); DownloadCover
// and FileTagWrite are the two file writes the enrichment makes (a cover file
// under the root, a tag write over the book's own file).
func booksT7ITunesLocalRows() writer.Rows {
	return writer.Rows{
		"CreateExternalIDMapping": {ops.ResExternalIDs},
		"DownloadCover":           {ops.ResFiles},
		"FileTagWrite":            {ops.ResFiles},
	}
}

// booksT7ITunesImportRow is the union of the rows of booksT7ITunesImportWrites,
// each looked up in the shared table, then the metafetch apply rows, the raw
// family rows and the local rows. A call with no row is a panic at build time,
// not a silently smaller union.
func booksT7ITunesImportRow() []ops.Resource {
	sources := []writer.Rows{writer.SharedRows(), writer.MetafetchApplyRows(), writer.RawRows(), booksT7ITunesLocalRows()}
	var rows [][]ops.Resource
	for _, m := range booksT7ITunesImportWrites {
		found := false
		for _, src := range sources {
			if row, ok := src[m]; ok {
				rows = append(rows, row)
				found = true
				break
			}
		}
		if !found {
			panic("books t7: itunes import write " + m + " has no row")
		}
	}
	return resources.Union(rows...)
}

// booksT7LibraryRowsA3 are this file's gated methods, by method.
func booksT7LibraryRowsA3() writer.Rows {
	return writer.Rows{"ImportITunesLibrary": booksT7ITunesImportRow()}
}

// errITunesImporterMissing is HEAD's refusal when the service has no importer
// (itunesImportCore: "iTunes importer not initialized"). HEAD reached it only for
// a nil service; a disabled service has a nil Importer, and HEAD's body then
// called Execute on it and panicked, so the adapter refuses that case too.
var errITunesImporterMissing = errors.New("itunes-import: iTunes importer not initialized")

// ImportITunesLibrary runs the importer for the run, as headITunesImportWriter
// does (Importer.Execute), as one gated write of booksT7ITunesImportRow.
func (a *booksT7Writer) ImportITunesLibrary(ctx context.Context, opID string, req itunesservice.ImportRequest, log logger.Logger) error {
	svc := a.a.s.itunesSvc
	if svc == nil || svc.Importer == nil {
		return errITunesImporterMissing
	}
	return a.gate.Err(ctx, "ImportITunesLibrary", writer.Ref(string(ops.ResBooks), ""), func() error {
		return headITunesImportWriter{importer: svc.Importer}.ImportITunesLibrary(ctx, opID, req, log)
	})
}

func init() {
	booksT7Built["ImportITunesLibrary"] = true
}

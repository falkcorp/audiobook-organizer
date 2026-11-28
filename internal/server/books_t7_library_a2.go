// file: internal/server/books_t7_library_a2.go
// version: 1.0.0
// guid: 5b8e2d71-3c4a-4f06-a9d3-1e7c60b2f845
// last-edited: 2026-11-28

package server

// Group A's second cluster of real t7 bodies: library.transcode,
// library.purge-soft-deleted and diagnostics.ai-analyze. Each body calls the
// implementation HEAD's head* shell calls (headLibraryTranscode,
// headPurgeSoftDeleted, headDiagnosticsAIStore), and each write goes through the
// run's gate, stamped with the traced row of that call. books.itunes.import is
// not in this cluster: the importer's fingerprint family has no resource to
// declare yet, so ImportITunesLibrary stays unbuilt and the door leaves the kind
// out.

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/transcode"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// booksT7TranscodeRow is the file the transcode writes: transcode.Transcode
// reads two store rows (GetBookByID, GetBookFiles; its transcodeStore has no
// write) and renames the ffmpeg output into place (transcode.go:413), removing
// the originals it replaces (:241, :482).
func booksT7TranscodeRow() []ops.Resource { return []ops.Resource{ops.ResFiles} }

// booksT7RecordVersionRow is what recordTranscodedVersion writes
// (server/transcode_version.go): CreateBook :164 for the output's row,
// CreateBookFile :118 for its one file, and ModifyBook for the group hand-off
// (transcodeLockedGroupWrite :174 and versionprimary.Crown and
// EnsureSinglePrimary, whose store surface is EnsureStore: ModifyBook alone).
func booksT7RecordVersionRow() []ops.Resource {
	shared := writer.SharedRows()
	return resources.Union(shared["CreateBook"], shared["CreateBookFile"], shared["ModifyBook"])
}

// booksT7PurgeRow is the purge's row. RunPurge is the one engine under both the
// interactive op and the unattended auto purge: PurgeSoftDeletedUnattended is
// RunPurge with Unattended set (audiobooks/service_single.go:343), and F5-10
// traced that chain as the shared table's RunAutoPurgeSoftDeleted row (the carry,
// DeleteBook, the external id tombstones, the bytes it removes and the pending
// removal journal). HEAD declared books alone.
func booksT7PurgeRow() []ops.Resource {
	return writer.SharedRows()["RunAutoPurgeSoftDeleted"]
}

// booksT7LibraryRowsA2 are this file's gated methods, by method.
func booksT7LibraryRowsA2() writer.Rows {
	return writer.Rows{
		"Transcode":     booksT7TranscodeRow(),
		"RecordVersion": booksT7RecordVersionRow(),
		"RunPurge":      booksT7PurgeRow(),
	}
}

// Transcode writes the M4B output file, as headLibraryTranscode.Transcode does.
func (a *booksT7Writer) Transcode(ctx context.Context, opts transcode.TranscodeOpts, progress operations.ProgressReporter) (string, error) {
	if err := a.a.need("Transcode", "store"); err != nil {
		return "", err
	}
	return writer.Value(ctx, a.gate, "Transcode", writer.Ref(string(ops.ResFiles), ""), func() (string, error) {
		return headLibraryTranscode{s: a.a.s}.Transcode(ctx, opts, progress)
	})
}

// RecordVersion records the output as a new version as headLibraryTranscode
// does (recordTranscodedVersion), as one gated write of booksT7RecordVersionRow.
func (a *booksT7Writer) RecordVersion(ctx context.Context, original *database.Book, outputPath string, bitrate int, rootDir string, logf func(level string, msg string)) (*database.Book, bool, error) {
	if err := a.a.need("RecordVersion", "store"); err != nil {
		return nil, false, err
	}
	var nb *database.Book
	var inPlace bool
	err := a.gate.Err(ctx, "RecordVersion", writer.Ref(string(ops.ResBooks), ""), func() error {
		var e error
		nb, inPlace, e = headLibraryTranscode{s: a.a.s}.RecordVersion(ctx, original, outputPath, bitrate, rootDir, logf)
		return e
	})
	return nb, inPlace, err
}

// RunPurge is the purge as one gated write of booksT7PurgeRow, through the
// audiobook service as headPurgeSoftDeleted calls it.
func (a *booksT7Writer) RunPurge(ctx context.Context, opts audiobooks.PurgeOptions) (*audiobooks.PurgeResult, error) {
	if err := a.a.need("RunPurge", "audiobookService"); err != nil {
		return nil, err
	}
	return writer.Value(ctx, a.gate, "RunPurge", writer.Ref(string(ops.ResBooks), ""), func() (*audiobooks.PurgeResult, error) {
		return headPurgeSoftDeleted{svc: a.a.s.audiobookService}.RunPurge(ctx, opts)
	})
}

// RunPurgePreview classifies the trash with DryRun set, on the read view. Its
// walk is previewOne (audiobooks/purge_run.go:230), which plans and decides and
// writes no row and removes no file; the only state it keeps is the in-memory
// preview record (rememberPreview, purge_files.go:534). HEAD called RunPurge
// itself for it, as headPurgeSoftDeleted.RunPurgePreview does.
func (a *booksT7Store) RunPurgePreview(ctx context.Context, opts audiobooks.PurgeOptions) (*audiobooks.PurgeResult, error) {
	if err := a.a.need("RunPurgePreview", "audiobookService"); err != nil {
		return nil, err
	}
	return headPurgeSoftDeleted{svc: a.a.s.audiobookService}.RunPurgePreview(ctx, opts)
}

// LogActivityBatch is an activity-log write, made as HEAD made it
// (headT7Activity over the server's activity writer). Ungated, like
// EmitActivityInfo and FlushActivityOp: the activity log is not a books
// resource and the shared table has no row for it.
func (a *booksT7Writer) LogActivityBatch(opID string, batchType string, source string, item activity.BatchItem) {
	headT7Activity{w: a.a.s.activityWriter}.LogActivityBatch(opID, batchType, source, item)
}

// CollectDiagnosticsBooks reads every book, as headDiagnosticsAIStore does
// (diagnostics.Service.CollectAllBooks pages GetAllBooksCore; no write).
func (a *booksT7Store) CollectDiagnosticsBooks() ([]database.BookCore, error) {
	if err := a.a.need("CollectDiagnosticsBooks", "diagnosticsService", "store"); err != nil {
		return nil, err
	}
	return headDiagnosticsAIStore{s: a.a.s}.CollectDiagnosticsBooks()
}

func init() {
	for _, m := range []string{"Transcode", "RecordVersion", "RunPurge", "RunPurgePreview", "LogActivityBatch", "CollectDiagnosticsBooks"} {
		booksT7Built[m] = true
	}
}

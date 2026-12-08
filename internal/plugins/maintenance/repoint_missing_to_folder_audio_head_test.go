// file: internal/plugins/maintenance/repoint_missing_to_folder_audio_head_test.go
// version: 1.0.0
// guid: 5ce0e43a-85cd-4590-9f05-b81efc969453
// last-edited: 2026-12-07

// Package maintenance — maintenance.repoint-missing-to-folder-audio.
//
// WHY: about 7,000 ABS-visible books (database.ABSLibraryFilter) read
// duration 0 because their active book_file rows point at audio that is no
// longer on disk. The usual shape is a chapter-split book whose chapters were
// later consolidated into one file in the same folder:
//
//	row says   …/Eldest/Eldest/Eldest - 330.mp3   (gone; 330 such rows)
//	folder has …/Eldest/Eldest/Eldest.m4b         (one file)
//
// The rows still say Missing=false (the stored flag only changes when a scan
// or repair notices; the files API's file_exists was !Missing until
// 2026-10-05 and now stats), and ABS sums the per-file durations, so the book
// reads 0. maintenance.missing-file-repoint cannot reach these: it derives a
// target from the row's own name (track-slash shape) or from a single-file
// book's path with an exact size match, and a consolidated file matches
// neither. This op looks at what is ACTUALLY in the book's folder instead.
//
// Per book (owner decision 2026-09-25, "Repoint to the real file"):
//
//  1. Stat every active (Missing=false) row. Only os.IsNotExist is "missing".
//  2. Pick the book's folder: the one existing directory of its missing rows,
//     else book.file_path (a directory, or the directory of a file). It must
//     lie under the library root and outside every iTunes root.
//  3. List the audio files in that folder (non-recursive) and drop every file
//     another live book already references (BookFilesAtPath for rows,
//     LiveBookIDsAtPath for books that own a file through book.file_path) and
//     every file this book's own rows already point at.
//  4. Decide:
//     - consolidated: every active row is missing, and the folder holds exactly
//     one unowned audio file whose size is plausible for the rows' total
//     size. ONE row (the first by disc, track, path) is repointed to the file;
//     the others are marked Missing=true.
//     - size-match: every missing row has exactly one unowned file of exactly
//     its recorded size, and no two rows share a file. Each row is
//     repointed; nothing else changes.
//     - ambiguous: anything else, with a reason. Nothing is written.
//  5. Fill the repointed rows' Duration with bookfileaudio.EnsureDuration (a
//     bounded header read, no decode), then write the book's rows in ONE
//     UpdateBookFiles call, which recomputes the book's aggregates.
//
// SUPERSEDED ROWS: the book_file model has no "superseded" field. A row that no
// longer describes a file on disk is represented the same way
// maintenance.mark-missing-files represents it: Missing=true, every other field
// untouched. Rows are NEVER deleted.
//
// Guards, each a reason in the report:
//   - folder-shared-with-other-book: the folder holds audio another live book
//     references. A lone unowned file beside another book's chapters is a
//     stray (a 284 KB "53.mp3" beside "Core Construction - NN.mp3" on prod),
//     not the consolidation of this book.
//   - size-implausible / size-unverifiable: the one candidate's size is far
//     from the missing rows' total, or no row recorded a size.
//   - superseded-rows-carry-duration: a row that would be marked missing has a
//     known duration. ABS sums EVERY row including missing ones, and
//     database.ComputeBookRuntime counts a missing row with no content twin, so
//     the book would read the chapters' time PLUS the consolidated file's.
//   - target-collision: two books plan the same target. Decided in a serial
//     pass over every book's plan, so the outcome never depends on scheduling.
//   - itunes-path: a row, folder or target under an iTunes root is never
//     written (books/itunes/** is the live iTunes library).
//   - itunes-path-unmappable: a repointed row carries an iTunes link, and the
//     configured library -> iTunes path mapping (metafetch.ComputeITunesPath,
//     the one organize, path-reconcile and recompute-itunes-paths use) gives
//     no path for its new file. An empty or guessed itunes_path is never
//     written.
//
// ITUNES-LINKED ROWS (owner decision 2026-09-25, "Repoint + fix iTunes path"):
// a repointed row that carries an iTunes link (itunes_path or a persistent ID)
// gets itunes_path rewritten to its NEW file's mapped path; the persistent ID
// is kept, so the same iTunes track now points at the new file. Only repointed
// rows change: a consolidation's superseded rows (Missing=true) keep their
// itunes_path and PID, and a row with no link is not given one. After a book
// with a changed itunes_path is written it is enqueued for iTunes write-back,
// whose batcher emits a location update for every PID whose itunes_path
// differs from the ITL's current location. The book-level itunes_sync_status
// "dirty" value is NOT set: nothing reads it (GetITunesDirtyBooks has no
// production caller), so the enqueue is the only thing that moves the track.
//
// CONCURRENCY: three phases, like missing-file-repoint. (1) a parallel stat of
// every scoped book's active rows; (2) a parallel per-book plan (directory
// listing, ownership lookups, header probe), read-only; a serial collision
// pass; (3) a parallel per-book write. Items are books, targets are disjoint
// after the collision pass, so no two workers ever touch the same row or file.
package maintenance

import (
	"context"
	"encoding/json"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p rfParams) dryRun() (bool, error) {
	return opmode.ResolveDryRun("maintenance.repoint-missing-to-folder-audio", p.DryRunSnake, p.DryRun)
}

// rfEnv is everything one HEAD run reads besides its params: what the tests and
// HEAD's shell hand repointMissingToFolderAudio, which turns it into the core's
// env.
type rfEnv struct {
	store       rfStore
	rootDir     string
	itunesRoots []string
	scan        ScanController
	queue       OpQueueReader
	// itunesPathFor maps a library file path to the iTunes location recorded
	// in itunes_path, or "" when no mapping covers it. nil means no mapping.
	itunesPathFor func(string) string
	// probeLog receives the plan-time probe's log lines. nil: durLog in a dry
	// run, bookfileaudio's own logger otherwise. A seam for tests.
	probeLog logger.LevelLogger
}

func (p *Plugin) repointMissingToFolderAudioDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.repoint-missing-to-folder-audio",
		Preview:         sdk.PreviewSpec{Params: rfParams{}},
		DisplayName:     "Repoint missing book files to the audio in their folder",
		Description:     rfHelp,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.repoint-missing-to-folder-audio",
		// Same write-set as missing-file-repoint: never beside another op that
		// rewrites book_file rows (fs-regroup-xml looks a path up and then
		// creates a row for it).
		Writes: []sdk.Resource{sdk.ResBookFiles},
		// ResumeRequeue: an apply interrupted by a restart re-runs from the start.
		// That is safe: each book is written in one UpdateBookFiles call, and a
		// repointed row is no longer missing, so it is not selected again.
		ResumePolicy: sdk.ResumeRequeue,
		Cancellable:  true,
		// The prologue (every book_file row, every book page) runs before the
		// first RunItems tick, like missing-file-repoint's; all three phases
		// then stamp liveness per item.
		Liveness:     sdk.LivenessRunItems,
		Capabilities: []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:          p.runRepointMissingToFolderAudio,
	}
}

func (p *Plugin) runRepointMissingToFolderAudio(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params rfParams
	if err := decodeStrictParams(raw, &params); err != nil {
		return fmt.Errorf("%s: decode params: %w", rfOpName, err)
	}
	ops := p.deps.OpsStore()
	if ops == nil {
		return fmt.Errorf("database not initialized")
	}
	store, ok := any(ops).(rfStore)
	if !ok {
		return fmt.Errorf("%s: store cannot list book_file rows at a path; refusing to run", rfOpName)
	}
	// Fail closed like repoint-unrecorded-renames: with no resolvable iTunes
	// roots the op cannot prove a path is outside them.
	roots, err := itunesProtectedRoots()
	if err != nil {
		return fmt.Errorf("%s: resolve iTunes roots: %w", rfOpName, err)
	}
	reportPath, err := p.resolveReportPath(params.ReportPath, opReportFileName(reporter, rfOpName))
	if err != nil {
		return fmt.Errorf("%s: %w", rfOpName, err)
	}
	env := rfEnv{store: store, rootDir: p.deps.RootDir(), itunesRoots: roots,
		scan: p.deps, queue: p.deps.OperationQueueStore(),
		// The same mapping organize, path-reconcile, path-repair and
		// recompute-itunes-paths write itunes_path with.
		itunesPathFor: rfProductionITunesPathFor()}
	report, runErr := repointMissingToFolderAudio(ctx, env, params, reporter)
	if report != nil {
		rfConclude(t6g7HeadEnv(reporter, false), reportPath, report)
	}
	return runErr
}

// repointMissingToFolderAudio is HEAD's entry to the core: the mode comes from
// the params (dry run unless the params say otherwise), the writer and the scan
// stand-down are built only for an apply.
func repointMissingToFolderAudio(ctx context.Context, env rfEnv, params rfParams, reporter sdk.Reporter) (*rfReport, error) {
	dryRun, err := params.dryRun()
	if err != nil {
		return rfNewReport(true), fmt.Errorf("%s: %w", rfOpName, err)
	}
	ce := rfCoreEnv{
		t6g7Env: t6g7HeadEnv(reporter, !dryRun),
		Reads:   env.store, Queue: env.queue, RootDir: env.rootDir,
		ITunesRoots: env.itunesRoots, ITunesPathFor: env.itunesPathFor, ProbeLog: env.probeLog,
	}
	if !dryRun {
		ce.Writer = env.store
		ce.StandDown = t6g7HeadStandDown(env.scan, reporter)
	}
	return repointMissingToFolderAudioCore(ctx, params, ce)
}

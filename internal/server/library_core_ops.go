// file: internal/server/library_core_ops.go
// guid: 3c4d5e6f-7a8b-9c0d-1e2f-3a4b5c6d7e8f

// library_core_ops registers the scan, organize, and transcode OperationDefs
// that previously went through the legacy BridgeQueue.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/transcode"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	"github.com/falkcorp/mediacore/entity"
	logging "github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/tasks"
	ulid "github.com/oklog/ulid/v2"
)

type libraryOrganizeParams struct {
	FolderPath *string `json:"folder_path,omitempty"`
	// omitzero, not omitempty: an explicit empty list means "organize these
	// zero books" and must survive the marshal for EnqueueOp. omitempty
	// dropped it, and an absent book_ids decodes to nil, which means the
	// whole library. omitzero still omits nil, so today's bytes are unchanged.
	BookIDs            []string `json:"book_ids,omitzero"`
	FetchMetadataFirst bool     `json:"fetch_metadata_first"`
	// RequireReadableAudio asks for the organize audio gate on a run that names
	// its books, where it is otherwise off (see organizeEnforcesAudioGate). Set
	// by an enqueuer acting on its own initiative for specific books, such as
	// import's auto_organize; a user's explicit pick leaves it unset.
	RequireReadableAudio bool `json:"require_readable_audio,omitempty"`
}

// organizeEnforcesAudioGate reports whether a library.organize run holds back
// books whose audio shows a recorded fault (organizer.Request.RequireReadableAudio).
//
// The rule is about who chose the books. A run that names none (the scheduled
// library_organize task, the "organize library" action, a folder_path scope)
// chose them by sweep, so it is automatic and bulk and the gate is on: without
// it the nightly run copied and version-linked, hours later, exactly the books
// the post-scan hook had just held back. A run that names its books
// (BookIDs) was a person picking them, or an automation acting for one, and the
// person's pick stands: the gate is off, unless the enqueuer says otherwise by
// setting RequireReadableAudio, which is what an automatic enqueuer such as
// import's auto_organize does. The explicit paths that never come through this
// op (the single-book organize handler, batch save, organize-when-scanned,
// in-place re-organize) are user requests for one book and are not gated.
func organizeEnforcesAudioGate(p libraryOrganizeParams) bool {
	return len(p.BookIDs) == 0 || p.RequireReadableAudio
}

type libraryTranscodeParams struct {
	BookID       string `json:"book_id"`
	OutputFormat string `json:"output_format"`
	Bitrate      int    `json:"bitrate"`
	KeepOriginal bool   `json:"keep_original"`
}

// RegisterLibraryScanOp registers the "library.scan" v2 OperationDef.
func (s *Server) RegisterLibraryScanOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.libraryScanDef())
}

// Op ids of the library core definitions.
const (
	libraryScanOpID      = "library.scan"
	libraryImportOpID    = "library.import"
	libraryOrganizeOpID  = "library.organize"
	libraryTranscodeOpID = "library.transcode"
)

// libraryScanFullKind is the one native kind with no HEAD definition: the full
// sweep HEAD's library_scan_full task enqueues as library.scan with force_update
// and include_root_dir set (books.library.scan-full's schedule).
const libraryScanFullKind = tasks.Kind("books.library.scan-full")

// libraryScanDef is HEAD's definition of library.scan. Its Run is the v2 shell.
func (s *Server) libraryScanDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              libraryScanOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Library Scan",
		Description:     "Scan the library root directory for new, changed, or removed audiobook files.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		// 24h, raised from 4h on 2026-08-16. The 4h ceiling was not a safety
		// margin, it was a guillotine: measured against the production library
		// (63,044 books) a full scan runs at ~208 books/min, so it needed ~5h and
		// was killed at 4h having reached 41%. Every full scan was structurally
		// guaranteed to die before finishing, and the timeout kill looks identical
		// to a hang. A stuck scan is caught by the liveness check-in below, which
		// is the mechanism actually suited to detecting "stopped making progress";
		// a wall-clock ceiling only has to be loose enough not to fire on healthy
		// work.
		Timeout: 24 * time.Hour,
		// ResumeRestart, not ResumeDrop. Under ResumeDrop a restart abandoned the
		// scan and marked it interrupted_dropped — 8 of the 9 scans in the 30 days
		// to 2026-08-16 ended that way, and not one library.scan has ever reached
		// `completed`. They were not crashing; they were being discarded by policy.
		//
		// Discovery checkpoints only after persisting a root. A restart
		// may safely repeat the partial root because folder IDs are stable.
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: "library.scan",
		// ConcurrencyKey alone serializes RUNS but does not stop a second row
		// being QUEUED behind the first, and the enqueue-time dedupe that would
		// have caught it compares params BYTE-FOR-BYTE. That comparison cannot
		// hold for this def: ResumeRestart above merges the saved checkpoint
		// (resume_folder_path / resume_item_offset) into the row's params, so the
		// moment a scan has resumed even once its params no longer match a fresh
		// enqueue's. Every subsequent trigger logs "params differ — queueing a
		// second run" and stacks a duplicate. Observed on prod 2026-09-08: one
		// library.scan running at resume_count=2 with another queued behind it.
		//
		// DedupeQueuedRuns short-circuits the params comparison for this def.
		// That is the safe direction HERE and only here: a library scan is
		// one-run-per-def — it walks the whole root, so a second scan is the same
		// work, not a different selection. The incident the default guards
		// against (prod 2026-08-21, approving more books while
		// metadata.batch-apply-cached ran) was a set-parameterized def whose
		// params ARE the work list; dropping a request there loses books.
		// library.scan carries no such list, so there is nothing to lose.
		DedupeQueuedRuns:    true,
		DedupeSameActorOnly: true, // Children must inherit the requesting actor’s grants.
		Permissions:         []auth.Permission{auth.PermScanTrigger},
		Capabilities:        []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p scanner.LibraryScanParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("library.scan: decode params: %w", err)
				}
			}
			_, err := libraryScanCore(ctx, p, libraryScanEnv{
				t7Env:  t7HeadCheckpointing(t7HeadEnv(reporter, true), reporter),
				Writer: headLibraryScan{s: s},
			})
			return err
		},
	}
}

// libraryScanWriter is the writes of library.scan and library.import: the scan
// pipeline creates and updates books, files, authors and series, and runs the
// post-scan organize hook. It is the server's scan service.
type libraryScanWriter interface {
	// PerformScan scans req's folders (or the library) and records what it finds.
	PerformScan(ctx context.Context, req *scanner.ScanRequest, log logger.Logger) error
}

type fastScanWriter interface {
	PerformFastScan(context.Context, *scanner.ScanRequest, logger.Logger) (scanner.FastScanResult, error)
}

// pendingScanWriter is the write of books.library.scan-process: run drains one
// batch of pending folders through the deep scan pipeline. It is a t7Writer
// method so t7KindRows gives it a gate row; a gate call named outside t7Writer
// has no row and is refused before it runs.
type pendingScanWriter interface {
	ProcessPending(ctx context.Context, run func() error) error
}

type libraryScanEnv struct {
	t7Env
	Writer fastScanWriter
}

// headLibraryScan is HEAD's scan side: the server's scan service, called as
// HEAD's body called it.
type headLibraryScan struct{ s *Server }

func (h headLibraryScan) PerformScan(ctx context.Context, req *scanner.ScanRequest, log logger.Logger) error {
	return h.s.scanService.PerformScan(ctx, req, log)
}

func (h headLibraryScan) PerformFastScan(ctx context.Context, req *scanner.ScanRequest, log logger.Logger) (scanner.FastScanResult, error) {
	return h.s.discoverAndQueue(ctx, req, log, func(p processParams) error {
		if h.s.taskClient == nil || h.s.taskClient() == nil {
			return errors.New("scan queue client unavailable")
		}
		raw, err := json.Marshal(p)
		if err != nil {
			return err
		}
		_, err = h.s.taskClient().Start(ctx, scanProcessKind, tasks.StartRequest{Params: raw})
		return err
	})
}

func (s *Server) discoverAndQueue(ctx context.Context, req *scanner.ScanRequest, log logger.Logger, enqueue func(processParams) error) (scanner.FastScanResult, error) {
	result, err := s.scanService.PerformFastScan(ctx, req, log)
	if err != nil {
		return result, err
	}
	limit := 200
	if s.pendingBatchSize != nil {
		if n := s.pendingBatchSize(); n > 0 {
			limit = n
		}
	}
	// A scan of one folder (an import, a new import path) processes what it found
	// there and stops. Only a library scan and the queue's own schedule go on to
	// whatever else is waiting.
	oneFolder := req.FolderPath != nil && *req.FolderPath != ""
	return result, enqueueScanFolders(result.IDs, limit, oneFolder, enqueue)
}

func enqueueScanFolders(ids []string, limit int, bounded bool, enqueue func(processParams) error) error {
	if limit <= 0 {
		return errors.New("invalid scan batch size")
	}
	for len(ids) > 0 {
		n := min(limit, len(ids))
		p := processParams{IDs: ids[:n:n]}
		if bounded {
			p.MaxFolders = n
		}
		if err := enqueue(p); err != nil {
			return err
		}
		ids = ids[n:]
	}
	return nil
}

// Only discovery runs here. The queue is durable before enqueue, so the
// periodic pending check can recover a crash after a root checkpoint.
func libraryScanCore(ctx context.Context, p scanner.LibraryScanParams, env libraryScanEnv) (map[string]any, error) {
	req := &scanner.ScanRequest{FolderPath: p.FolderPath, ForceUpdate: p.ForceUpdate, IncludeRootDir: p.IncludeRootDir, ResumeFolderPath: p.ResumeFolderPath}
	if env.Checkpoint != nil {
		req.Checkpoint = func(cp scanner.ScanCheckpoint) {
			if err := env.Checkpoint(scanner.LibraryScanCheckpoint{ResumeFolderPath: cp.FolderPath}); err != nil {
				env.Log(slog.LevelWarn, "Could not save scan root checkpoint", slog.Any("error", err))
			}
		}
	}
	r, err := env.Writer.PerformFastScan(ctx, req, operations.LoggerFromReporter(env.reporter()))
	if errors.Is(err, context.Canceled) && env.Log != nil {
		source := "unknown"
		switch cause := context.Cause(ctx); {
		case errors.Is(cause, tasks.ErrCanceled):
			source = "operator"
		case errors.Is(cause, tasks.ErrShutdown):
			source = "shutdown"
		case errors.Is(cause, tasks.ErrQuiesced):
			source = "stand-down"
		}
		env.Log(slog.LevelInfo, "library scan canceled", slog.String("source", source))
	}
	result := map[string]any{"total_on_disk": r.TotalOnDisk, "known_unchanged": r.KnownUnchanged, "new": r.New, "changed": r.Changed, "dirty": r.Dirty, "leftover": r.Leftover, "missing": r.Missing, "pending_folders": r.PendingFolders, "left_alone_folders": r.LeftAloneFolders, "left_alone_files": r.LeftAloneFiles, "root_unreadable": r.RootUnreadable}
	if env.SetResult != nil {
		err = errors.Join(err, env.SetResult(result))
	}
	return result, err
}

// libraryScanNativeParams are books.library.scan's params: HEAD's without the
// resume offsets, which a checkpoint carries (rc.Restore), and without any mode.
type libraryScanNativeParams struct {
	FolderPath     *string `json:"folder_path,omitempty"`
	ForceUpdate    *bool   `json:"force_update,omitempty"`
	IncludeRootDir *bool   `json:"include_root_dir,omitempty"`
}

// libraryScanResources are what a scan writes: the library rows it creates and
// updates, the files its organize hook moves, its activity entries and the
// dedup candidates it files.
func libraryScanResources() []ops.Resource {
	return []ops.Resource{ops.ResBooks, ops.ResBookFiles, ops.ResAuthors, ops.ResSeries, ops.ResFiles, ops.ResActivity, ops.ResEmbeddings, ops.ResLibraryScan}
}

// fastScanSubjects is the dispatch claim of every scan kind: discovery holds the
// scan claim and publishes pending records, but does not write catalog tables.
func fastScanSubjects(json.RawMessage) ([]entity.Ref, error) {
	return t7Res(ops.ResLibraryScan, ops.ResScanPending), nil
}

// libraryScanYields: both scan kinds may be quiesced by a stand-down (core's
// Yields). A metadata, author or maintenance apply stands the scan down with
// rc.StandDown over the scan's key; without Yields core only keeps new scans
// queued and leaves a RUNNING scan writing beside the apply, where HEAD's
// AcquireScanStandDown parked it. With it, the running scan is stopped
// (interrupted_quiesced) and re-queued when the hold is released, and continues
// from its checkpoint (ResumeContinue, which Yields requires). An apply whose
// write set overlaps the scan's never ran beside it anyway (core's write-set
// gate serializes them); this closes the gap for the applies that do not
// overlap it (bulk-metadata-fetch writes only the cache and its ledger).
const libraryScanYields = true

// libraryScanRun is the native shells' shared Run: restore the scan's
// checkpoint into the params as HEAD's registry merged it, then run the shared
// core. A scan has no preview (HEAD's def has none and writes), so Preview is
// refused.
func (s *Server) libraryScanRun(rc *tasks.RC, kind tasks.Kind, deps t7Deps, p scanner.LibraryScanParams) (map[string]any, error) {
	if err := t7LiveOnly(rc, kind); err != nil {
		return nil, err
	}
	if err := t7NeedStore(kind, deps); err != nil {
		return nil, err
	}
	var ck scanner.LibraryScanCheckpoint
	if ok, rerr := rc.Restore(&ck); rerr != nil {
		return nil, fmt.Errorf("%s: restore checkpoint: %w", kind, rerr)
	} else if ok {
		p.ResumeFolderPath, p.ResumeItemOffset = ck.ResumeFolderPath, ck.ResumeItemOffset
	}
	w, err := t7NewWriter(kind, deps, rc)
	if err != nil {
		return nil, err
	}
	point := s.scanPoint(rc)
	out, err := libraryScanCore(rc.Context(), p, libraryScanEnv{t7Env: t7NativeEnv(rc), Writer: w})
	point.Record(out)
	// Discovery enqueues separate runs. The last deep batch releases the
	// point, unless there was no work to hand off.
	s.finishMap(rc, point, out, taskkit.Outcome{Written: count(out, "pending_folders"), Err: err, Continue: out["pending_folders"] != 0})
	return out, err
}

// libraryScanNative is the native books.library.scan kind. It continues from the
// scan's own checkpoint (one chunk of books or one folder), as HEAD's
// ResumeRestart does.
func (s *Server) libraryScanNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(libraryScanOpID)
	c := t7Common(s.libraryScanDef(), sched)
	c.Resume = t7Resume(opsregistry.ResumeRestart, true)
	c.Effects = t7Writes(ops.ResLibraryScan, ops.ResScanPending, ops.ResActivity)
	c.Subjects = fastScanSubjects
	c.Enqueues = []tasks.Kind{scanProcessKind}
	c.Yields = libraryScanYields
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, map[string]any]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (map[string]any, error) {
			np, err := t7DecodeNative[libraryScanNativeParams](kind, raw)
			if err != nil {
				return nil, err
			}
			return s.libraryScanRun(rc, kind, deps, scanner.LibraryScanParams{
				FolderPath:     np.FolderPath,
				ForceUpdate:    np.ForceUpdate,
				IncludeRootDir: np.IncludeRootDir,
			})
		},
	})
}

// libraryScanFullNative is books.library.scan-full: the full sweep, over the same
// shared core as books.library.scan with force_update and include_root_dir fixed
// true (the params HEAD's library_scan_full task enqueues). It shares scan's
// ConcurrencyKey and the scan stand-down key, so the two never run at once. It
// takes no params.
func (s *Server) libraryScanFullNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	c := t7Common(s.libraryScanDef(), nil)
	c.Title = "Full Library Scan"
	c.Help = "Discover every supported file under the library root and import paths for background processing."
	c.Resume = t7Resume(opsregistry.ResumeRestart, true)
	c.Effects = t7Writes(ops.ResLibraryScan, ops.ResScanPending, ops.ResActivity)
	c.Subjects = fastScanSubjects
	c.Enqueues = []tasks.Kind{scanProcessKind}
	c.Yields = libraryScanYields
	taskkit.SetSchedule(&c, libraryScanFullKind, sched)
	return tasks.Task(libraryScanFullKind, tasks.TaskSpec[json.RawMessage, map[string]any]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (map[string]any, error) {
			if _, err := t7DecodeNative[struct{}](libraryScanFullKind, raw); err != nil {
				return nil, err
			}
			force, root := true, true
			return s.libraryScanRun(rc, libraryScanFullKind, deps, scanner.LibraryScanParams{ForceUpdate: &force, IncludeRootDir: &root})
		},
	})
}

// libraryImportParams are the JSON parameters for the manual-import op.
type libraryImportParams struct {
	// Path is the folder OR single file to import. It MUST resolve under a
	// root books may read (validated via the roots service's AllowedPath, the
	// SEC-AUDIT path-injection guard).
	Path string `json:"path"`
	// Confirm bypasses the import circuit breaker (the > N-new-books hard stop).
	// Wired by the import-guard feature; accepted here so the param contract is
	// stable.
	Confirm bool `json:"confirm,omitempty"`
}

// RegisterLibraryImportOp registers the "library.import" v2 OperationDef — a
// manual, targeted import of one folder or file. Unlike library.scan it:
//   - never queues behind a full library scan (its ConcurrencyKey is
//     scan-process's, see below, not library.scan's);
//   - scans ONLY the given path (no full-library removal pass);
//   - validates the user-supplied path against configured import paths.
//
// It reuses the scanner's PerformScan (WalkDir handles both a directory and a
// single file), so a manual import goes through the exact same assembly + dedup +
// create pipeline as a scan — including (once wired) the import circuit breaker.
func (s *Server) RegisterLibraryImportOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.libraryImportDef())
}

// libraryImportDef is HEAD's definition of library.import. Its Run is the v2 shell.
func (s *Server) libraryImportDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              libraryImportOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Manual Import",
		Description:     "Import audiobooks from a specific folder or file (no full-library scan). The path must resolve under a configured import path.",
		DefaultPriority: opsregistry.PriorityHigh, // user-triggered, should not wait behind background scans
		NoWarmupWait:    true,                     // nor behind the post-restart warmup
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		// ResumeRequeue: PerformScan skips cached and known files and links instead of
		// duplicating, so a re-run after a restart is safe.
		ResumePolicy: opsregistry.ResumeRequeue,
		// The import shares books.library.scan-process's ConcurrencyKey: the
		// two are the same folder scanner, and with their books per item
		// (libraryImportEffects) nothing else in their write sets keeps them
		// apart. Run together over one folder, the import's workers would
		// wait out the batch's holds on the same books and record them as
		// busy file failures; queued, the import runs once the batch is done
		// (batches are small), as it did when it held books for its run. Two
		// imports still never run at once. scan-process is core-only, so in
		// HEAD this key serializes imports alone, as "library.import" did.
		ConcurrencyKey: "library.scan-process",
		Permissions:    []auth.Permission{auth.PermScanTrigger},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p libraryImportParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("parse import params: %w", err)
				}
			}
			h := headLibraryScan{s: s}
			return libraryImportCore(ctx, p, libraryImportEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Store:  headLibraryImport{s: s},
				Writer: h,
			})
		},
	}
}

// libraryImportStore is the reads of library.import: the configured import
// paths the user-supplied path is validated against.
type libraryImportStore interface {
	// ValidateImportPath canonicalizes path and refuses one outside the
	// configured import paths (the SEC-AUDIT path-injection guard).
	ValidateImportPath(path string) (string, error)
}

// libraryImportEnv is what the shared import core takes from its shell.
type libraryImportEnv struct {
	Outcome *taskkit.Outcome
	t7Env
	Store  libraryImportStore
	Writer libraryScanWriter
	// OnLeftAlone takes what the scan left alone on purpose; may be nil.
	OnLeftAlone func(scanner.LeftAlone)
}

// headLibraryImport is HEAD's import side: the path gate over books' roots
// (roots.Service.AllowedPath, the replacement for fileops.ValidateUserPath).
type headLibraryImport struct{ s *Server }

func (h headLibraryImport) ValidateImportPath(path string) (string, error) {
	return roots.Installed().AllowedPath(path)
}

// libraryImportCore is the body of library.import, shared by HEAD's shell and
// the native kind.
func libraryImportCore(ctx context.Context, p libraryImportParams, env libraryImportEnv) error {
	if p.Path == "" {
		return fmt.Errorf("path is required")
	}

	// Security: the path is user-supplied. Validate + canonicalize it
	// against the configured import paths before touching the filesystem.
	cleanPath, err := env.Store.ValidateImportPath(p.Path)
	if err != nil {
		return fmt.Errorf("import path rejected: %w", err)
	}

	op := &opContext{
		ID:     ulid.Make().String(),
		Type:   "library.import",
		Status: "pending",
	}
	ctx = logging.WithAttrs(ctx, slog.Any("", op))
	logger.InfoCtx(ctx, "manual import starting", "path", cleanPath)

	scanReq := &scanner.ScanRequest{FolderPath: &cleanPath, OnLeftAlone: env.OnLeftAlone}
	if env.Outcome != nil {
		scanReq.OnBookCounts = func(processed, saved, _ int) { env.Outcome.Attempted = processed; env.Outcome.Written = saved }
		scanReq.OnFileFailures = func(n int, _ []scanner.FileFailure) { env.Outcome.Failed = n }
	}
	log := operations.LoggerFromReporter(env.reporter())
	err = env.Writer.PerformScan(scanner.WithPersonalImport(ctx), scanReq, log)
	if err != nil {
		op.SetStatus("failed")
		logger.ErrorCtx(ctx, "manual import failed", "path", cleanPath, "err", err)
		return err
	}
	op.SetStatus("success")
	logger.InfoCtx(ctx, "manual import complete", "path", cleanPath)
	return nil
}

// reasonScannerImport: the run is a library scan of one folder
// (scanner.PerformScan). Its books are per item (scanBookRows); its files,
// authors and series are found and written as the walk goes, not known at
// enqueue, so they are held for the whole run.
const reasonScannerImport = "runs the folder scanner: its files, authors and series are found as the walk goes"

// libraryImportEffects is books.library.import's Effects: the rows written per
// book (scanBookRows) per item, the scan's other writes for the whole run. The
// scanner writes a book only while it holds it (a book it creates included,
// under the id it minted and holds first), the auto-organize hook organizes
// each book under its lock, and the closing auto-quarantine pass (PostScanFn)
// quarantines each book under its lock.
func libraryImportEffects() tasks.Effects {
	whole := slices.DeleteFunc(libraryScanResources(), func(r ops.Resource) bool { return slices.Contains(scanBookRows, r) })
	return t7Writes(append(whole, scanBookRows...)...).
		PerItem(t7Res(scanBookRows...)...).
		WholeKindOf(reasonScannerImport, t7Res(whole...)...)
}

// libraryImportNative is the native books.library.import kind. HEAD has no
// preview and the import writes, so a Preview run is refused.
func (s *Server) libraryImportNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(libraryImportOpID)
	c := t7Common(s.libraryImportDef(), sched)
	c.Effects = libraryImportEffects()
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, map[string]any]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (map[string]any, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return nil, err
			}
			p, err := t7DecodeNative[libraryImportParams](kind, raw)
			if err != nil {
				return nil, err
			}
			if err := t7NeedStore(kind, deps); err != nil {
				return nil, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return nil, err
			}
			point := s.scanPoint(rc)
			var outcome taskkit.Outcome
			out := map[string]any{}
			err = libraryImportCore(rc.Context(), p, libraryImportEnv{Outcome: &outcome, t7Env: t7NativeEnv(rc), Store: deps.Store, Writer: w,
				OnLeftAlone: func(t scanner.LeftAlone) { addLeftAlone(out, t) }})
			point.Record(out)
			outcome.Err = err
			s.finishMap(rc, point, out, outcome)
			return out, err
		},
	})
}

// RegisterLibraryOrganizeOp registers the "library.organize" v2 OperationDef.
func (s *Server) RegisterLibraryOrganizeOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.libraryOrganizeDef())
}

// libraryOrganizeDef is HEAD's definition of library.organize. Its Run is the v2 shell.
func (s *Server) libraryOrganizeDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              libraryOrganizeOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Organize Library",
		Description:     "Move audiobook files into the canonical directory structure based on current metadata.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		// ResumeRequeue: books already in place are filtered out, and a destination that
		// already exists is adopted rather than copied twice.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "library.organize",
		// library.organize moves and renames files library-wide, so it takes
		// library.organize on top of scan.trigger: the permission the other
		// file-moving routes (organize one book, relocate, restore, revert)
		// already require and library.transcode below declares. scan.trigger
		// alone was the whole requirement until 2026-12-03, which let a
		// scan-only role organize the library. scan.trigger stays declared
		// because the native kind's start requirement is derived from this
		// list (t7StartRequirement): dropping it would also drop the
		// books:scan floor every other scan-family kind keeps.
		//
		// Def permissions are enforced where a caller starts the op: the v1
		// trigger, retry and finish handlers, the v3 StartRun handler and the
		// native kind's start requirement. EnqueueOp does not check them, so
		// the library_organize schedule (EnqueueOp with no principal) still
		// runs. The post-scan auto-organize hook does not go through the op
		// at all: autoOrganizeScannedBooks calls PerformOrganize directly.
		Permissions:  []auth.Permission{auth.PermScanTrigger, auth.PermLibraryOrganize},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p libraryOrganizeParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("library.organize: decode params: %w", err)
				}
			}
			_, err := libraryOrganizeCore(ctx, p, libraryOrganizeEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Writer: headLibraryOrganize{s: s},
			})
			return err
		},
	}
}

// libraryOrganizeWriter is the writes of library.organize: it moves audiobook
// files into the canonical layout and updates the rows that point at them. It is
// the server's organize service.
type libraryOrganizeWriter interface {
	// PerformOrganize organizes req's books (or the library) and returns the
	// run's counts: what was organized, failed and held back. The Stats is nil
	// only when the run failed before organizing anything.
	PerformOrganize(ctx context.Context, req *OrganizeRequest, log logger.Logger) (*organizer.Stats, error)
}

// libraryOrganizeEnv is what the shared organize core takes from its shell.
type libraryOrganizeEnv struct {
	t7Env
	Writer libraryOrganizeWriter
}

// headLibraryOrganize is HEAD's organize side: the server's organize service.
type headLibraryOrganize struct{ s *Server }

func (h headLibraryOrganize) PerformOrganize(ctx context.Context, req *OrganizeRequest, log logger.Logger) (*organizer.Stats, error) {
	return h.s.organizeService.PerformOrganizeStats(ctx, req, log)
}

// organizeResult is library.organize's result document: the run's counts. The
// held books are in it by reason because they are the part a run does not
// otherwise show: they are not failures and not in "total" (the run never
// attempted them), so without this a nightly run that held every book looked
// like one that had nothing to do. "conflicts" are the destination outcomes
// (adopted, suffixed, ...) the post-scan hook reports as organize_outcomes.
func organizeResult(stats *organizer.Stats) map[string]any {
	out := map[string]any{
		"organized":       stats.Organized,
		"re_organized":    stats.ReOrganized,
		"already_correct": stats.AlreadyCorrect,
		"skipped":         stats.Skipped,
		"failed":          stats.Failed,
		"total":           stats.Total,
		"held_total":      0,
	}
	if len(stats.Held) > 0 {
		held := make(map[string]int, len(stats.Held))
		total := 0
		for reason, n := range stats.Held {
			held[reason] = n
			total += n
		}
		out["held"] = held
		out["held_total"] = total
	}
	conflicts := make(map[string]int)
	for outcome, n := range stats.Collisions {
		// Collisions[o] counts every book with outcome o, the filter's held books
		// (Held[o]) included; conflicts is what is left, the books that reached
		// the per-book step and ended in o (a folder-scope skip, a re-check hold).
		if rest := n - stats.Held[outcome]; rest > 0 {
			conflicts[outcome] = rest
		}
	}
	if len(conflicts) > 0 {
		out["conflicts"] = conflicts
	}
	if stats.Canceled {
		out["canceled"] = true
	}
	return out
}

// libraryOrganizeCore is the body of library.organize, shared by HEAD's shell
// and the native kind.
//
// It returns the run's result document (organizeResult), nil when the run failed
// before organizing anything, and hands it to env.SetResult where the shell has
// one, as the scan core does: the native shell has none and returns it instead.
func libraryOrganizeCore(ctx context.Context, p libraryOrganizeParams, env libraryOrganizeEnv) (map[string]any, error) {
	opID := ulid.Make().String()

	// Create operation context for structured logging
	op := &opContext{
		ID:     opID,
		Type:   "library.organize",
		Status: "pending",
	}
	ctx = logging.WithAttrs(ctx, slog.Any("", op))

	op.AddEntity("books", p.BookIDs...)
	folderPath := ""
	if p.FolderPath != nil {
		folderPath = *p.FolderPath
	}
	logger.InfoCtx(ctx, "library organize starting",
		"book_count", len(p.BookIDs),
		"folder_path", folderPath,
		"fetch_metadata_first", p.FetchMetadataFirst)

	organizeReq := &OrganizeRequest{
		FolderPath:         p.FolderPath,
		BookIDs:            p.BookIDs,
		FetchMetadataFirst: p.FetchMetadataFirst,
		OperationID:        opID,
		// Per-book lock (internal/booklock): a running scan never reads a
		// book while this organize moves it, and no per-item job writes it
		// meanwhile (organizer.organizeBooksHeld). The native kind declares
		// PerItem(books) on this.
		LockBooksAgainstScan: true,
		// Automatic and bulk runs honour the audio gate, a user's explicit
		// pick does not: organizeEnforcesAudioGate says which is which.
		RequireReadableAudio: organizeEnforcesAudioGate(p),
	}
	stats, err := env.Writer.PerformOrganize(ctx, organizeReq, operations.LoggerFromReporter(env.reporter()))
	// The counts are recorded whatever the outcome: a cancelled or failed run
	// still organized, held and failed some books, and they are the evidence.
	var result map[string]any
	if stats != nil {
		result = organizeResult(stats)
		if env.SetResult != nil {
			if serr := env.SetResult(maps.Clone(result)); serr != nil {
				env.Log(slog.LevelWarn, "library.organize: could not persist the organize counts",
					slog.String("error", serr.Error()))
			}
		}
	}
	// A cancelled run is not a failed one. PerformOrganize returns an
	// error for both now (it used to return nil unconditionally, so a
	// total failure was recorded as success), and marking a deliberate
	// cancel "failed" would just swap one misreport for another. The v2
	// registry worker already distinguishes these — it checks ctxCanceled
	// before runErr — so this only aligns the logged op status with it.
	if errors.Is(err, organizer.ErrOrganizeCanceled) {
		op.SetStatus("canceled")
		logger.InfoCtx(ctx, "library organize canceled", "err", err)
		return result, err
	}
	if err != nil {
		op.SetStatus("failed")
		logger.ErrorCtx(ctx, "library organize failed", "err", err)
		return result, err
	}
	op.SetStatus("success")
	logger.InfoCtx(ctx, "library organize complete", "book_count", len(p.BookIDs))
	return result, nil
}

// libraryOrganizeNative is the native books.library.organize kind. HEAD has no
// preview and the organize moves files, so a Preview run is refused.
func (s *Server) libraryOrganizeNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(libraryOrganizeOpID)
	c := t7Common(s.libraryOrganizeDef(), sched)
	// PerItem(books): with LockBooksAgainstScan the organizer writes each
	// book (its organize, its FetchMetadataFirst fetch, its already-correct
	// stamp) under that book's lock, with its library copy, and the book's
	// keyed rows with it: its cache rows (metadata_cache) and the ident: rows
	// its book and cache writes stage (indexes), per item like the book. The
	// FetchMetadataFirst fetch also fills the shared provider-answer rows
	// (provider_answers), which no book's lock covers.
	c.Effects = t7Writes(ops.ResBooks, ops.ResBookFiles, ops.ResAuthors, ops.ResSeries, ops.ResFiles, ops.ResMetadataCache, ops.ResIndexes, ops.ResProviderAnswers, ops.ResActivity).PerItem(t7Res(ops.ResBooks, ops.ResMetadataCache, ops.ResIndexes)...)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, map[string]any]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (map[string]any, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return nil, err
			}
			p, err := t7DecodeNative[libraryOrganizeParams](kind, raw)
			if err != nil {
				return nil, err
			}
			if err := t7NeedStore(kind, deps); err != nil {
				return nil, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return nil, err
			}
			var point taskkit.PointHandle
			if rc.Actor().UserID != "" {
				point = taskkit.RunPoint(rc, s.restorePoints, nil)
			}
			out, err := libraryOrganizeCore(t7NativeStateContext(rc), p, libraryOrganizeEnv{t7Env: t7NativeEnv(rc), Writer: w})
			if point.Name != "" && out == nil {
				out = map[string]any{}
			}
			point.Record(out)
			s.finishMap(rc, point, out, taskkit.Outcome{Attempted: count(out, "total"), Failed: count(out, "failed"), Written: count(out, "organized", "re_organized"), Err: err})
			return out, err
		},
	})
}

// RegisterLibraryTranscodeOp registers the "library.transcode" v2 OperationDef.
func (s *Server) RegisterLibraryTranscodeOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.libraryTranscodeDef())
}

// libraryTranscodeDef is HEAD's definition of library.transcode. Its Run is the v2 shell.
func (s *Server) libraryTranscodeDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              libraryTranscodeOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Transcode to M4B",
		Description:     "Transcode an audiobook file to M4B format and register it as a new version.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         6 * time.Hour,
		// ResumeRequeue: a re-run from zero first looks for the output an
		// interrupted run already recorded (finishInterruptedTranscode) and
		// finishes that run instead of transcoding again and creating a second
		// version row for the same file. A run killed inside ffmpeg transcodes
		// again (the temp file is overwritten, the rename is atomic).
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "", // transcodes can run in parallel
		Permissions:    []auth.Permission{auth.PermLibraryOrganize},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p libraryTranscodeParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("transcode: decode params: %w", err)
				}
			}
			h := headLibraryTranscode{s: s}
			return libraryTranscodeCore(ctx, p, libraryTranscodeEnv{
				t7Env:    t7HeadEnv(reporter, true),
				Store:    h,
				Writer:   h,
				LockBook: s.lockApplyBookWith,
			})
		},
	}
}

// libraryTranscodeStore is the reads of library.transcode.
type libraryTranscodeStore interface {
	GetBookByID(id string) (*database.Book, error)
}

// libraryTranscodeWriter is the writes of library.transcode: the ffmpeg run
// that writes the output file, and the rows that record it as a new version.
type libraryTranscodeWriter interface {
	// Transcode writes the M4B output and returns its path.
	Transcode(ctx context.Context, opts transcode.TranscodeOpts, progress operations.ProgressReporter) (string, error)
	// RecordVersion records the output as a new version of original, a book
	// with id newID, and decides the group's primary (recordTranscodedVersion).
	RecordVersion(ctx context.Context, original *database.Book, newID, outputPath string, bitrate int, rootDir string, logf func(level, msg string)) (newBook *database.Book, inPlace bool, err error)
	// FinishInterrupted finishes the run an interrupted earlier transcode of
	// original left after recording its output, and returns that output, or
	// nil when there is none (finishInterruptedTranscode).
	FinishInterrupted(ctx context.Context, original *database.Book, bitrate int, rootDir string, logf func(level, msg string)) (*database.Book, error)
}

// libraryTranscodeEnv is what the shared transcode core takes from its shell.
type libraryTranscodeEnv struct {
	t7Env
	Store  libraryTranscodeStore
	Writer libraryTranscodeWriter
	// LockBook locks the book, the version group its new version joins
	// (lockApplyBook) and also, the ids of books the run will create, for the
	// whole run. Nil locks the book and also alone.
	LockBook func(ctx context.Context, id string, also ...string) (*database.Book, func(), error)
}

// headLibraryTranscode is HEAD's side of both interfaces: the server's store
// (s.Ops()), called as HEAD's body called it.
type headLibraryTranscode struct{ s *Server }

func (h headLibraryTranscode) GetBookByID(id string) (*database.Book, error) {
	return h.s.Ops().GetBookByID(id)
}

func (h headLibraryTranscode) Transcode(ctx context.Context, opts transcode.TranscodeOpts, progress operations.ProgressReporter) (string, error) {
	return transcode.Transcode(ctx, opts, h.s.Ops(), progress)
}

func (h headLibraryTranscode) FinishInterrupted(ctx context.Context, original *database.Book, bitrate int, rootDir string, logf func(level, msg string)) (*database.Book, error) {
	return finishInterruptedTranscode(ctx, h.s.Ops(), original, bitrate, rootDir, logf)
}

func (h headLibraryTranscode) RecordVersion(ctx context.Context, original *database.Book, newID, outputPath string, bitrate int, rootDir string, logf func(level, msg string)) (*database.Book, bool, error) {
	return recordTranscodedVersion(ctx, h.s.Ops(), original, newID, outputPath, bitrate, rootDir, logf)
}

// libraryTranscodeCore is the body of library.transcode, shared by HEAD's shell
// and the native kind.
func libraryTranscodeCore(ctx context.Context, p libraryTranscodeParams, env libraryTranscodeEnv) error {
	if p.BookID == "" {
		return fmt.Errorf("transcode: book_id is required")
	}

	// Create operation context for structured logging
	op := &opContext{
		ID:     ulid.Make().String(),
		Type:   "library.transcode",
		Status: "pending",
	}
	op.AddEntity("books", p.BookID)
	ctx = logging.WithAttrs(ctx, slog.Any("", op))
	logger.InfoCtx(ctx, "transcode starting",
		"book_id", p.BookID,
		"output_format", p.OutputFormat,
		"bitrate", p.Bitrate,
		"keep_original", p.KeepOriginal)

	progress := env.reporter()

	opts := transcode.TranscodeOpts{
		BookID:       p.BookID,
		OutputFormat: p.OutputFormat,
		Bitrate:      p.Bitrate,
		KeepOriginal: p.KeepOriginal,
	}
	bitrateVal := opts.Bitrate
	if bitrateVal <= 0 {
		bitrateVal = 128
	}
	logf := func(level, msg string) { progress.Log(level, msg, nil) }
	rootDir := libroot.Dir()

	// The book's lock (internal/booklock) for the whole run, taken before
	// anything of it is read: the book, whose files the transcode reads and
	// (in place) replaces, its version group, whose primary RecordVersion
	// decides, and the book RecordVersion creates for the output. That id is
	// minted here so it is held from before the book exists: its CreateBook
	// stages the new book's ident: rows and the group hand-off may rewrite
	// it, and a book that appeared unheld mid-run could be listed and locked
	// by another run (a scan batch) between the two. The native kind declares
	// its books, metadata_cache and indexes per item on this hold. It is held
	// through the transcode itself, so an organize or apply of this book
	// waits for it rather than moving the files it is reading.
	newID := ulid.Make().String()
	lockBook := env.LockBook
	if lockBook == nil {
		lockBook = func(ctx context.Context, id string, also ...string) (*database.Book, func(), error) {
			return holdBookSet(ctx, env.Store.GetBookByID, func(string) []string { return also })(id)
		}
	}
	before, unlock, lerr := lockBook(ctx, p.BookID, newID)
	if lerr != nil {
		op.SetStatus("failed")
		logger.ErrorCtx(ctx, "transcode: could not lock the book", "book_id", p.BookID, "err", lerr)
		return fmt.Errorf("transcode: lock book %s: %w", p.BookID, lerr)
	}
	if before == nil {
		// Gone before the run reached it (merged or deleted): a skip.
		op.SetStatus("skipped")
		progress.Log("warn", fmt.Sprintf("Book %s no longer exists; nothing transcoded", p.BookID), nil)
		env.summary("book no longer exists, nothing transcoded")
		return nil
	}
	defer unlock()

	// A re-run of a transcode an interrupt cut short after it recorded the
	// output finishes that run instead of transcoding again (hours) and
	// recording a second version row for the same file.
	{
		done, ferr := env.Writer.FinishInterrupted(ctx, before, bitrateVal, rootDir, logf)
		if ferr != nil {
			op.SetStatus("failed")
			logger.ErrorCtx(ctx, "transcode: could not check for an earlier run's output", "book_id", p.BookID, "err", ferr)
			return ferr
		}
		if done != nil {
			op.AddEntity("books", done.ID)
			op.SetStatus("success")
			logger.InfoCtx(ctx, "transcode finished from an earlier run's output", "book_id", p.BookID, "new_book_id", done.ID, "output_path", done.FilePath)
			env.summary("recovered the M4B file from an earlier run")
			return nil
		}
	}

	outputPath, err := env.Writer.Transcode(ctx, opts, progress)
	if err != nil {
		op.SetStatus("failed")
		logger.ErrorCtx(ctx, "transcode failed", "book_id", p.BookID, "err", err)
		return err
	}

	originalBook, err := env.Store.GetBookByID(p.BookID)
	if err != nil {
		op.SetStatus("failed")
		logger.ErrorCtx(ctx, "transcode: failed to get original book", "book_id", p.BookID, "err", err)
		return fmt.Errorf("failed to get original book: %w", err)
	}
	if originalBook == nil {
		op.SetStatus("failed")
		logger.ErrorCtx(ctx, "transcode: original book no longer exists", "book_id", p.BookID, "output", outputPath)
		return fmt.Errorf("failed to get original book: %s not found", p.BookID)
	}

	// Records the output as a new version and decides the group's
	// primary with versionprimary; see recordTranscodedVersion.
	newBook, inPlace, err := env.Writer.RecordVersion(ctx, originalBook, newID, outputPath, bitrateVal, rootDir, logf)
	if err != nil {
		return err
	}
	if inPlace {
		env.summary("book transcoded in place")
		return nil
	}

	op.AddEntity("books", newBook.ID)
	progress.Log("info", fmt.Sprintf("Created M4B version %s (group %s) of %s", newBook.ID, *newBook.VersionGroupID, p.BookID), nil)

	op.SetStatus("success")
	logger.InfoCtx(ctx, "transcode complete", "book_id", p.BookID, "new_book_id", newBook.ID, "output_path", outputPath)
	env.summary("new M4B version created")
	return nil
}

// libraryTranscodeNative is the native books.library.transcode kind. HEAD has no
// preview and the transcode writes a file and rows, so a Preview run is refused.
func (s *Server) libraryTranscodeNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(libraryTranscodeOpID)
	c := t7Common(s.libraryTranscodeDef(), sched)
	// Per item: the run writes its book, its version group and the book it
	// creates for the output under their lock (libraryTranscodeCore,
	// lockApplyBookWith), and their keyed rows with them (t7HeldBookWrites).
	c.Effects = t7HeldBookWrites(ops.ResBookFiles, ops.ResFiles)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return struct{}{}, err
			}
			p, err := t7DecodeNative[libraryTranscodeParams](kind, raw)
			if err != nil {
				return struct{}{}, err
			}
			if err := t7NeedStore(kind, deps); err != nil {
				return struct{}{}, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, libraryTranscodeCore(rc.Context(), p, libraryTranscodeEnv{t7Env: t7NativeEnv(rc), Store: deps.Store, Writer: w, LockBook: s.lockApplyBookWith})
		},
	})
}

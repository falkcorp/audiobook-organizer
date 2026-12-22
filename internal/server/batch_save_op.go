// file: internal/server/batch_save_op.go
// guid: 3f2a1b4c-5d6e-7f8a-9b0c-1d2e3f4a5b6c
//
// batch_save_op registers the "metadata.batch-save" v2 OperationDef.
// The HTTP handler batchWriteBackAudiobooks creates a v1 op record for
// backward-compatible polling, then enqueues the run here.

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// batchSaveOpParams is the JSON params for the metadata.batch-save op.
// LegacyOpID is gone as of 2026-08-22.
type batchSaveOpParams struct {
	BookIDs  []string `json:"book_ids"`
	Organize bool     `json:"organize"`
	Force    bool     `json:"force"`
}

// organizeAfterWriteBack organizes one book and COMMITS the landing to the
// database, reporting whether the book actually moved. It is the whole
// organize half of metadata.batch-save, in one named method rather than
// inline, so a test can drive it against a real store.
//
// The book is re-loaded BY ID rather than reusing the caller's struct: the
// write-back that just ran may have renamed the file, and a FilePath is not
// durable across that boundary (see LOCKING below).
//
// The two halves are both required. OrganizeOneBook owns the in-place /
// directory / single-file decision and does the file operation; CommitLanding
// writes the rows -- the version row and its book_file rows at the landed
// paths for an out-of-root book, the stamp for an in-place one. Until
// 2026-09-02 this op stopped at OrganizeOneBook, so every book it organized
// was copied into the library with NOTHING written to the database: audio
// with no row, the original still pointing at the source, and the next
// organize colliding with the orphan as _copy1. It counted them as organized
// anyway. A CommitLanding failure has already rolled the copies back, which
// the returned error says so the operator is not left hunting for them.
//
// LOCKING. It runs under metafetch's WithBookFilesLocked: the book's file-work
// lock, the book re-read under it, then the path lock on THAT FilePath -- the
// order every apply takes. The book is re-read there rather than here for the
// same reason as above, and because only a read under the book lock is
// current: until 2026-09-12 batch save took only a path lock, keyed on the
// FilePath its worker read before the write-back. An apply that renamed the
// book P -> Q meanwhile released P; the organize took P, re-read the book,
// found Q and moved the files the apply was still tagging at Q. For a
// protected book that key was the iTunes path, which guards nothing this
// organize writes. CreateOrganizedVersion takes the version-group key under
// these locks; it is a leaf (see metafetch's lockBook), so that closes no
// cycle.
func (s *Server) organizeAfterWriteBack(bookID, operationID string, log logger.Logger) (bool, error) {
	if s.metadataFetchService == nil {
		return false, fmt.Errorf("organize book %s: the metadata service is not wired, so its files cannot be locked", bookID)
	}
	moved := false
	err := s.metadataFetchService.WithBookFilesLocked(bookID, func(book *database.Book) error {
		org := organizer.NewOrganizer(&config.AppConfig)
		landing, err := s.organizeService.OrganizeOneBook(org, book, log)
		if err != nil {
			return err
		}
		outcome, _, err := s.organizeService.CommitLanding(book, landing, operationID, log)
		if err != nil {
			return fmt.Errorf("%w (the organized copies were rolled back; the book is unchanged)", err)
		}
		moved = outcome != organizer.LandingUnchanged
		return nil
	})
	return moved, err
}

func mergeBatchSaveQueuedParams(existing, incoming json.RawMessage) (json.RawMessage, bool, error) {
	var current, next batchSaveOpParams
	if err := json.Unmarshal(existing, &current); err != nil {
		return nil, false, err
	}
	if err := json.Unmarshal(incoming, &next); err != nil {
		return nil, false, err
	}
	if current.Organize != next.Organize || current.Force != next.Force {
		return nil, false, nil
	}
	merged, err := json.Marshal(batchSaveOpParams{
		BookIDs:  mergeUniqueBookIDs(current.BookIDs, next.BookIDs),
		Organize: current.Organize,
		Force:    current.Force,
	})
	return merged, err == nil, err
}

// summarizeBatchSaveQueued reports the size of a queued batch save. Like
// bulk-write-back and unlike batch-apply-cached these params carry no
// OriginalTotal, so there is no prior-attempt half to report.
func summarizeBatchSaveQueued(params json.RawMessage) (int, int, string) {
	p, ok := decodeQueuedParams[batchSaveOpParams](params)
	if !ok {
		return 0, 0, ""
	}
	return formatQueuedBookSummary(0, len(p.BookIDs), "save")
}

// batchSaveOpID is HEAD's def ID for the batch tag save.
const batchSaveOpID = "metadata.batch-save"

// batchSaveWriter is the writes of the save: the tag rewrite (the files and the
// book rows it stamps), the last-written stamp and the optional organize.
type batchSaveWriter interface {
	// WriteBackBook rewrites bookID's audio tags from its row and returns how
	// many files it wrote (writeBackBookFiles).
	WriteBackBook(ctx context.Context, bookID string) (int, error)
	// OrganizeAfterWriteBack organizes one book and commits the landing,
	// reporting whether it moved (organizeAfterWriteBack).
	OrganizeAfterWriteBack(bookID, operationID string) (bool, error)
}

// batchSaveEnv is what the shared core takes from its shell (rules R2, R10).
type batchSaveEnv struct {
	t7Env
	Writer    batchSaveWriter
	StandDown t7StandDown
	// LockBook locks each book, with the version copy its write-back and
	// organize may write (lockApplyBook), on the item's ctx before anything of
	// it is read, and holds it to the book's last write. The book row the
	// save reads is the one it re-reads under that lock.
	LockBook itemBookLocker
}

// batchSaveCore is the body of metadata.batch-save, shared by HEAD's shell and the
// native kind.
func batchSaveCore(ctx context.Context, p batchSaveOpParams, env batchSaveEnv) (retErr error) {
	// Metadata is never applied during a library scan: hold the scan stand-down
	// before the first write (fails the op if the scan does not park).
	hold, sdErr := env.StandDown(ctx, "metadata.batch-save apply")
	if sdErr != nil {
		return sdErr
	}
	defer func() { retErr = hold.Finish(retErr) }()
	ctx, env.t7Env = t7Rebind(ctx, env.t7Env, hold)
	// Batch save is a bulk write-back: no .bak-* sibling per file
	// (owner decision D69), whatever create_backups says.
	ctx = tagger.WithoutBackup(ctx)

	progress := env.reporter()
	bookIDs := p.BookIDs
	totalBooks := len(bookIDs)

	_ = progress.UpdateProgress(0, totalBooks, "starting save to files")

	var written, organized, failed, skipped atomic.Int64

	// Per-item work. Everything mutated here is either an atomic counter or
	// store-local, so N of these can run at once.
	runOne := func(ctx context.Context, id string) error {
		// The book's lock first (internal/booklock): the skip check below
		// reads the row as the write-back and organize then find it, and the
		// native kind declares PerItem(books) on it. Then the file-I/O gate.
		book, unlock, err := env.LockBook(ctx, id)
		if err != nil || book == nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			failed.Add(1)
			if err != nil {
				_ = progress.Log("warn", fmt.Sprintf("book %s not locked: %v", id, err), nil)
			} else {
				_ = progress.Log("warn", fmt.Sprintf("book %s not found", id), nil)
			}
			return nil
		}
		defer unlock()

		// Skip if already written and metadata hasn't changed since last write
		edit := book.MetadataUpdatedAt
		if edit == nil {
			edit = book.UpdatedAt
		} // Older rows predate metadata markers.
		if !p.Force && book.LastWrittenAt != nil && edit != nil && !edit.After(*book.LastWrittenAt) {
			skipped.Add(1)
			return nil
		}

		releaseFileWrite, gateErr := writeBackFileGate.acquire(ctx)
		if gateErr != nil {
			return gateErr
		}
		defer releaseFileWrite()

		// Serialize on the destination path so two workers can never write
		// or move the same file at once — see internal/server/path_locks.go
		// for the three ways two book IDs collapse onto one path.
		//
		// WriteBackMetadataForBook takes that lock itself: the book's lock,
		// its library copy's, then the path lock on the files it writes --
		// the library copy's, for a protected book -- from
		// writeBackPathLocks, which metafetch shares through SetPathLocker.
		// Until 2026-09-12 it was called under a path lock taken here on
		// the ORIGINAL's path. That left two protected books sharing one
		// library copy unserialized (this op has no protected-path skip),
		// and with the book lock now inside the call it would be
		// path-then-book, the reverse of every apply's order: a deadlock
		// against an apply of the same book.
		_, wbErr := env.Writer.WriteBackBook(ctx, id)
		if wbErr != nil {
			failed.Add(1)
			detail := wbErr.Error()
			_ = progress.Log("warn", fmt.Sprintf("write-back failed for %s", book.Title), &detail)
			return nil
		}
		written.Add(1)
		// The write service acknowledges the snapshot and its library copy
		// together. A second timestamp here could mask a concurrent edit.

		// Organize in the file work's lock order: organizeAfterWriteBack
		// takes the book's lock, then the lock on the path it re-reads
		// under it (metafetch's WithBookFilesLocked). Organizing MOVES the
		// files, so it must not run while an apply of the same book is
		// renaming or tagging them. Nothing from the lock table is held
		// here: the write-back above released its own locks, and the
		// table is not reentrant. The book's booklock is still held: it is
		// a different table (internal/booklock), outside these.
		if p.Organize {
			if organizedOne, orgErr := env.Writer.OrganizeAfterWriteBack(id, env.OpID); orgErr != nil {
				detail := orgErr.Error()
				_ = progress.Log("warn", fmt.Sprintf("organize failed for %s", book.Title), &detail)
			} else if organizedOne {
				organized.Add(1)
			}
		}

		return nil
	}

	// The pool reports progress after EVERY item, which is what resets the
	// registry stuck-op watchdog. This def sets Timeout: 4h but no explicit
	// ProgressTimeout, so it inherits the 5-minute default; the per-item
	// timeout is 3 minutes, comfortably below it, so a single wedged book
	// fails its own item instead of killing the whole op.
	//
	// Errors are COLLECTED, NOT the default fail-fast: the loop this replaces
	// `continue`d past every per-book failure, and fail-fast would cancel the
	// entire batch on the first bad book. (runOne returns nil on per-book
	// failure anyway and records it in the counters, so this is belt-and-braces.)
	//
	// The label is deliberately COARSE and constant. reporter_db.go writes one
	// op_logs_v2 row per DISTINCT progress message, so a label carrying the book
	// id or the running tallies would write one DB row per book.
	runErr := t7ForEach(ctx, env.t7Env, bookIDs, t7ItemsOptions{
		Concurrency:   writeBackWorkers(),
		ItemTimeout:   3 * time.Minute,
		CollectErrors: true,
		PureLabel:     func(int, int) string { return "saving metadata to files" },
	}, runOne)
	// Return BEFORE the "complete" progress row. runOne never returns a
	// non-nil error today (per-book failures are recorded in the counters
	// and swallowed), so runErr is exactly ctx.Err() on cancellation and nil
	// otherwise.
	//
	// Checking it here rather than after preserves the behaviour of the loop
	// this replaces, which returned ctx.Err() from the top of every
	// iteration: a canceled batch-save must NOT write a "complete: ..."
	// progress row on its way out. It also means a future edit that makes
	// runOne return a real error surfaces it instead of reporting success.
	if runErr != nil {
		return runErr
	}

	_ = progress.UpdateProgress(totalBooks, totalBooks,
		fmt.Sprintf("complete: written %d, organized %d, skipped %d, failed %d",
			written.Load(), organized.Load(), skipped.Load(), failed.Load()))
	env.summary(batchSaveOpRunSummary(int(written.Load()), int(organized.Load()), int(skipped.Load()), int(failed.Load())))
	return nil
}

// headBatchSave is HEAD's write side: the write-back and organize calls the
// body made.
type headBatchSave struct{ s *Server }

func (h headBatchSave) WriteBackBook(ctx context.Context, bookID string) (int, error) {
	return writeBackBookFiles(h.s.metadataFetchService, ctx, bookID, metafetch.Unattended)
}

// OrganizeAfterWriteBack builds the per-item activity logger and organizes. The
// organizer and the activity logger are constructed PER ITEM rather than shared
// across the pool: neither documents itself as goroutine-safe.
func (h headBatchSave) OrganizeAfterWriteBack(bookID, operationID string) (bool, error) {
	log2 := logger.NewWithActivityLog("batch-write-back", h.s.storeForWiring())
	return h.s.organizeAfterWriteBack(bookID, operationID, log2)
}

// batchSaveDef is the "metadata.batch-save" v2 OperationDef.
// BatchWriteBackAudiobooks enqueues here and returns this run's v2 id; it no
// longer pre-creates a v1 op record.
//
// Per-book failures are reported with progress.Log, NOT store.AddOperationLog.
// The two are different keyspaces: AddOperationLog writes "operationlog:<id>:",
// which only sysinfo.CollectSystemLogs reads, and only for ids it finds via
// GetRecentOperations — a v1-row scan. With no v1 row minted, logs written
// there are unreachable by every API, while the v2 readers (GetOperationV2,
// GetOperationLogs, /system/logs) all read "opv2:log:<id>:" via GetOpLogsV2.
// dbReporter.Log holds logMu, so this is safe from the worker pool.
func (s *Server) batchSaveDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              batchSaveOpID,
		Liveness:        opsregistry.LivenessRunItems,
		Plugin:          "metadata",
		DisplayName:     "Batch Save to Files",
		Description:     "Write metadata from database back to audio file tags for a set of books, with optional re-organize.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         4 * time.Hour,
		// ResumeRequeue: books already written are skipped unless force is set, tag writes
		// are set-values, and organize adopts a book that already landed, so a re-run is safe.
		ResumePolicy:      opsregistry.ResumeRequeue,
		ConcurrencyKey:    batchSaveOpID,
		MergeQueuedParams: mergeBatchSaveQueuedParams,
		SummarizeQueued:   summarizeBatchSaveQueued,
		Permissions:       []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:      []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p batchSaveOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("batch-save: decode params: %w", err)
				}
			}
			return batchSaveCore(ctx, p, batchSaveEnv{
				t7Env:     t7HeadEnv(reporter, true),
				Writer:    headBatchSave{s: s},
				StandDown: s.t7HeadMetadataStandDown(reporter),
				LockBook:  s.lockApplyBook,
			})
		},
	}
}

// RegisterBatchSaveToFilesOp registers the "metadata.batch-save" v2 OperationDef.
func (s *Server) RegisterBatchSaveToFilesOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.batchSaveDef())
}

// batchSaveNative is the native books.metadata.batch-save kind. HEAD runs it only
// live (no preview), so a Preview run is refused. Its pool is HEAD's file-write
// worker count (writeBackWorkers); it keeps no checkpoint, so after a restart it
// re-runs from the start, which skips books already written (UpdatedAt <=
// LastWrittenAt) unless force is set, and rewrites identical tags if it is.
func (s *Server) batchSaveNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(batchSaveOpID)
	c := t7Common(s.batchSaveDef(), sched)
	t7GuardFileMoves(&c.Perms, kind)
	c.Effects = t7Writes(ops.ResBooks, ops.ResBookFiles, ops.ResFiles, ops.ResActivity).PerItem(t7Res(ops.ResBooks)...)
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return struct{}{}, err
			}
			p, err := t7DecodeNative[batchSaveOpParams](kind, raw)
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
			env := t7NativeEnv(rc)
			env.Items = t7NativeItems(rc, tasks.Fixed(writeBackWorkers(), "HEAD's file-write worker count (metadata_scoring.write_back_workers, capped): disk-bound tag writes"))
			return struct{}{}, batchSaveCore(rc.Context(), p, batchSaveEnv{
				t7Env:     env,
				Writer:    w,
				StandDown: t7NativeStandDown(rc, deps.StandDownKey),
				LockBook:  s.lockApplyBook,
			})
		},
	})
}

func batchSaveOpRunSummary(saved, organized, skipped, failed int) string {
	return fmt.Sprintf("%d books written, %d organized, %d skipped, %d failed", saved, organized, skipped, failed)
}

// file: internal/server/file_io_pool.go
// guid: c4d5e6f7-a8b9-0c1d-2e3f-4a5b6c7d8e9f
//
// Bounded worker pool for file I/O operations (cover embed, tag write,
// rename). Tracks pending jobs in PebbleDB so they survive restarts.
//
// Tracking key schema: pending_file_op:{bookID}:{opType}. Multiple op
// types for the same book coexist without clobbering. Recovery looks
// each opType up in recoveryDispatch.

package server

import (
	"context"
	"encoding/json"
	"log/slog"

	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

const pendingFileOpPrefix = "pending_file_op:"

// FileIOJob tracks a pending file I/O operation persistently.
type FileIOJob struct {
	BookID    string    `json:"book_id"`
	OpType    string    `json:"op_type"`
	CreatedAt time.Time `json:"created_at"`
	// Intent is whether a person asked for this job's file work on this one
	// book (metafetch.Interactive) or a batch, an op or a replay did
	// (metafetch.Unattended). It is persisted with the record because the
	// restart replay re-runs the job from this record alone, and an unattended
	// job refuses a retired book's files while an attended one writes them: a
	// replay that forgot the intent would pick one of the two for every book.
	// A record written before the field existed has none, and replays as
	// Unattended, the refusing side.
	//
	// One record exists per "{bookID}:{opType}" (pendingKey), so when an
	// attended and an unattended job for the same book and op type are queued
	// together the last submit's intent is the one a restart replays. The two
	// jobs would write the same files either way.
	Intent metafetch.FetchIntent `json:"intent,omitempty"`
	// Rename is the entry's decision on whether this job's apply MAY rename
	// files (metafetch.WithRename: the caller held library.organize), persisted
	// because the replay re-runs the job from this record alone and has no
	// caller to ask. nil is a system job (a record written before the field
	// existed, or a submit that made no decision) and renames as
	// auto_rename_on_apply says. As with Intent, the last
	// submit for a "{bookID}:{opType}" is the one a restart replays.
	Rename *bool `json:"rename,omitempty"`
}

// fileIOJobOption adjusts the record a submit persists.
type fileIOJobOption func(*FileIOJob)

// withRenameDecision records the entry's rename decision on the job, for the
// restart replay (FileIOJob.Rename). A submit that does not pass it is a system
// job.
func withRenameDecision(rename bool) fileIOJobOption {
	return func(j *FileIOJob) { j.Rename = &rename }
}

// FileIOPool manages a bounded pool of workers for slow file operations.
// Jobs are tracked in PebbleDB so interrupted ones can be recovered on restart.
type FileIOPool struct {
	ch chan fileIOJobEntry
	wg sync.WaitGroup
	// workers is the worker count; startWorkers starts them once, on the first
	// queued job, so building the pool (NewServer) starts no goroutine (06
	// §6.4.1).
	workers      int
	startWorkers sync.Once

	// submitMu serialises submitters against Stop. Submitters hold it for
	// reading across their whole check-and-act; Stop takes it for writing to
	// set stopped, so once Stop releases it no submitter can still be sitting
	// between "read stopped as false" and its send on p.ch.
	//
	// An atomic flag was not enough, and this is not a theoretical race. A
	// submitter that passed the check microseconds before Stop ran would send
	// on a channel Stop has since closed. That panic is unrecovered: the
	// recover() lives in the worker body (see worker), not in SubmitTyped, so
	// it takes the process down. The same window would let the overflow
	// goroutine's wg.Go run as a WaitGroup Add concurrent with Stop's Wait,
	// which panics on its own once the worker count has reached zero.
	submitMu sync.RWMutex
	stopped  bool

	pending  sync.Map      // "{bookID}:{opType}" -> FileIOJob, for in-memory tracking
	overflow chan struct{} // semaphore to limit overflow goroutines
	// store is the database backing the pending-op persistence layer.
	// Set via SetStore after construction (SERVER-GLOBAL-STORE-AUDIT
	// phase 3a). Nil-safe — the three persistence helpers all no-op
	// when nil, matching the prior GetGlobalStore == nil branch.
	store rawKVWriter
}

// SetStore sets the store the pool uses to persist pending file ops.
// Idempotent. Pass nil to disable persistence (no recovery on restart).
func (p *FileIOPool) SetStore(s rawKVWriter) { p.store = s }

type fileIOJobEntry struct {
	bookID string
	opType string
	fn     func()
}

var (
	recoveryDispatch   = map[string]FileOpRecoveryFunc{}
	recoveryDispatchMu sync.RWMutex
)

// FileOpRecoveryFunc re-runs a specific file-op type for one book.
// intent is the persisted FileIOJob.Intent, normalised by the replay to
// Interactive or Unattended.
type FileOpRecoveryFunc func(bookID string, intent metafetch.FetchIntent, rename *bool)

// RegisterFileOpRecovery registers a recovery handler for a given op type.
// Overwrites any previous registration for the same type.
func RegisterFileOpRecovery(opType string, fn FileOpRecoveryFunc) {
	recoveryDispatchMu.Lock()
	recoveryDispatch[opType] = fn
	recoveryDispatchMu.Unlock()
}

func lookupFileOpRecovery(opType string) (FileOpRecoveryFunc, bool) {
	recoveryDispatchMu.RLock()
	fn, ok := recoveryDispatch[opType]
	recoveryDispatchMu.RUnlock()
	return fn, ok
}

// NewFileIOPool creates a pool with the given number of workers, which start
// on the first queued job (start).
func NewFileIOPool(workers int) *FileIOPool {
	return &FileIOPool{
		ch:       make(chan fileIOJobEntry, 500),
		overflow: make(chan struct{}, workers),
		workers:  workers,
	}
}

// start starts the workers, once. Callers hold submitMu for reading and have
// read stopped as false, so Stop cannot have reached wg.Wait (the same
// argument as the overflow path's wg.Go).
func (p *FileIOPool) start() {
	p.startWorkers.Do(func() {
		for i := range p.workers {
			p.wg.Go(func() { p.worker(i) })
		}
		slog.Info("file I/O pool started with workers, buffer 500", "workers", p.workers)
	})
}

// worker drains p.ch until it is closed. It does NOT touch p.wg: the pool's
// only caller starts it via p.wg.Go, which owns the counter and decrements it
// when worker returns. Any new caller must do the same — and until 2026-09-07
// SubmitTyped's overflow path did not, starting a bare `go func()` that Stop's
// wg.Wait could not see. That goroutine calls fn() and then writes to the
// store, so a shutdown could return with it still running against a closing
// database.
func (p *FileIOPool) worker(id int) {
	for job := range p.ch {
		func() {
			defer func() {
				if r := recover(); r != nil {
					slog.Error("file I/O worker panicked on book (op)", "workerID", id, "bookID", job.bookID, "opType", job.opType, "r", r)
				}
			}()
			job.fn()
			p.pending.Delete(pendingKey(job.bookID, job.opType))
			p.removePendingFileOp(job.bookID, job.opType)
		}()
	}
}

// Submit queues a file I/O job with the default "apply_metadata" op type. It
// reports whether fn will run; false means the pool is stopped and the job was
// dropped, so a caller holding a resource for fn (the scan stand-down) must
// release it itself.
func (p *FileIOPool) Submit(bookID string, intent metafetch.FetchIntent, fn func()) bool {
	return p.SubmitTyped(bookID, "apply_metadata", intent, fn)
}

// SubmitWithRename is Submit for an apply whose entry decided whether its file
// work may rename the files (metafetch.WithRename): allowRename is persisted
// with the recovery record, so a restart replays the job with the same decision
// rather than assuming one for a caller who is long gone.
func (p *FileIOPool) SubmitWithRename(bookID string, intent metafetch.FetchIntent, allowRename bool, fn func()) bool {
	return p.submitTyped(nil, bookID, "apply_metadata", intent, fn, withRenameDecision(allowRename))
}

// SubmitTyped queues a file I/O job with a specific operation type. Its result
// is Submit's: false when the job was dropped without running.
func (p *FileIOPool) SubmitTyped(bookID, opType string, intent metafetch.FetchIntent, fn func()) bool {
	return p.submitTyped(nil, bookID, opType, intent, fn)
}

// submitTyped is SubmitTyped with a way out of the backpressure wait: when
// stop (nil never fires) closes while the job waits for an overflow slot, the
// job is dropped and false returned. The pending_file_op row tryQueue
// persisted stays, so the next start replays it, as for a job dropped by a
// stopped pool.
func (p *FileIOPool) submitTyped(stop <-chan struct{}, bookID, opType string, intent metafetch.FetchIntent, fn func(), opts ...fileIOJobOption) bool {
	// The book has file work queued: a library scan treats it as busy until
	// the job has run (scanlock.MarkPending), so it cannot read the book's old
	// tags between the caller's database write and this job's tag write. The
	// caller submits while it still holds the book's scan lock, so the scan
	// cannot slip in before the mark. Cleared when fn returns (or panics), or
	// here when the job is dropped.
	clearPending := scanlock.Books.MarkPending(bookID)
	inner := fn
	fn = func() {
		defer clearPending()
		inner()
	}
	if done, accepted := p.tryQueue(bookID, opType, intent, fn, opts); done {
		if !accepted {
			clearPending()
		}
		return accepted
	}

	// The worker buffer is full. Take an overflow slot BEFORE re-entering the
	// lock. This send is the pool's backpressure: it blocks until one of the
	// `workers` overflow goroutines finishes an arbitrarily slow fn(). Waiting
	// for that while holding submitMu would make Stop's write-lock acquisition
	// wait for it too, and Stop's 30-second budget only wraps wg.Wait() — it
	// would be blown before the timer ever started.
	select {
	case p.overflow <- struct{}{}:
	case <-stop:
		p.dropPending(bookID, opType)
		clearPending()
		lifecycleLog.Warn("file I/O submit abandoned at stop, the pending row stays for the next start: book %s (op %s)", logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(opType))
		return false
	}

	p.submitMu.RLock()
	defer p.submitMu.RUnlock()
	if p.stopped {
		// Stop ran while we were queued behind the semaphore. Drop the job but
		// leave the pending_file_op row that tryQueue persisted: that row is
		// the recovery mechanism, so the work is picked up on next start
		// rather than silently lost.
		<-p.overflow
		p.dropPending(bookID, opType)
		clearPending()
		slog.Warn("file I/O pool stopped, dropping job for book (op)", "bookID", logger.SanitizeLogValue(bookID), "opType", opType)
		return false
	}
	slog.Warn("file I/O pool buffer full, running overflow for book (op)", "bookID", logger.SanitizeLogValue(bookID), "opType", opType)
	// wg.Go under the read lock. Stop cannot have reached wg.Wait(), because it
	// sets stopped under the write lock and we have just read it as false.
	p.wg.Go(func() {
		defer func() { <-p.overflow }()
		fn()
		p.pending.Delete(pendingKey(bookID, opType))
		p.removePendingFileOp(bookID, opType)
	})
	return true
}

// dropPending forgets the in-memory tracking entry tryQueue stored for a job
// that was then dropped without running. Only the entry: the persisted
// pending_file_op row stays, because it is what the next start replays. Left
// behind, the entry would report the book busy to PendingJobs and
// PendingBookIDs for the rest of the process, since no worker will ever run
// the job that would have removed it.
func (p *FileIOPool) dropPending(bookID, opType string) {
	p.pending.Delete(pendingKey(bookID, opType))
}

// tryQueue records the job and attempts a non-blocking send onto the worker
// channel, holding submitMu for reading so Stop cannot close p.ch underneath
// the send. done reports whether the caller is finished: true when the job was
// queued (accepted) or the pool is stopped and the job was dropped (!accepted).
// done=false means the buffer was full and the caller must take the overflow path.
func (p *FileIOPool) tryQueue(bookID, opType string, intent metafetch.FetchIntent, fn func(), opts []fileIOJobOption) (done, accepted bool) {
	p.submitMu.RLock()
	defer p.submitMu.RUnlock()
	if p.stopped {
		slog.Warn("file I/O pool stopped, dropping job for book (op)", "bookID", logger.SanitizeLogValue(bookID), "opType", opType)
		return true, false
	}
	job := FileIOJob{BookID: bookID, OpType: opType, CreatedAt: time.Now(), Intent: intent}
	for _, o := range opts {
		o(&job)
	}
	p.pending.Store(pendingKey(bookID, opType), job)
	p.storePendingFileOp(job)
	p.start()

	select {
	case p.ch <- fileIOJobEntry{bookID: bookID, opType: opType, fn: fn}:
		return true, true
	default:
		return false, false
	}
}

// Pending returns the number of queued jobs.
func (p *FileIOPool) Pending() int {
	return len(p.ch)
}

// PendingJobs returns all in-flight / queued jobs for observability.
func (p *FileIOPool) PendingJobs() []FileIOJob {
	var jobs []FileIOJob
	p.pending.Range(func(_, v any) bool {
		if job, ok := v.(FileIOJob); ok {
			jobs = append(jobs, job)
		}
		return true
	})
	return jobs
}

// PendingBookIDs returns all book IDs with at least one pending file op.
// Deduped across op types.
func (p *FileIOPool) PendingBookIDs() []string {
	seen := map[string]struct{}{}
	p.pending.Range(func(_, v any) bool {
		if job, ok := v.(FileIOJob); ok {
			seen[job.BookID] = struct{}{}
		}
		return true
	})
	ids := make([]string, 0, len(seen))
	for id := range seen {
		ids = append(ids, id)
	}
	return ids
}

// Stop drains the queue and waits for in-flight jobs to finish,
// with a 30-second timeout to prevent blocking shutdown indefinitely.
// Safe to call multiple times.
func (p *FileIOPool) Stop() {
	p.submitMu.Lock()
	if p.stopped {
		p.submitMu.Unlock()
		return
	}
	p.stopped = true
	p.submitMu.Unlock()

	// Safe to close now. Every submitter either returned before we took the
	// write lock, or is blocked acquiring the read lock and will read stopped
	// as true. None is mid-send on p.ch, and no wg.Go can still be pending —
	// which is what makes the wg.Wait below a complete join rather than a join
	// of whichever goroutines happened to have registered by this instant.
	close(p.ch)

	done := make(chan struct{})
	go func() {
		p.wg.Wait()
		close(done)
	}()

	select {
	case <-done:
		slog.Info("file I/O pool stopped, all jobs complete")
	case <-time.After(30 * time.Second):
		slog.Warn("file I/O pool shutdown timed out after 30s, jobs may be incomplete", "p", p.Pending())
	}
}

// RecoverInterruptedFileOps re-queues any interrupted file I/O jobs.
// Called from the server startup sequence after services are ready. stop (nil
// never fires) ends the replay between jobs and frees a job waiting for an
// overflow slot; the rows not re-queued stay on disk for the next start.
func RecoverInterruptedFileOps(pool *FileIOPool, stop <-chan struct{}) {
	recoverInterruptedFileOps(pool, stop)
}

// --- Persistent tracking via PebbleDB ---

func pendingKey(bookID, opType string) string {
	return bookID + ":" + opType
}

func pebbleKey(bookID, opType string) string {
	return pendingFileOpPrefix + bookID + ":" + opType
}

// parsePebbleKey splits a stored key back into (bookID, opType).
// Accepts legacy keys without opType ("pending_file_op:{bookID}"), treating them as apply_metadata.
func parsePebbleKey(key string) (bookID, opType string, ok bool) {
	rest := strings.TrimPrefix(key, pendingFileOpPrefix)
	if rest == key {
		return "", "", false
	}
	// Last ":" separates bookID from opType. Book IDs shouldn't contain ":"
	// but be defensive: split on the last colon only.
	idx := strings.LastIndex(rest, ":")
	if idx < 0 {
		return rest, "apply_metadata", true
	}
	return rest[:idx], rest[idx+1:], true
}

// storePendingFileOp is a method on FileIOPool so it uses the pool's
// configured store (set via SetStore from NewServer) instead of
// reaching for database.GetGlobalStore (SERVER-GLOBAL-STORE-AUDIT
// phase 3a). Nil-safe — no-op if the pool has no store.
func (p *FileIOPool) storePendingFileOp(job FileIOJob) {
	if p == nil || p.store == nil {
		return
	}
	data, _ := json.Marshal(job)
	_ = p.store.SetRaw(pebbleKey(job.BookID, job.OpType), data)
}

// removePendingFileOp clears the persisted record for a finished job.
// See storePendingFileOp for the audit-phase rationale.
func (p *FileIOPool) removePendingFileOp(bookID, opType string) {
	if p == nil || p.store == nil {
		return
	}
	_ = p.store.DeleteRaw(pebbleKey(bookID, opType))
}

// recoverInterruptedFileOps re-queues any file I/O jobs that were in-flight
// when the server last shut down (or crashed). Uses the pool's
// configured store rather than database.GetGlobalStore
// (SERVER-GLOBAL-STORE-AUDIT phase 3a).
func recoverInterruptedFileOps(pool *FileIOPool, stop <-chan struct{}) {
	if pool == nil || pool.store == nil {
		return
	}
	store := pool.store

	keys, err := store.ScanPrefix(pendingFileOpPrefix)
	if err != nil || len(keys) == 0 {
		return
	}

	slog.Info("recovering interrupted file I/O operations", "keys_count", len(keys))

	for _, kv := range keys {
		// A stop ends the replay between jobs: the rows not yet re-queued stay
		// on disk and are replayed by the next start.
		select {
		case <-stop:
			lifecycleLog.Info("recovery of interrupted file I/O operations ended early by a stop; the rest replay at the next start")
			return
		default:
		}
		var job FileIOJob
		if err := json.Unmarshal(kv.Value, &job); err != nil {
			_ = store.DeleteRaw(kv.Key)
			continue
		}

		// Backfill fields for legacy entries that predate the opType split.
		if job.BookID == "" || job.OpType == "" {
			if bid, op, ok := parsePebbleKey(kv.Key); ok {
				if job.BookID == "" {
					job.BookID = bid
				}
				if job.OpType == "" {
					job.OpType = op
				}
			}
		}
		if job.OpType == "" {
			job.OpType = "apply_metadata"
		}
		if job.BookID == "" {
			_ = store.DeleteRaw(kv.Key)
			continue
		}

		fn, ok := lookupFileOpRecovery(job.OpType)
		if !ok {
			slog.Warn("no recovery handler for op type, removing stale key", "opType", job.OpType, "bookID", job.BookID)
			_ = store.DeleteRaw(kv.Key)
			continue
		}

		bookID := job.BookID
		opType := job.OpType
		// Only a record that says Interactive replays as attended. A record
		// with no intent (written before the field existed) or any other
		// value replays as Unattended: refusing a retired book's files is the
		// safe default, and an attended job that is lost to a restart can be
		// re-run by the person who asked for it.
		intent := metafetch.Unattended
		if job.Intent == metafetch.Interactive {
			intent = metafetch.Interactive
		}
		slog.Info("re-queuing file I/O for book (type, started)", "bookID", bookID, "opType", opType, "intent", intent.String(), "value2", job.CreatedAt.Format(time.RFC3339))
		if pool != nil {
			var opts []fileIOJobOption
			if job.Rename != nil {
				opts = append(opts, withRenameDecision(*job.Rename))
			}
			pool.submitTyped(stop, bookID, opType, intent, func() { fn(bookID, intent, job.Rename) }, opts...)
		}
	}
}

// applyMetadataRecoverer is the slice of *metafetch.Service the apply_metadata
// recovery replay needs. It deliberately does not include ApplyMetadataFileIO
// or WriteBackMetadataForBook: calling those two in a row is what tagged every
// file twice.
type applyMetadataRecoverer interface {
	// checkpoint, when non-nil, is the caller's scan stand-down check, re-run
	// before each file-writing step; nil means the caller holds none.
	FinishApplyFileWork(ctx context.Context, id, pendingCoverURL string, fileIO, writeTags bool, intent metafetch.FetchIntent, checkpoint func() error) error
}

// recoverApplyMetadataFileOp replays an interrupted apply's file work through
// the shared sequel, which writes the tags exactly once. Both apply_metadata
// recovery registrations (here and in server.go) route through it; they used
// to call ApplyMetadataFileIO and then WriteBackMetadataForBook, and with
// auto_write_tags_on_apply on the first had already written the tags. The
// pending cover URL was not persisted with the job, so nothing is downloaded.
// FinishApplyFileWork takes the path lock itself, per write, so the replay is
// locked exactly like the live job.
//
// intent is the replayed job's: the persisted FileIOJob.Intent, so a dialog
// apply interrupted by a restart still writes its (retired) book's files and a
// batch job's replay still refuses them.
//
// rename is the persisted FileIOJob.Rename: the decision the entry that queued
// the job made about whether it may rename (metafetch.WithRename), so a caller
// who could not organize does not get its files renamed by the replay. nil is a
// system job and renames as auto_rename_on_apply says.
func recoverApplyMetadataFileOp(svc applyMetadataRecoverer, bookID string, intent metafetch.FetchIntent, rename *bool) {
	// The restart replay re-runs every interrupted job at once: a bulk write,
	// so no .bak-* sibling per file (owner decision D69).
	ctx := tagger.WithoutBackup(context.Background())
	if rename != nil {
		ctx = metafetch.WithRename(ctx, *rename)
	}
	if err := svc.FinishApplyFileWork(ctx, bookID, "", true, true, intent, nil); err != nil {
		slog.Warn("recovery apply file work failed", "bookID", bookID, "err", err)
	}
}

// fileWorkRecoverer is the slice of *metafetch.Service the recovery
// registrations need.
type fileWorkRecoverer interface {
	applyMetadataRecoverer
	autoFetchRecoverer
	editWriteBackRecoverer
}

// registerFileOpRecoveries registers the replay handlers the server's file
// jobs persist under: apply_metadata, auto-fetch's own op type and the edit write-back's. svc yields
// the metadata service, or nil when the server has none.
//
// Each handler passes the replayed job's intent (the persisted
// FileIOJob.Intent, normalised by recoverInterruptedFileOps) straight to the
// file work. Dropping it here would replay every job as one fixed intent: an
// attended dialog apply that lost its retired book's files to a restart, or an
// unattended batch job's replay writing a retired book's files.
func registerFileOpRecoveries(svc func() fileWorkRecoverer) {
	RegisterFileOpRecovery("apply_metadata", func(bookID string, intent metafetch.FetchIntent, rename *bool) {
		s := svc()
		if s == nil {
			lifecycleLog.Warn("no server instance for apply_metadata recovery of book %s", logger.SanitizeLogValue(bookID))
			return
		}
		recoverApplyMetadataFileOp(s, bookID, intent, rename)
	})
	RegisterFileOpRecovery(autoFetchFileOpType, func(bookID string, intent metafetch.FetchIntent, _ *bool) {
		s := svc()
		if s == nil {
			lifecycleLog.Warn("no server instance for auto-fetch file work recovery of book %s", logger.SanitizeLogValue(bookID))
			return
		}
		recoverAutoFetchFileOp(s, bookID, intent)
	})
	RegisterFileOpRecovery(editFileOpType, func(bookID string, intent metafetch.FetchIntent, _ *bool) {
		s := svc()
		if s == nil {
			lifecycleLog.Warn("no server instance for edit write-back recovery of book %s", logger.SanitizeLogValue(bookID))
			return
		}
		recoverEditWriteBack(s, bookID, intent)
	})
}

// autoFetchFileOpType is the file-I/O pool op type for auto-fetch's file work.
// It is separate from apply_metadata so a replay after a restart runs the
// auto-fetch rules (never create a library copy), not a manual apply's.
const autoFetchFileOpType = "auto_fetch_file_work"

// autoFetchRecoverer is the slice of *metafetch.Service the auto-fetch replay needs.
type autoFetchRecoverer interface {
	FinishAutoFetchFileWork(ctx context.Context, id, pendingCoverURL string, writeTags bool, intent metafetch.FetchIntent) error
}

// recoverAutoFetchFileOp replays interrupted auto-fetch file work. It is
// resubmitted on the pool by RecoverInterruptedFileOps and, like the live job,
// takes no lock here: FinishAutoFetchFileWork locks each write on the path it
// writes (the library copy's for a protected book).
func recoverAutoFetchFileOp(svc autoFetchRecoverer, bookID string, intent metafetch.FetchIntent) {
	// Bulk, like the apply replay above: no .bak-* sibling per file (D69).
	if err := svc.FinishAutoFetchFileWork(tagger.WithoutBackup(context.Background()), bookID, "", config.AppConfig.WriteBackMetadata, intent); err != nil {
		slog.Warn("recovery auto-fetch file work failed", "bookID", bookID, "err", err)
	}
}

// newAutoFetchScheduler returns the metafetch.FileWorkScheduler the server
// wires: the work is queued on the file-I/O pool under its own op type, so a
// restart replays it with the auto-fetch rules. With no pool (test servers) it
// runs inline.
//
// It takes no path lock. The file work locks for itself
// (metafetch.Service.SetPathLocker, wired in server.go), on the library copy's
// path for a protected book and on the post-rename path for the tag write.
// Until 2026-09-12 this wrapped the whole job in a lock on the ORIGINAL
// book's path: for a protected book nothing wrote that path, and the tag write
// ran after the rename under the pre-rename key.
func newAutoFetchScheduler(pool func() *FileIOPool) metafetch.FileWorkScheduler {
	return func(bookID string, intent metafetch.FetchIntent, work func()) {
		p := pool()
		if p == nil {
			work()
			return
		}
		p.SubmitTyped(bookID, autoFetchFileOpType, intent, work)
	}
}

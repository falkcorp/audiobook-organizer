// file: internal/metafetch/apply_timings.go
// guid: 8d4c2a61-9f3e-4b07-a5d8-1e6b7c0f29a3

package metafetch

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"golang.org/x/sync/errgroup"
)

// Phase names reported in the per-book "apply phase durations" line. The
// order here is the order they are printed in.
const (
	PhaseGateWait = "gate_wait" // waiting for the process-wide write-back gate (server)
	PhaseApplyDB  = "apply_db"  // ApplyMetadataCandidateWithOptions: DB apply, MATCH-4 dup check, provenance
	PhaseLockWait = "lock_wait" // waiting for book / path locks
	PhaseCover    = "cover"     // cover download (network) + cover_url update
	PhaseCopyLock = "copy_lock" // library-copy lookup/creation under the version-group lock
	PhaseEmbed    = "embed"     // cover embed into the audio files
	PhaseRename   = "rename"    // rename planning, moves, and their book_file row updates
	PhaseTagPrep  = "tag_prep"  // author/narrator resolution, file listing before tag writes
	PhaseTags     = "tags"      // per-file tag reads + safe writes
	PhaseDBPost   = "db_post"   // history, last_written_at, needs_rescan, sibling tags, checkpoints
)

var phaseOrder = []string{
	PhaseGateWait, PhaseApplyDB, PhaseLockWait, PhaseCover, PhaseCopyLock,
	PhaseEmbed, PhaseRename, PhaseTagPrep, PhaseTags, PhaseDBPost,
}

// ApplyPhaseTimings accumulates how long one book's apply spent in each phase,
// so production logs say where the time went. Before 2026-09-13 a one-book
// apply took 87s with two ~35s stretches that logged nothing at all.
//
// A nil *ApplyPhaseTimings is valid and records nothing. Safe for concurrent
// use.
type ApplyPhaseTimings struct {
	start time.Time
	mu    sync.Mutex
	d     map[string]time.Duration
	files atomic.Int64
}

// NewApplyPhaseTimings starts a timer; its total runs from now.
func NewApplyPhaseTimings() *ApplyPhaseTimings {
	return &ApplyPhaseTimings{start: time.Now(), d: make(map[string]time.Duration)}
}

// Add adds d to phase.
func (t *ApplyPhaseTimings) Add(phase string, d time.Duration) {
	if t == nil {
		return
	}
	t.mu.Lock()
	t.d[phase] += d
	t.mu.Unlock()
}

// Since adds the time elapsed since start to phase.
func (t *ApplyPhaseTimings) Since(phase string, start time.Time) {
	t.Add(phase, time.Since(start))
}

// AddFiles counts n audio files the tag write considered.
func (t *ApplyPhaseTimings) AddFiles(n int) {
	if t == nil {
		return
	}
	t.files.Add(int64(n))
}

// Get returns the time recorded for phase.
func (t *ApplyPhaseTimings) Get(phase string) time.Duration {
	if t == nil {
		return 0
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.d[phase]
}

// String renders "gate_wait=0ms apply_db=812ms ... total=4210ms files=58".
//
// Only phases that were actually MEASURED appear. A phase this timer never
// saw is left out rather than printed as 0ms: the single-book apply handler
// runs its DB apply before the file work starts its timer, and a line saying
// "apply_db=0ms" there would claim a measurement that was never made.
func (t *ApplyPhaseTimings) String() string {
	if t == nil {
		return ""
	}
	t.mu.Lock()
	defer t.mu.Unlock()
	var b strings.Builder
	for _, p := range phaseOrder {
		if d, ok := t.d[p]; ok {
			fmt.Fprintf(&b, "%s=%dms ", p, d.Milliseconds())
		}
	}
	fmt.Fprintf(&b, "total=%dms files=%d", time.Since(t.start).Milliseconds(), t.files.Load())
	return b.String()
}

var applyTimingLog = logger.New("metafetch")

// applyTimingSink receives the rendered per-book line. A package variable so a
// test can capture it; production logs it at Info.
var applyTimingSink = func(id, line string) {
	applyTimingLog.Info("apply phase durations book_id=%s %s", logger.SanitizeLogValue(id), line)
}

// logApplyPhaseTimings emits the one per-book phase-duration line.
func logApplyPhaseTimings(id string, t *ApplyPhaseTimings) {
	if t == nil {
		return
	}
	applyTimingSink(id, t.String())
}

// maxFileWritersPerBook caps one book's concurrent per-file tag writers. The
// process-wide write-back gate (8 slots) is the real bound; this only stops
// one book from taking every free slot at once.
const maxFileWritersPerBook = 4

// runFileWrites calls fn(i) exactly once for every i in [0, n), using up to
// maxFileWritersPerBook goroutines.
//
// The FIRST writer always runs, on the caller's goroutine, with no gate slot:
// it is the writer the caller already accounts for (batch apply and bulk
// write-back hold one gate slot per book around this), i.e. exactly the one
// sequential writer that existed before. Every EXTRA writer needs its own
// slot, taken with fileWriteSlot, which never blocks: if no slot is free
// right now the book simply gets fewer writers. So:
//   - concurrent file writers across the process never exceed the gate's
//     limit (plus, as before, the untokened single writer of a caller that
//     holds no slot);
//   - a book can never wait on a slot while holding one, so no deadlock;
//   - with no gate wired (tests, organize's per-call service) it is the old
//     sequential loop.
//
// Workers pull indices from a shared counter, so each file is written by
// exactly one writer, once.
//
// Once ctx is done no further file is started. A canceled bulk run used to
// keep writing every remaining file of the book it was on: on 2026-12-21 a
// canceled dedup.series-normalize kept tagging a 1,626-file folder for half
// an hour, until the service was restarted.
func (mfs *Service) runFileWrites(ctx context.Context, n int, fn func(i int)) {
	if n <= 0 {
		return
	}
	var next atomic.Int64
	work := func() {
		for {
			if ctx.Err() != nil {
				return
			}
			i := int(next.Add(1) - 1)
			if i >= n {
				return
			}
			fn(i)
		}
	}
	var g errgroup.Group
	g.SetLimit(maxFileWritersPerBook)
	if mfs.fileWriteSlot != nil {
		for extra := 1; extra < maxFileWritersPerBook && extra < n; extra++ {
			release, ok := mfs.fileWriteSlot()
			if !ok {
				break
			}
			g.Go(func() error {
				defer release()
				work()
				return nil
			})
		}
	}
	work()
	_ = g.Wait() // workers never return an error
}

// writeFileTagsSafe is the one per-file tag write of writeBackForBook: an
// atomic temp-copy write that keeps a create_backups backup when ctx wants
// one. bookFileID/store, when set,
// let WriteTagsSafe persist the file's before/after hashes.
//
// A protected path is REFUSED here, never redirected: the tag-write guard
// (tagger.ResolvePathForWrite) runs with the importer removed, so a protected
// file -- or any file while the Deluge list has not loaded -- returns an error
// wrapping tagger.ErrProtectedPathWrite and is not touched. Write-back deals
// with a protected book at the book level instead: fileWorkTarget gives its
// library copy, or nothing, and mfs.isProtectedPath (which includes the
// Deluge list) skips each protected file before it gets here. Importing file
// by file from here, as this did briefly on 2026-09-14, put each file at
// RootDir/<basename> with no book folder: a multi-file book's files collided
// or half-imported, a single-file book's row kept the seeding path, and with
// DelugeMoveEnabled the torrent's storage was moved into the library root.
//
// ctx decides the create_backups sibling (tagger.BackupWanted): this write is
// shared by the single-book write-back, the apply pipeline and the bulk
// write-back ops, and only the bulk ops wrap ctx with tagger.WithoutBackup.
func (mfs *Service) writeFileTagsSafe(ctx context.Context, path string, tagMap map[string]any, opts fileops.WriteTagsSafeOptions, opConfig fileops.OperationConfig) (err error) {
	opts = mfs.withProvenance(opts)
	// A failed write goes in the file ledger (the success is recorded by
	// WriteTagsSafe itself through opts.Provenance). A protected-path refusal
	// is a deliberate skip, not a failure.
	defer func() {
		if err != nil && !errors.Is(err, tagger.ErrProtectedPathWrite) {
			mfs.appendTagWriteFailed(path, opts, err)
		}
	}()
	deps := mfs.safeWriteDeps
	deps.Importer = nil
	if _, err := tagger.ResolvePathForWrite(ctx, path, deps); err != nil {
		return err
	}
	if mfs.fileTagWrite != nil {
		return mfs.fileTagWrite(path, tagMap)
	}
	opts.KeepBackup = tagger.BackupWanted(ctx)
	// verify_after_write: metadata.WriteMetadataToFileAtomic reads the file back
	// after the rename and returns tagger.ErrVerifyAfterWrite when a tag did not
	// land. The file stays as written, so the callers count it as a failed write
	// (a Warn and a failed-file count), not a retryable one.
	return metadata.WriteMetadataToFileAtomic(path, tagMap, opConfig, opts, tagger.SafeWriteDeps{
		HashStore:  mfs.db,
		Provenance: opts.Provenance,
	})
}

// bookFileWriteOpts returns the WriteTagsSafe options that persist hashes
// against f's book_file row, or none when f has no row. A lookup error is
// logged at Warn (it was dropped silently) and the write goes ahead without
// recording.
func (mfs *Service) bookFileWriteOpts(f string) fileops.WriteTagsSafeOptions {
	return mfs.withProvenance(fileops.HashOptionsForPath(mfs.db, f))
}

// tagWriteActor names metafetch's tag writes on the file ledger.
const tagWriteActor = "metafetch.write-back"

// withProvenance adds the file ledger to a tag write's options. Until this
// existed no metafetch write set Provenance, so FileEventTagsWritten was never
// emitted in production.
func (mfs *Service) withProvenance(opts fileops.WriteTagsSafeOptions) fileops.WriteTagsSafeOptions {
	if mfs.provenance != nil && opts.Provenance == nil {
		opts.Provenance = mfs.provenance
		if opts.Actor == "" {
			opts.Actor = tagWriteActor
		}
	}
	return opts
}

// appendTagWriteFailed records a failed write on the file ledger. The ledger
// refuses an event with neither a book_file id nor a hash, and a failed write
// has no hash, so a file with no book_file row is left to the outcome ledger.
func (mfs *Service) appendTagWriteFailed(path string, opts fileops.WriteTagsSafeOptions, err error) {
	if mfs.provenance == nil || opts.BookFileID == "" {
		return
	}
	if aerr := mfs.provenance.AppendFileEvent(database.FileEvent{
		BookFileID: opts.BookFileID, Path: path, Kind: database.FileEventTagWriteFailed,
		Detail: err.Error(), Actor: tagWriteActor,
	}); aerr != nil {
		applyTimingLog.Warn("file ledger: tag_write_failed event not recorded for book file %s: %s",
			logger.SanitizeLogValue(opts.BookFileID), logger.SanitizeLogValue(aerr.Error()))
	}
}

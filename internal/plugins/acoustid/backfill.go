// file: internal/plugins/acoustid/backfill.go
// guid: f6a7b8c9-d0e1-2345-def0-123456789abc

package acoustid

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
)

// backfillKind is rule R3's native kind for acoustid.backfill.
const backfillKind = tasks.Kind("books.acoustid.backfill")

// backfillHelp is the definition's description, HEAD's and the native kind's
// Help (rule R5: verbatim).
const backfillHelp = "Generates raw AcoustID (fpcalc) fingerprints for files that have none, including legacy segment-only rows."

// backfillEnv is what the backfill core takes from its shell (rules R2 and R10):
// reads through Store, every fingerprint and signature write through Writer.
// Workers is the fpcalc pool size (backfillWorkers); HasEngine is HEAD's
// "dedup engine available" gate, which the body never uses beyond refusing
// without one; Host carries the fpcalc probe.
type backfillEnv struct {
	kindEnv
	Store     kindStore
	Writer    kindWriter
	Workers   func() int
	HasEngine bool
	Host      hostHooks
}

// backfillResult is the native run's result: the tallies in the closing message.
// HEAD stored no result, so its shell drops it.
type backfillResult struct {
	Books         int `json:"books"`
	Fingerprinted int `json:"fingerprinted"`
	Skipped       int `json:"skipped"`
	Ineligible    int `json:"ineligible"`
	Failed        int `json:"failed"`
	// Gone counts files whose row was deleted (or now points at another path)
	// by the time their fingerprint was saved under the book's lock.
	Gone int `json:"gone,omitempty"`
}

// backfillParallelism is the book pool (rule R4): HEAD's
// RunItemsOptions.Concurrency is backfillWorkers() (the FP_PARALLEL_WORKERS
// knob, default 4), which also sizes the shared per-file fpcalc semaphore.
func backfillParallelism(workers int) tasks.Parallelism {
	return tasks.Fixed(workers, "one fpcalc subprocess per in-flight file; sized from the FP_PARALLEL_WORKERS knob (backfillWorkers), default 4")
}

// backfillPageSize is how many books one page loads. The op used to load the
// whole book table up front (GetAllBooksFullFrom("", 0)), which held ~862 MB of
// live heap in production and was implicated in three OOM kills in one night
// (server_lifecycle.go's acoustid_backfill gate). A page is a few MB.
const backfillPageSize = 500

// BackfillParams is the checkpoint state written by reporter.Checkpoint and
// restored into params on ResumeRestart.
type BackfillParams struct {
	// AfterBookID is the cursor: every book up to and including this ID, in
	// GetAllBooksFullFrom order, is finished. It is written only after a whole
	// page has drained, so out-of-order completion inside a page can never put
	// an unfinished book below it.
	AfterBookID string `json:"after_book_id,omitempty"`

	// LastProcessedBookID (pre-2026-09-07, sequential runs) and
	// Watermark/WatermarkBookID (2026-09-07 to 2026-09-12, whole-table load)
	// are older checkpoint formats. Both are READ so a checkpoint from an older
	// binary resumes instead of starting over; neither is written. Each names a
	// book with every earlier book already done, which is exactly a cursor.
	LastProcessedBookID string `json:"last_processed_book_id,omitempty"`
	Watermark           int    `json:"watermark,omitempty"`
	WatermarkBookID     string `json:"watermark_book_id,omitempty"`
}

// resumeCursor returns the book ID to resume after, preferring the newest
// checkpoint format present.
func resumeCursor(state BackfillParams) string {
	switch {
	case state.AfterBookID != "":
		return state.AfterBookID
	case state.WatermarkBookID != "":
		return state.WatermarkBookID
	default:
		return state.LastProcessedBookID
	}
}

// backfillTally counts per-file outcomes across the whole run.
//
// The fields are atomic rather than plain ints because they are written from
// every worker goroutine AND read from the RunItems Label closure, which
// run_items.go invokes inside each worker too. Under a plain int the reads are a
// race and the increments are a lost update.
type backfillTally struct {
	fingerprinted atomic.Int64
	skipped       atomic.Int64
	ineligible    atomic.Int64
	failed        atomic.Int64
	gone          atomic.Int64

	// reasons breaks ineligible down by fingerprintEligibility's reason. Until
	// 2026-09-12 ineligible outcomes were dropped on the floor, which is how an
	// 08-12 run could report "fingerprinted=0 skipped=476256" with ~266k rows
	// unaccounted for.
	mu      sync.Mutex
	reasons map[string]int64

	// books is the number of books the pages have drained, set by the (single)
	// page loop after each page and read by the same goroutine at the end.
	books int
}

func (t *backfillTally) record(outcome fingerprintFileOutcome, reason string) {
	switch outcome {
	case fingerprintOutcomeFingerprinted:
		t.fingerprinted.Add(1)
	case fingerprintOutcomeSkipped:
		t.skipped.Add(1)
	case fingerprintOutcomeFailed:
		t.failed.Add(1)
	case fingerprintOutcomeGone:
		t.gone.Add(1)
	case fingerprintOutcomeIneligible:
		t.ineligible.Add(1)
		if strings.HasPrefix(reason, "non_audio_ext:") {
			reason = "non_audio_ext"
		}
		t.mu.Lock()
		if t.reasons == nil {
			t.reasons = make(map[string]int64)
		}
		t.reasons[reason]++
		t.mu.Unlock()
	}
}

func (t *backfillTally) reasonCounts() map[string]int64 {
	t.mu.Lock()
	defer t.mu.Unlock()
	return maps.Clone(t.reasons)
}

func (t *backfillTally) summary() string {
	return fmt.Sprintf("fingerprinted=%d skipped=%d ineligible=%d failed=%d gone=%d",
		t.fingerprinted.Load(), t.skipped.Load(), t.ineligible.Load(), t.failed.Load(), t.gone.Load())
}

// fingerprintFileFn runs fpcalc for one eligible file and returns what it
// computed, unsaved (computeFingerprint). A variable so tests can substitute a
// fake: the real one needs an fpcalc binary, which CI does not have. The save
// (saveFingerprint) is not part of it, so a fake still goes through the
// book's lock.
var fingerprintFileFn = computeFingerprint

// fileFingerprintLengthFn and fileSegmentsFn are the fpcalc/ffmpeg calls in
// doFingerprintFile, variables so tests can drive each branch without the
// binaries.
var (
	fileFingerprintLengthFn = fingerprint.FileFingerprintLength
	fileSegmentsFn          = fingerprint.FileSegments
)

// backfillBookVia is backfillBook over the store it is handed: a view joining
// the run's read store and writer, so the fingerprint and signature writes reach
// the writer and nothing else (rule R10).
//
// lock holds b for each file's save and for the signature. The book's files
// are fingerprinted side by side but saved one at a time (lock.serialized),
// because they share one item's run context and an item holds one lock set at
// a time.
func backfillBookVia(ctx context.Context, lock bookLocker, store pluginStore, b database.Book, tally *backfillTally, fpSem chan struct{}, logger *slog.Logger) error {
	var saveMu sync.Mutex
	lock = lock.serialized(&saveMu)
	files, ferr := store.GetBookFiles(b.ID)
	if ferr != nil {
		logger.Warn("acoustid backfill: list book files", "book_id", b.ID, "error", ferr)
		return nil
	}

	var (
		modified atomic.Bool
		wg       sync.WaitGroup
	)
	for _, f := range files {
		outcome, reason, stop := fingerprintEligibility(f, false)
		if stop {
			tally.record(outcome, reason)
			continue
		}
		// Acquire BEFORE spawning, so the goroutine count per book is bounded
		// by the semaphore too, not by the book's file count.
		select {
		case fpSem <- struct{}{}:
		case <-ctx.Done():
			wg.Wait()
			return ctx.Err()
		}
		wg.Go(func() {
			defer func() { <-fpSem }()
			out := saveFingerprint(ctx, lock, store, f, fingerprintFileFn(f, false))
			tally.record(out, "")
			if out == fingerprintOutcomeFingerprinted {
				modified.Store(true)
				// Per-slot pause, held while the slot is: it leaves headroom
				// between fpcalc invocations without capping total throughput.
				time.Sleep(fingerprintThrottle)
			}
		})
	}
	wg.Wait()
	if err := ctx.Err(); err != nil {
		return err
	}

	// Also rebuild a legacy-era signature: it was synthesized from misdecoded
	// prints and is ignored by every consumer until replaced (or cleared).
	if modified.Load() || b.BookSigV1 == nil || !b.HasCurrentBookSig() {
		if err := synthesizeBookSignatureForBook(ctx, lock, store, b.ID); err != nil {
			logger.Warn("synthesize book signature", "book_id", b.ID, "error", err)
		}
	}
	return nil
}

// backfillItemsOptions is the per-page loop's settings in the engine-neutral
// shape both pools take. The counter Label (tally.summary) only HEAD's pool
// carries; the pure label is what a native run shows (seams.d/F5-05.md).
func backfillItemsOptions(offset, total int, tally *backfillTally) kindItemsOptions {
	return kindItemsOptions{
		ProgressBase:  offset,
		ProgressTotal: total,
		PureLabel: func(i, t int) string {
			return fmt.Sprintf("Books %d/%d", offset+i+1, t)
		},
		Label: func(i, t int) string {
			return fmt.Sprintf("Books %d/%d (%s)", offset+i+1, t, tally.summary())
		},
	}
}

// backfillWorkers returns the fingerprint worker-pool size, reading the same
// FP_PARALLEL_WORKERS knob as the rescan op so an operator has one dial for
// fpcalc pressure rather than two that disagree. It sizes both the book pool
// and the shared per-file semaphore.
func backfillWorkers() int {
	if n := config.AppConfig.FPParallelWorkers; n >= 1 && n <= 32 {
		return n
	}
	return 4
}

// fingerprintLengthSec maps config.FingerprintLengthSec onto fpcalc's -length.
// Unset/0 is fpcalc's own 120 s default — the window every stored fingerprint
// was made with — so an unconfigured deployment behaves exactly as before.
//
// Whole-file mode (-length 0) is deliberately NOT reachable from config: it
// measured ~80x the decode work on 2026-09-12, so a stray minus sign must not
// turn a two-hour pass into a multi-day one. Negative values fall back to the
// default with a warning; choosing whole-file is a code change.
//
// Values above maxFingerprintLengthSec are clamped to it with a warning, for
// the same reason: a typo such as 12000 would otherwise be whole-file mode for
// nearly every audiobook chapter.
func fingerprintLengthSec() int {
	n := config.AppConfig.FingerprintLengthSec
	switch {
	case n == 0:
		return fingerprint.DefaultAnalysisLengthSec
	case n < 0:
		negativeLengthWarn.Do(func() {
			slog.Warn("fingerprint_length_sec is negative; using the 120 s default (whole-file mode is not configurable)",
				"configured", n)
		})
		return fingerprint.DefaultAnalysisLengthSec
	case n > maxFingerprintLengthSec:
		oversizeLengthWarn.Do(func() {
			slog.Warn("fingerprint_length_sec is above the cap; clamping",
				"configured", n, "cap", maxFingerprintLengthSec)
		})
		return maxFingerprintLengthSec
	default:
		return n
	}
}

// maxFingerprintLengthSec caps the configurable fpcalc -length at ten minutes,
// five times the default window.
const maxFingerprintLengthSec = 600

var negativeLengthWarn, oversizeLengthWarn sync.Once

// backfillCore is the body of runBackfill, shared by both shells. params is
// HEAD's checkpoint (ResumeRestart re-dispatches with the last checkpoint as the
// params, decoded here leniently: a bad one is logged and means a fresh start);
// a native run has no such params and restores the same struct through
// env.Restore instead.
func backfillCore(ctx context.Context, params json.RawMessage, env backfillEnv) (backfillResult, error) {
	if !env.HasEngine {
		return backfillResult{}, fmt.Errorf("dedup engine not available")
	}

	if !env.Host.FingerprintAvailable() {
		env.Logger.Info("acoustid backfill: no fingerprint backend found, skipping")
		return backfillResult{}, nil
	}

	if env.Store == nil {
		return backfillResult{}, fmt.Errorf("database store not available")
	}

	var state BackfillParams
	if env.Restore != nil {
		if ok, err := env.Restore(&state); err != nil {
			env.Logger.Error("failed to restore checkpoint", "error", err)
			state = BackfillParams{}
		} else if !ok {
			state = BackfillParams{}
		}
	} else if len(params) > 0 {
		if err := json.Unmarshal(params, &state); err != nil {
			env.Logger.Error("failed to unmarshal checkpoint", "error", err)
			state = BackfillParams{}
		}
	}

	var tally backfillTally
	if err := backfillPagesCore(ctx, state, &tally, env); err != nil {
		return backfillResult{}, err
	}
	if reasons := tally.reasonCounts(); len(reasons) > 0 {
		env.Logger.Info("acoustid backfill: ineligible reason breakdown", "reasons", reasons)
	}
	return backfillResult{
		Books: tally.books, Fingerprinted: int(tally.fingerprinted.Load()), Skipped: int(tally.skipped.Load()),
		Ineligible: int(tally.ineligible.Load()), Failed: int(tally.failed.Load()), Gone: int(tally.gone.Load()),
	}, nil
}

// backfillPagesCore is backfillPages over the env it is handed.
func backfillPagesCore(ctx context.Context, state BackfillParams, tally *backfillTally, env backfillEnv) error {
	logger := env.Logger
	cursor := resumeCursor(state)
	store := kindView{env.Store, env.Writer}

	// Progress denominator only. A failed count leaves the bar unsized; it
	// does not stop the run.
	total, cerr := env.Store.CountAllBooks()
	if cerr != nil {
		logger.Warn("acoustid backfill: count books", "error", cerr)
		total = 0
	}
	prog := newProgress(env.kindEnv, total)
	prog.Start(fmt.Sprintf("Backfilling fingerprints for %d books…", total))

	// The book pool and the per-file semaphore are sized from one value. The
	// injected Workers hook is not clamped (HEAD's backfillWorkers always
	// returned 1..32, a KindDeps hook need not), and a zero here made the
	// semaphore unbuffered, so the first file waited on it until the run was
	// cancelled. Fixed clamps to [1, MaxFixed], so taking the semaphore's
	// size from the pool's Parallelism keeps the two from disagreeing.
	par := backfillParallelism(env.Workers())
	fpSem := make(chan struct{}, par.Workers())
	done := 0
	restarted := false
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := env.Store.GetAllBooksFullFrom(cursor, backfillPageSize)
		if err != nil {
			return fmt.Errorf("load books after %q: %w", cursor, err)
		}
		// Only an empty page ends the walk. A short page is not the end of
		// the table: a store may return fewer rows than asked for (rows that
		// vanished between listing and loading), and treating that as the
		// end reported a truncated run as complete.
		if len(page) == 0 {
			if done == 0 && cursor != "" && !restarted && cursorIsStaleVia(env.Store, cursor) {
				// GetAllBooksFullFrom seeks past the cursor, so a checkpoint
				// naming a since-deleted book normally resumes at its
				// successor and never lands here. An empty first page with a
				// cursor that no longer exists means the store did not seek
				// (or the book was the last one and is gone): start over
				// rather than report success having done nothing. The op is
				// idempotent; redoing work is only slow. A cursor that still
				// exists is the last book, and the run is simply finished.
				logger.Warn("acoustid backfill: checkpoint cursor yields no books and no longer exists; restarting from the beginning",
					"cursor", cursor)
				cursor, restarted = "", true
				continue
			}
			break
		}

		err = env.Items(ctx, par, len(page), backfillItemsOptions(done, total, tally), func(ctx context.Context, i int) error {
			return backfillBookVia(ctx, env.Lock, store, page[i], tally, fpSem, logger)
		})
		if err != nil {
			return err
		}

		done += len(page)
		tally.books = done
		cursor = page[len(page)-1].ID
		if err := env.Checkpoint(BackfillParams{AfterBookID: cursor}); err != nil {
			logger.Warn("acoustid backfill: checkpoint", "cursor", cursor, "error", err)
		}
	}

	prog.Done("Acoustid backfill complete: " + tally.summary())
	return nil
}

// cursorIsStaleVia is cursorIsStale over the read store it is handed.
func cursorIsStaleVia(store interface {
	GetBookByID(id string) (*database.Book, error)
}, cursor string) bool {
	b, err := store.GetBookByID(cursor)
	return err != nil || b == nil
}

// fingerprintFileOutcome is the result of attempting to fingerprint a single book_file.
type fingerprintFileOutcome int

const (
	fingerprintOutcomeFingerprinted fingerprintFileOutcome = iota
	fingerprintOutcomeSkipped
	fingerprintOutcomeIneligible
	fingerprintOutcomeFailed
	// fingerprintOutcomeGone: the file's row was deleted, or now names another
	// path, by the time its result was saved under the book's lock. Nothing
	// was written; the caller counts it as a skip.
	fingerprintOutcomeGone
)

// fingerprintThrottle is the sleep between successful fingerprint operations.
const fingerprintThrottle = 10 * time.Millisecond

// fpcalcDecodableExtensions are the containers fpcalc can decode. This is a
// CAPABILITY list, not the library's supported_extensions, and the two
// deliberately disagree in both directions: it carries .alac/.ape/.wv, which
// are not library extensions, and it omits .aax/.aaxc, which are — those are
// DRM-encrypted and this application cannot decode them. Routing this through config would both drop three
// formats and queue every Audible file for a fingerprint that can only fail.
var fpcalcDecodableExtensions = map[string]bool{
	".aac":  true,
	".aiff": true,
	".alac": true,
	".ape":  true,
	".flac": true,
	".m4a":  true,
	".m4b":  true,
	".mp3":  true,
	".ogg":  true,
	".opus": true,
	".wav":  true,
	".wma":  true,
	".wv":   true,
}

// fpcalcAvailable reports whether a raw (fpcalc) print can be produced. A
// variable so eligibility tests do not depend on the test host's PATH.
//
// Cached for a minute: eligibility asks once per Seg0-only row, and the lookup
// is an os.Stat or a PATH walk. The TTL still lets an fpcalc installed while
// the process runs be noticed without a restart.
var fpcalcAvailable = cachedAvailability(fingerprint.WholeFileAvailable, time.Minute)

func cachedAvailability(probe func() bool, ttl time.Duration) func() bool {
	var (
		mu      sync.Mutex
		at      time.Time
		checked bool
		val     bool
	)
	return func() bool {
		mu.Lock()
		defer mu.Unlock()
		if !checked || time.Since(at) > ttl {
			val, at, checked = probe(), time.Now(), true
		}
		return val
	}
}

// hasUsableFingerprint reports whether f already carries the fingerprint the
// backfill would produce, so re-running fpcalc would gain nothing.
//
// A raw print, or its memdb-safe proxy AcoustIDFingerprintDurationSec > 0, is
// done. A legacy Seg0-only row is NOT done while fpcalc is available: counting
// it as done (as this check did until 2026-09-12) left ~81k segment-only rows
// with no raw print forever, because the default run skipped them and only
// force=true — which recomputes everything in scope — would reach them. With no
// fpcalc the segment fallback is the best available, so Seg0 counts.
//
// A raw print is done only when it is CURRENT-era (AcoustIDFPVersion). A
// legacy-era print (written before the 2026-09-19 decoder fix) holds
// misdecoded bytes, so the nightly run re-fingerprints it; the selection is
// by era, so a resumed or repeated run never redoes a row it already fixed.
// Without fpcalc a legacy print cannot be replaced (the segment fallback
// writes no raw print), so it counts as done rather than looping nightly.
func hasUsableFingerprint(f database.BookFile) bool {
	if len(f.AcoustIDFingerprint) > 0 || f.AcoustIDFingerprintDurationSec > 0 {
		return f.HasCurrentPrint() || !fpcalcAvailable()
	}
	return f.AcoustIDSeg0 != "" && !fpcalcAvailable()
}

// fingerprintEligibility classifies whether a BookFile is a candidate for
// fingerprinting. Returns the terminal outcome, a human-readable reason (only
// meaningful when outcome == fingerprintOutcomeIneligible), and `true` when
// the caller should stop. Returns the zero value and `false` when the caller
// should proceed with fpcalc. Pure function, no I/O except os.Stat.
func fingerprintEligibility(f database.BookFile, force bool) (fingerprintFileOutcome, string, bool) {
	if !force && hasUsableFingerprint(f) {
		return fingerprintOutcomeSkipped, "", true
	}
	// SkipScan is the user's explicit "exclude from scans/fingerprinting" and
	// holds even under force. Before 2026-09-12 nothing here read it; a
	// SkipScan row was left alone only when it happened to carry a Seg0.
	if f.SkipScan {
		return fingerprintOutcomeIneligible, "skip_scan", true
	}
	// Permanently-failed files (too short, corrupt, DRM) are skipped unless
	// force=true, which allows an operator to retry specific files intentionally.
	if f.FingerprintFailedAt != nil && !force {
		return fingerprintOutcomeIneligible, "permanent_failure", true
	}
	if f.FilePath == "" {
		return fingerprintOutcomeIneligible, "empty_path", true
	}
	if f.Missing {
		return fingerprintOutcomeIneligible, "marked_missing", true
	}
	if _, ok := fpcalcDecodableExtensions[strings.ToLower(filepath.Ext(f.FilePath))]; !ok {
		return fingerprintOutcomeIneligible, "non_audio_ext:" + strings.ToLower(filepath.Ext(f.FilePath)), true
	}
	if _, err := os.Stat(f.FilePath); err != nil {
		return fingerprintOutcomeIneligible, "file_not_found", true
	}
	return 0, "", false
}

// fingerprintBookFile generates and persists a chromaprint for a single
// book_file row. Prefers fpcalc when available; falls back to 7-segment
// ffmpeg mode when fpcalc is not installed. In segment mode only
// Seg0-Seg6 are written; AcoustIDFingerprint stays empty until fpcalc is
// installed and a force-rescan is run.
func fingerprintBookFile(ctx context.Context, lock bookLocker, store pluginStore, f database.BookFile, force bool) fingerprintFileOutcome {
	if outcome, _, stop := fingerprintEligibility(f, force); stop {
		return outcome
	}
	return doFingerprintFile(ctx, lock, store, f, force)
}

// doFingerprintFile runs fpcalc/ffmpeg and persists the result. Callers must
// have already confirmed eligibility via fingerprintEligibility. force=true
// additionally clears legacy Seg1..6 fields.
func doFingerprintFile(ctx context.Context, lock bookLocker, store pluginStore, f database.BookFile, force bool) fingerprintFileOutcome {
	return saveFingerprint(ctx, lock, store, f, fingerprintFileFn(f, force))
}

// fingerprintResult is what one fpcalc/ffmpeg pass made of a file, not yet
// saved: the outcome to report when the save goes through, and the columns
// to set on the row (a fresh print, or a failure tombstone). A nil apply
// writes nothing (a test fake's).
type fingerprintResult struct {
	outcome fingerprintFileOutcome
	apply   func(*database.BookFile)
}

// computeFingerprint runs fpcalc/ffmpeg on f and returns the columns to set.
// It reads nothing from the store and writes nothing: the decode is the slow
// part of a file and runs with no lock held.
//
// fpcalc analyses the first fingerprintLengthSec() seconds (120 by default),
// not the whole file. The window used is not persisted: recording it needs a
// new BookFile field (and the matching BookFileCore/strip plumbing), which is
// deferred; until then every stored print is the 120 s default unless an
// operator changed fingerprint_length_sec.
func computeFingerprint(f database.BookFile, force bool) fingerprintResult {
	wf, err := fileFingerprintLengthFn(f.FilePath, fingerprintLengthSec())
	if err != nil && !errors.Is(err, fingerprint.ErrNotAvailable) {
		slog.Warn("fingerprint", "path", f.FilePath, "err", err)
		return failureTombstone("fpcalc_error", err.Error())
	}
	if err == nil {
		// fpcalc path. Clear any prior failure tombstone.
		seg0 := fingerprint.NormalizeForStorage(fingerprint.DeriveSeg0(wf.Raw))
		return fingerprintResult{outcome: fingerprintOutcomeFingerprinted, apply: func(u *database.BookFile) {
			u.AcoustIDFingerprint = wf.Raw
			u.AcoustIDFingerprintDurationSec = wf.DurationSec
			u.AcoustIDSeg0 = seg0
			clearFingerprintFailure(u)
			if force {
				u.AcoustIDSeg1 = ""
				u.AcoustIDSeg2 = ""
				u.AcoustIDSeg3 = ""
				u.AcoustIDSeg4 = ""
				u.AcoustIDSeg5 = ""
				u.AcoustIDSeg6 = ""
			}
			// Stamp only when THIS run wrote the raw print (the fpcalc
			// path); see the segment fallback below.
			stampFreshPrint(u)
		}}
	}
	// Segment fallback (ffmpeg available, fpcalc not installed).
	durSec, _ := f.DurationSec() // unknown passes 0, as before
	segs, serr := fileSegmentsFn(f.FilePath, durSec)
	if serr != nil {
		slog.Warn("fingerprint segments", "path", f.FilePath, "err", serr)
		return failureTombstone("ffmpeg_error", serr.Error())
	}
	var norm [7]string
	for i := range norm {
		norm[i] = fingerprint.NormalizeForStorage(segs[i])
	}
	// The fallback writes no raw print, so it does not stamp the version:
	// stamping would certify whatever legacy print the stored row holds. Its
	// segments stay unversioned (missing evidence for fuzzy matching) until
	// fpcalc is available.
	return fingerprintResult{outcome: fingerprintOutcomeFingerprinted, apply: func(u *database.BookFile) {
		u.AcoustIDSeg0, u.AcoustIDSeg1, u.AcoustIDSeg2, u.AcoustIDSeg3 = norm[0], norm[1], norm[2], norm[3]
		u.AcoustIDSeg4, u.AcoustIDSeg5, u.AcoustIDSeg6 = norm[4], norm[5], norm[6]
		clearFingerprintFailure(u)
	}}
}

// clearFingerprintFailure drops a row's failure tombstone.
func clearFingerprintFailure(u *database.BookFile) {
	u.FingerprintFailedAt = nil
	u.FingerprintFailureReason = nil
	u.FingerprintFailureDetail = nil
}

// saveFingerprint writes r onto f's row under the book's lock, from the row
// as it stands then (saveFileHeld). A row that is gone, or that now names
// another file than the one decoded, is fingerprintOutcomeGone: the result
// describes audio the row no longer points at. A failed print write is a
// failure; a failed tombstone write is logged and the outcome stays failed.
func saveFingerprint(ctx context.Context, lock bookLocker, store pluginStore, f database.BookFile, r fingerprintResult) fingerprintFileOutcome {
	if r.apply == nil {
		return r.outcome
	}
	saved, err := saveFileHeld(ctx, lock, store, f, func(u *database.BookFile) bool {
		if u.FilePath != f.FilePath {
			return false
		}
		r.apply(u)
		return true
	})
	switch {
	case err != nil && r.outcome == fingerprintOutcomeFailed:
		slog.Warn("fingerprint: mark failure", "id", f.ID, "err", err)
		return fingerprintOutcomeFailed
	case err != nil:
		slog.Warn("fingerprint update", "id", f.ID, "err", err)
		return fingerprintOutcomeFailed
	case !saved:
		return fingerprintOutcomeGone
	}
	return r.outcome
}

// stampFreshPrint marks a row whose print was just (re)computed: it carries
// the current encoding version, so fuzzy consumers stop treating it as
// legacy-era missing evidence, and its AcoustID online-lookup verdict is
// cleared, because that verdict was reached with the OLD print (a legacy
// print was not a valid AcoustID submission, so "looked up, no match" said
// nothing about the audio and must not bury the file from the next lookup).
func stampFreshPrint(f *database.BookFile) {
	now := time.Now()
	f.FingerprintedAt = &now
	f.AcoustIDFPVersion = fingerprint.PrintEncodingVersion
	f.AcoustIDOnlineLookedUpAt = nil
	f.AcoustIDOnlineRecordingID = ""
	f.AcoustIDOnlineScore = 0
}

// failureTombstone is a permanent failure tombstone for a row, so future
// fingerprint scans skip it (unless force=true). The tombstone survives
// service restarts — only a successful fingerprinting run clears it.
func failureTombstone(reason, detail string) fingerprintResult {
	now := time.Now()
	return fingerprintResult{outcome: fingerprintOutcomeFailed, apply: func(u *database.BookFile) {
		u.FingerprintFailedAt = &now
		u.FingerprintFailureReason = &reason
		u.FingerprintFailureDetail = &detail
	}}
}

// synthesizeBookSignatureForBook generates and persists the unified book
// signature for a single book from its files' chromaprint fingerprints.
//
// Uses SynthesizePartialBookSignature so books with partial file coverage
// (some files failed to fingerprint, some still missing whole-file fp) still
// produce a usable book sig with a coverage mask + percentage. The strict
// SynthesizeBookSignature was dropping ~71% of books in production because
// any one failing file caused the whole synthesis to bail.
//
// The whole of it runs under lock's hold on the book: the signature is built
// from the files read here, so a file rewritten between this read and the
// write below would leave a signature of audio the book no longer has. A book
// gone by the write is skipped.
func synthesizeBookSignatureForBook(ctx context.Context, lock bookLocker, store pluginStore, bookID string) error {
	release, err := lock.hold(ctx, bookID)
	if err != nil {
		return fmt.Errorf("lock book: %w", err)
	}
	defer release()
	files, err := store.GetBookFiles(bookID)
	if err != nil {
		return fmt.Errorf("get book files: %w", err)
	}

	var orderedFiles []fingerprint.FileWithSegments
	for _, f := range files {
		orderedFiles = append(orderedFiles, fingerprint.FileWithSegments{
			SortOrder: f.TrackNumber,
			Filename:  f.OriginalFilename,
			Segments: fingerprint.FileSegmentData{
				Seg0: f.AcoustIDSeg0,
				Seg1: f.AcoustIDSeg1,
				Seg2: f.AcoustIDSeg2,
				Seg3: f.AcoustIDSeg3,
				Seg4: f.AcoustIDSeg4,
				Seg5: f.AcoustIDSeg5,
				Seg6: f.AcoustIDSeg6,
			},
		})
	}
	fingerprint.SortFilesByOrder(orderedFiles)

	// Build per-file input including Missing flag + EstimatedLen so
	// partial synthesis can keep positional alignment.
	inputs := make([]fingerprint.FileSegmentInput, 0, len(orderedFiles))
	for i, sf := range orderedFiles {
		inp := fingerprint.FileSegmentInput{Segments: sf.Segments}
		// A file is "missing" for synthesis purposes when it has neither
		// the whole-file fp nor seg0.
		src := files[0]
		for _, ff := range files {
			if ff.OriginalFilename == sf.Filename && ff.TrackNumber == sf.SortOrder {
				src = ff
				break
			}
		}
		// A legacy-era row (print written before the 2026-09-19 decoder
		// fix) is missing too: its bytes/Seg0 are misdecoded, and a
		// signature built from them is not comparable with anything.
		if (len(src.AcoustIDFingerprint) == 0 && sf.Segments.Seg0 == "") || !src.HasCurrentPrint() {
			inp.Missing = true
			srcDur, _ := src.DurationSec() // unknown passes 0, as before
			inp.EstimatedLen = fingerprint.EstimateSegmentCount(
				srcDur, int(src.FileSize), src.BitrateKbps, 0,
			)
		}
		_ = i
		inputs = append(inputs, inp)
	}

	sig, mask, coverage, preLen, err := fingerprint.SynthesizePartialBookSignature(inputs)
	if err != nil {
		if err == fingerprint.ErrIncompleteFingerprint {
			// Nothing stored, nothing to clear: skip the write. Most books
			// without usable data never had a signature, and clearing them
			// all nightly would be tens of thousands of pointless writes.
			if b, gerr := store.GetBookByID(bookID); gerr != nil || b == nil ||
				(b.BookSigV1 == nil && b.BookSigBuiltAt == nil) {
				return nil
			}
			// No usable current-era data: delete any existing signature so a
			// legacy (misdecoded) or stale one does not outlive its inputs.
			// Setting the fields to nil would not do it — nil means "not
			// loaded" to the store and the old signature is preserved.
			if cerr := store.ClearBookSignature(bookID); cerr != nil {
				return fmt.Errorf("clear stale signature: %w", cerr)
			}
			return nil
		}
		return fmt.Errorf("synthesize signature: %w", err)
	}

	now := time.Now()
	// The synthesis above is the slow part and is done; ModifyBook re-reads
	// the row under its write lock and sets only the five signature columns,
	// so a column another worker or op committed meanwhile is not reverted
	// (audit A1#15).
	//
	// A nil row back means the book is gone: there is nothing to sign, and a
	// gone book is a skip, not a failure. So is a retired one: it is not a book
	// anything is compared against.
	_, _, err = database.ModifyLiveBook(store, bookID, func(book *database.Book) error {
		book.BookSigV1 = &sig
		book.BookSigSegments = &preLen
		book.BookSigBuiltAt = &now
		book.BookSigV1Mask = &mask
		book.BookSigCoveragePct = &coverage
		sigVersion := fingerprint.BookSignatureVersion
		book.BookSigVersion = &sigVersion
		return nil
	})
	if err != nil {
		return fmt.Errorf("update book: %w", err)
	}
	return nil
}

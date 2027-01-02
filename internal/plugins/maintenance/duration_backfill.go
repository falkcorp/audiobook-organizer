// file: internal/plugins/maintenance/duration_backfill.go
// guid: 9c2f7a14-6d83-4e51-b0a9-2f5c8e1d4b67

// Package maintenance — op maintenance.duration-reextract.
//
// PR #1555 fixed internal/mediainfo to read the TRUE audio-stream duration via
// ffprobe instead of the old fileSize÷assumed-bitrate estimate. The old estimator
// assumed 128 kbps for m4b/m4a, so those durations were routinely ~2× too short.
// Every Book row imported before that fix still carries the wrong duration, which
// poisons dedup duration-matching (checkDurationMatch) and metadata scoring.
//
// This op re-derives the real duration and corrects durations when the new value
// differs meaningfully from the stored one (see "Source priority (v3)" below for
// where the real value comes from). It NEVER overwrites a stored value with an
// ffprobe-fallback ESTIMATE (DurationEstimated==true) and skips books with any
// unreadable segment. Dry-run by default: previews counts; set dryRun=false to
// apply.
//
// Scope (v2): handles BOTH book layouts.
//   - Multi-file books (audio across BookFiles; Book.FilePath may be a directory):
//     re-extract EVERY segment, correct each BookFile.Duration that drifted, and
//     sum the corrected segments into Book.Duration. The drifted segments of one
//     book are written in ONE UpdateBookFiles call: each row is written by ID
//     with UpdateBookFile's semantics (AcoustID fingerprint preserved, PR #1552;
//     memdb refreshed, PR #1560), and the book aggregates are recomputed ONCE
//     after the rows, not once per row. Per-row UpdateBookFile recomputed the
//     book after every segment, re-reading all of its rows each time; a
//     1,494-file book took ~25 minutes that way on 2026-09-19 and the stuck-op
//     watchdog killed the run.
//   - Virtual single-file books (no BookFile rows): probe Book.FilePath and write
//     Book.Duration directly.
// A book is corrected only when ALL present segments yield a real (non-estimated)
// duration — a single missing/unreadable/estimated segment makes the total
// untrustworthy, so the whole book is skipped (counted) rather than half-written.
// Book.Duration is what dedup's checkDurationMatch consumes.
//
// Source priority (v3): fingerprinting already measured and stored the real
// decode duration in BookFile.AcoustIDFingerprintDurationSec for ~275K files. v3
// reads that stored value FIRST and treats it as authoritative — no stat, no
// ffprobe — so the fingerprinted majority of the backlog is a fast pure-DB pass.
// ffprobe is the fallback only for never-fingerprinted segments (and virtual
// single-file books, which have no BookFile row to carry the value). The summary
// reports from-fingerprint vs from-ffprobe so a dry-run reveals the fast/slow
// split. The FingerprintFailedAt tombstone does NOT gate the ffprobe fallback:
// ffprobe can still read a container header even when full-decode fingerprinting
// failed, and the worst case is simply skipping the book.
//
// Parallelism (v4): the Workers param controls how many books are processed
// concurrently (default 4, max 16). The fp-fast path is pure-DB and near-instant;
// the ffprobe path shells out per file and is the real bottleneck. Parallelising
// over books means up to Workers ffprobe subprocesses run at once, cutting wall
// clock for the ffprobe tail proportionally. All DB writes happen on a single
// collector goroutine — no locking required on counters or PebbleDB writes.
// The pool itself is a seam (durationBackfillEnv.Pool): HEAD's shell runs the
// goroutines, the native shell runs the books as the items of a tasks loop
// declared Fixed(Workers); the collector is the same single goroutine in both.
//
// Liveness and cancellation: the collector reports progress at most every ~15s
// between books, and INSIDE a book's segment writes it stamps the watchdog's
// liveness clock after every row (taskkit.TouchLiveness) and reports a
// "segment i/n" progress line on the same ~15s cadence, so one very large book
// is not mistaken for a stuck op. ctx is checked before every book and between
// segment writes; on cancellation the op stops (each row already written is a
// complete write and its book's aggregates are recomputed) and returns
// ctx.Err(). Workers select on ctx for their result send, so a collector that
// stops early does not leave them blocked forever.
//
// Idempotent: a re-run finds already-corrected rows within tolerance and skips
// them.
//
// Row grain (mode "unknownRows", duration_backfill_unknown_rows.go): every mode
// above works per BOOK and so misses the rows nobody measured in a book the
// modes skip (copies, books ABS does not list). unknownRows walks the book_file
// rows themselves: a DB-only pass (sibling borrow, fingerprint promotion), then
// a concurrent ffprobe pass over what is left.

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"log/slog"
	"math"
	"os"
	"runtime/debug"
	"strings"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audioutil"
	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookpage"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskmanage"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/tasks"
)

type durationReextractParams struct {
	// DryRun defaults to TRUE when absent. dry_run (snake_case) is accepted as
	// an alias; sending both with different values is an error, never a guess.
	//
	// The alias is not tidiness. This op tagged its flag `dryRun` ONLY, while
	// the ops beside it in this package tag theirs `dry_run` — and encoding/json
	// discards a field it does not recognise without a word. So an operator who
	// reached for the spelling every neighbouring op uses got the struct default
	// instead: a run started as an APPLY previewed and wrote nothing. Measured
	// in prod on 2026-09-20.
	//
	// The summary is not at fault and does distinguish the modes ("corrected N"
	// vs "would correct"). That is exactly what made the drop hard to spot from
	// the outside: the line was a truthful dry-run summary for a run the caller
	// believed was applying, so it looked like a completed repair unless you
	// read the verb or re-read a row it named.
	//
	// maintenance.author-path-link and maintenance.author-id-repair already
	// solve this exactly this way; this op is the outlier that did not.
	DryRun      *bool `json:"dryRun,omitempty"`
	DryRunSnake *bool `json:"dry_run,omitempty"`
	// Limit caps the number of books examined in one run (0 = no cap). Useful for
	// a bounded first pass over a large library. With mode "unknownRows" it
	// counts ROWS instead: the rows that would be acted on (borrowed, promoted or
	// probed). Rows settled without action (unreadable, no path, excluded from
	// scanning) are always reported and never spend it.
	Limit int `json:"limit"`
	// Workers sets the number of concurrent book-processing goroutines (default 4,
	// clamped 1–16). More workers = more concurrent ffprobe subprocesses, which
	// cuts wall-clock time for the non-fingerprinted tail proportionally.
	Workers int `json:"workers"`
	// SkipAgeDays skips books whose DurationVerifiedAt is more recent than this
	// many days (default 90). Set to 0 to disable age-based skipping. Has no
	// effect when Force is true.
	SkipAgeDays int `json:"skipAgeDays"`
	// Force ignores DurationVerifiedAt entirely and re-examines every book.
	Force bool `json:"force"`
	// Remeasure reads every named book's files again even when a length is
	// already stored. The other book-grain runs trust a stored length of a
	// non-iTunes row, so a length that an older build read wrong (only the first
	// part of a joined MP3, an overflowed M4B header) is never looked at again.
	// Needs BookIDs or OnlyDisagreeing: over the whole library it would be a
	// header read per file.
	// Ignores DurationVerifiedAt, as Force does, and corrects any length more
	// than durationAbsToleranceS off, without the 2% floor.
	Remeasure bool `json:"remeasure,omitempty"`
	// OnlyDisagreeing examines only the books whose stored length differs from
	// the sum of their file records by more than durationAbsToleranceS. One of
	// the two is wrong and only the files can say which, so it needs Remeasure
	// (#6149). A dry run with it lists them.
	OnlyDisagreeing bool `json:"onlyDisagreeing,omitempty"`
	// OnlyMissingDuration, if true, skips books whose Duration is already known
	// and positive (Book.Duration != nil && *Book.Duration > 0). Use this to
	// scope a run to the Duration=0/nil residual (DEDUP-4) instead of
	// re-checking the whole library. Default false (preserves existing
	// whole-library behavior for all current callers/schedules).
	OnlyMissingDuration bool `json:"onlyMissingDuration"`
	// BookIDs, when non-empty, limits the run to exactly these books (read by
	// ID, no library walk) — the one-off repair of a single book that reads 0
	// in ABS. Accepted as book_ids too.
	BookIDs []string `json:"bookIds,omitempty"`
	// ZeroRowsOnly is the narrow repair for books that read "0" in ABS: only
	// books ABS lists (database.ABSLibraryFilter) are examined, and only file rows
	// whose stored Duration is <= 0 are written.
	//
	// Only a book's COUNTED rows are filled (database.SplitOwnFolderFiles):
	// every row except the copies (database.IsBookFileCopy) — `_copyN` twins
	// and same-content rows in the book's own folder, another folder, or two
	// other folders — which are reported as copies and left untouched. Those
	// are exactly the rows the ABS duration and RecomputeBookAggregates sum
	// (database.OwnFolderFiles), so no fill can add a copy's runtime twice.
	// Out-of-folder rows that are NOT copies (a merge's moved rows) are real
	// content and are filled. A book with rows outside its own folder and no
	// present own-folder row is skipped (no-own-folder): Book.FilePath may be
	// the stale one, and a fill is a write. A book whose counted rows lie in
	// the frozen iTunes tree is never written.
	ZeroRowsOnly      bool     `json:"zeroRowsOnly"`
	ZeroRowsOnlySnake bool     `json:"zero_rows_only"`
	BookIDsSnake      []string `json:"book_ids,omitempty"`
	// Mode selects the row-grain mode. "" is the book-grain behaviour above;
	// durationModeUnknownRows ("unknownRows") walks book_file rows instead of
	// books: see duration_backfill_unknown_rows.go. Any other value is an error,
	// never a fall back to the book-grain run (encoding/json would accept a
	// misspelt value without a word, and the book-grain run WRITES).
	Mode string `json:"mode,omitempty"`
	// FileIDs narrows an unknownRows run to exactly these book_file rows
	// (intersected with BookIDs when both are given). Accepted as file_ids too.
	// Valid only with Mode "unknownRows": without it the key would be silently
	// ignored and the run would become a whole-library book-grain run.
	FileIDs      []string `json:"fileIds,omitempty"`
	FileIDsSnake []string `json:"file_ids,omitempty"`
}

// durationChangeThresholds: a book is corrected only when the freshly extracted
// real duration differs from the stored value by more than BOTH a relative and an
// absolute floor, so we never churn rows over sub-second rounding noise.
const (
	durationRelTolerance  = 0.02 // 2%
	durationAbsToleranceS = 5    // seconds
)

// durationDiffMeaningful reports whether newDur differs from oldDur by enough to
// warrant a write: >2% AND >5s. Both floors must be exceeded.
func durationDiffMeaningful(oldDur, newDur int) bool {
	if oldDur <= 0 {
		return newDur > 0 // no usable stored value — any real value is an improvement
	}
	delta := int(math.Abs(float64(newDur - oldDur)))
	if delta <= durationAbsToleranceS {
		return false
	}
	rel := float64(delta) / float64(oldDur)
	return rel > durationRelTolerance
}

// worthWriting is durationDiffMeaningful for the run's mode. A remeasure run
// names its books because their stored lengths are known to be wrong, so only
// the absolute floor applies: 1.5% of a 15-hour book is 13 minutes, which the
// relative floor would leave uncorrected.
func (o durationBookOpts) worthWriting(oldDur, newDur int) bool {
	if o.remeasure && oldDur > 0 {
		return math.Abs(float64(newDur-oldDur)) > durationAbsToleranceS
	}
	return durationDiffMeaningful(oldDur, newDur)
}

// extractTimeout is the per-file wall-clock cap for mediainfo.Extract. The call
// chain (os.Open → tag.ReadFrom → ffprobe) contains several blocking syscalls
// that do not respect Go context cancellation and can hang indefinitely on a
// slow or unresponsive filesystem. The goroutine is intentionally leaked on
// timeout — it will unblock whenever the kernel recovers the I/O.
const extractTimeout = 30 * time.Second

// extractWithTimeout runs mediainfo.Extract in a goroutine and returns an error
// if it does not complete within extractTimeout. It also respects ctx so the op
// can be cancelled between files.
func extractWithTimeout(ctx context.Context, filePath string) (*mediainfo.MediaInfo, error) {
	info, err := library.Call(ctx, extractTimeout, func() (*mediainfo.MediaInfo, error) {
		return mediainfo.Extract(filePath)
	})
	if errors.Is(err, library.ErrTimeout) {
		return nil, fmt.Errorf("extract: %w", err)
	}
	return info, err
}

// durationProbe is the header read of the book grain's per-file probes
// (extractWithTimeout). A var so a test can drive a probe that outlasts its
// book's bound; production never writes it.
var durationProbe = extractWithTimeout

// countMP3 counts the frames of an MP3 whose length header is not about the
// file. A var so a test needs no such file; production never writes it.
var countMP3 = audioutil.MiscountedMP3Duration

// durLog is the project logger for per-file read failures. Per-file detail
// goes here rather than into the operation log, which carries the counts.
var durLog = logger.New("maintenance")

// noteSegmentProbeFailure appends to failed a copy of segment f carrying one more
// failed duration attempt, when err is a failure of the present file (a file
// failure or a timeout) and f has no known duration. Everything that says
// nothing about the file (ffprobe not installed, file absent, a cancelled run)
// and every row that already has a duration is left out: there is nothing to
// record. The classification is bookfileaudio.ClassifyProbeError, the one every
// duration writer shares.
func noteSegmentProbeFailure(failed []database.BookFile, f database.BookFile, err error) []database.BookFile {
	if _, known := f.DurationSec(); known {
		return failed
	}
	kind, msg := bookfileaudio.ClassifyProbeError(err)
	if !kind.CountsAsAttempt() {
		return failed
	}
	nf := f
	nf.RecordDurationProbeFailure(msg)
	return append(failed, nf)
}

// segmentFailureWriter is the store surface recordSegmentProbeFailures needs.
// ModifyBookFileDeferAggregates is not on database.Store (TestStoreFlattenedWidth
// lets Store only narrow), so the run resolves it with database.AsCapability, as
// backfill-file-hashes does (hbDeferredStore).
type segmentFailureWriter interface {
	ModifyBookFileDeferAggregates(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
}

// unknownRowsWriter is what the unknownRows run writes with: the deferred row
// write, and ModifyBookFileReportingRecompute (ModifyBookFile, which recomputes
// the book's aggregates inside the write, but returning the recompute's error
// instead of logging it) for the row that finishes a book, so the last row and
// its recompute are one write whose outcome the run can read.
type unknownRowsWriter interface {
	segmentFailureWriter
	ModifyBookFileReportingRecompute(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)
}

// recordSegmentProbeFailures writes the failed attempts collected for one book.
// Each row is read fresh under its write lock and the attempt is added to the
// STORED count, so a row that failed on an earlier run accumulates toward the
// ceiling instead of restarting at one. A row is left alone when it is no longer
// the row that was probed: it has meanwhile been measured, moved to another
// path, rewritten with other bytes (a failure of the old file says nothing about
// the new one), or marked missing.
//
// The writes defer the aggregate recompute and run none of their own. A failure
// record changes nothing an aggregate reads (no Duration, size or count moves),
// and the per-row memdb upsert the deferred write still does is what keeps the
// read path current; the book's one recompute comes from UpdateBookFiles for the
// segments that were measured. (Going through ModifyBookFile instead recomputed
// the whole book per row: a book of 1,494 segments on a stalled mount recomputes
// 1,494 times over 1,494 rows each, the 2026-09-19 incident.) Liveness is
// stamped per row and ctx is checked between rows, as the UpdateBookFiles path
// does. Returns how many rows were written and how many writes failed.
func recordSegmentProbeFailures(ctx context.Context, store segmentFailureWriter, reporter taskkit.Reporter,
	failed []database.BookFile) (written, errs int, firstErr error) {
	for i := range failed {
		if err := ctx.Err(); err != nil {
			return written, errs, err
		}
		f := failed[i]
		lastErr := f.Scan.DurationOK.LastError
		// A skipped callback returns the row as read with a nil error, so
		// whether a write happened is the callback's to say. The callback may
		// run more than once for one row (a retried read-modify-write), so each
		// run starts from "not written" rather than inheriting an earlier run's
		// verdict.
		wrote := false
		_, err := store.ModifyBookFileDeferAggregates(f.BookID, f.ID, func(cur *database.BookFile) error {
			wrote = false
			if cur.Duration != nil || cur.Missing || cur.FilePath != f.FilePath || cur.FileHash != f.FileHash {
				return database.ErrSkipBookFileWrite
			}
			cur.RecordDurationProbeFailure(lastErr)
			wrote = true
			return nil
		})
		taskkit.TouchLiveness(reporter)
		switch {
		case err != nil:
			errs++
			if firstErr == nil {
				firstErr = err
			}
		case wrote:
			written++
		}
	}
	return written, errs, firstErr
}

// readWarnLimit is how many per-file read-error warnings one run logs. A
// failing disk can make every remaining file unreadable; past this the
// counts in the summary line carry the rest, and one line says how many
// warnings were suppressed.
const readWarnLimit = 20

// readWarnLimiter caps per-file read-error warnings for one run. It is
// shared by every worker goroutine, hence atomic.
type readWarnLimiter struct{ n atomic.Int64 }

// allow reports whether this warning should be logged, and counts it.
func (l *readWarnLimiter) allow() bool {
	return l == nil || l.n.Add(1) <= readWarnLimit
}

// suppressed is how many warnings allow() refused.
func (l *readWarnLimiter) suppressed() int64 {
	if l == nil {
		return 0
	}
	return max(0, l.n.Load()-readWarnLimit)
}

// recordReadFailure classifies one unreadable file into res — missing on
// disk (fs.ErrNotExist) or any other read error — keeps the first path of
// each kind as the example, and logs it: missing files at debug (on a
// library with many stale rows they are the common case and would drown the
// log), every other failure at warn, capped per run by warns.
func recordReadFailure(res *bookProcessResult, path string, mErr error, warns *readWarnLimiter) {
	if mErr != nil && errors.Is(mErr, fs.ErrNotExist) {
		res.missingOnDisk++
		if res.missingExample == "" {
			res.missingExample = path
		}
		durLog.Debug("duration-backfill: book %s: file missing on disk: %s",
			logger.SanitizeLogValue(res.book.ID), logger.SanitizeLogValue(path))
		return
	}
	reason := "no duration in probe result"
	if mErr != nil {
		reason = mErr.Error()
	}
	res.readErrs++
	if res.readErrExample == "" {
		res.readErrExample = path
	}
	if !warns.allow() {
		return
	}
	durLog.Warn("duration-backfill: book %s: cannot read %s: %s",
		logger.SanitizeLogValue(res.book.ID), logger.SanitizeLogValue(path), logger.SanitizeLogValue(reason))
}

// durationBackfillOpID is the Backfill book durations op's id: its definition,
// its concurrency key, its dry-run resolution and every caller that offers to
// start it (the folder-books holds' "Probe these files" action) name it through
// this one constant, so a rename cannot leave an action pointing at nothing.
const durationBackfillOpID = "maintenance.duration-backfill"

// bookProcessResult holds the outcome of processing one book. Returned by
// processBookForReextractMode and consumed by the collector goroutine, which
// owns all counter mutations and DB writes.
type bookProcessResult struct {
	// noOwnFolder: zero-rows mode, some rows lie outside the book's own
	// folder and none of the rows is a present row in it, so Book.FilePath
	// may be stale; skipped rather than risk filling on a wrong basis.
	noOwnFolder bool
	// itunes: zero-rows mode, a counted row lies in the frozen iTunes tree
	// (books/itunes/**); the book is never written.
	itunes bool
	// copies: zero-rows mode, rows that are copies of a counted row
	// (database.IsBookFileCopy), in or out of the own folder; excluded from
	// the fill, as they are from every sum.
	copies     int
	book       database.Book
	segs       []database.BookFile // may be nil for virtual single-file books
	newDur     int
	changedBFs []database.BookFile
	// countedBFs holds the ids of changedBFs rows whose length was counted frame
	// by frame because the file's own header is wrong. The fingerprint's length
	// came from that header, so it is corrected with the row's.
	countedBFs map[string]bool
	// failedBFs are the segments whose probe failed on a present file (a file
	// failure or timeout, see bookfileaudio.ClassifyProbeError), each a copy
	// carrying the recorded Scan.DurationOK attempt. They are written whether or
	// not the book is eligible: a book whose only segment is unreadable is
	// ineligible, and its failure is exactly what has to be recorded. A segment
	// that is absent or whose tool is missing is not here (nothing to record),
	// nor is one that already has a known duration.
	failedBFs     []database.BookFile
	eligible      bool
	usedFfprobe   bool
	usedStoredDur bool // used stored segment Duration instead of ffprobe (non-iTunes fast path)
	wouldChange   bool
	roughDouble   bool
	// missingOnDisk counts segments whose file is not there at all (the read
	// failed with fs.ErrNotExist): a stale row, fixed by a repoint, not by a
	// retry. readErrs counts every OTHER unreadable segment (permission, I/O,
	// timeout, a probe that returned no duration) — the ones worth a look.
	// They were one "read-errors" number, which made a library full of stale
	// rows indistinguishable from a failing disk. Each carries the first path
	// seen so the summary line can name one.
	missingOnDisk  int
	missingExample string
	readErrs       int
	readErrExample string
	// estimated counts segments whose probe returned only an estimated
	// duration. It was a per-book bool summed into "estimated-segments",
	// so the number counted books, not segments.
	estimated int
	noPath    bool
	// unresolved counts segments whose duration could not be established
	// (absent path, unreadable file, estimate-only probe). A book with any
	// unresolved segment has an INCOMPLETE total, so its Book.Duration is not
	// written and DurationVerifiedAt is not stamped — but the segments that DID
	// resolve are still written, because a per-file duration is correct on its
	// own regardless of its siblings.
	unresolved int
	// msFixed counts segments whose stored Duration was millisecond-valued and
	// was corrected by dividing by 1000 (the legacy iTunes import bug).
	msFixed int
	// staleTwins counts rows whose file is missing on disk while a present
	// row of the same book carries the same duration (within 1 s): the stale
	// row of a file organize moved or renamed. Left out of the total.
	staleTwins int
	// itunesTwins counts present rows in the frozen iTunes tree whose
	// duration matches (within 1 s) a present row outside it: the same audio
	// imported twice. Counted once.
	itunesTwins int
	// sameLengthCopies counts present rows left out because every counted
	// row of the book has one duration of at least wholeBookCopyMinSec: the
	// same whole-book file kept under two names (Ashes Fall, Hunter's Oath on
	// prod, 2026-12-07). Counted once.
	sameLengthCopies int
	// fingerprintDisagrees counts rows a remeasure run left alone because the
	// measured length is not the one the row's fingerprint was made over.
	fingerprintDisagrees int
	recentlyVerified     bool // skipped because DurationVerifiedAt is within skipBefore threshold
	example              string
}

// durationBookOpts is how one book is examined: the run's skip threshold and
// which of its rows are read or written.
type durationBookOpts struct {
	skipBefore time.Time
	zeroRows   bool
	// remeasure probes every present row, stored length or not.
	remeasure bool
	// onlyDisagreeing leaves out a book whose length is its records' sum.
	onlyDisagreeing bool
}

// lengthsDisagree reports whether book's stored length and the sum of its
// counted file rows are both known and differ.
func lengthsDisagree(book *database.Book, counted []database.BookFile) bool {
	sum, ok := database.ComputeBookRuntime(nil, counted).StoredAggregateSec()
	return ok && book.Duration != nil && *book.Duration > 0 &&
		math.Abs(float64(*book.Duration-sum)) > durationAbsToleranceS
}

// processBookForReextractOpts evaluates one book: computes the real duration
// from stored fingerprint values (fast) or ffprobe (slow), and returns what
// should be written. It never writes to the store. skipBefore is the age
// threshold: books verified after skipBefore are returned with
// recentlyVerified=true.
//
// zeroRows is the ZeroRowsOnly scope: only rows stored as <= 0 become
// writes, the total alone never does, and a book is filled in its counted
// rows only: copies are left alone (see durationReextractParams.ZeroRowsOnly).
//
// warns caps per-file read-error warnings across the run; one limiter is
// shared by every worker.
func processBookForReextractOpts(
	ctx context.Context,
	store bookFileLister,
	book database.Book,
	opts durationBookOpts,
	warns *readWarnLimiter,
) bookProcessResult {
	skipBefore, zeroRows := opts.skipBefore, opts.zeroRows
	res := bookProcessResult{book: book}
	if !skipBefore.IsZero() && book.DurationVerifiedAt != nil && book.DurationVerifiedAt.After(skipBefore) {
		res.recentlyVerified = true
		return res
	}

	segs, _ := store.GetBookFiles(book.ID)
	res.segs = segs
	if zeroRows {
		// The same split the ABS mapper and RecomputeBookAggregates use, so
		// the rows filled here are exactly the rows that are summed.
		split := database.SplitOwnFolderFiles(&book, segs)
		if split.HasOutside() && !split.HasOwnBasis() {
			res.noOwnFolder = true
			return res
		}
		counted := split.Counted(segs)
		hasZero := false
		for i := range counted {
			if pathutil.UnderFrozenITunesTree(counted[i].FilePath) {
				// books/itunes/** is hands-off: never write its rows, and
				// never leave the book half-filled around them.
				res.itunes = true
				return res
			}
			_, countedKnown := counted[i].DurationSec()
			hasZero = hasZero || !countedKnown
		}
		if !hasZero {
			return res // nothing counted is stored as 0: out of scope
		}
		res.copies = len(split.Copies)
		segs = counted
		res.segs = segs
	} else if split := database.SplitOwnFolderFiles(&book, segs); len(split.Copies) > 0 || len(split.Slots) > 0 {
		// Every mode measures only the counted rows. With the copies in, the
		// total here was the inflated sum: the book read as "would change"
		// on every run against the counted total RecomputeBookAggregates
		// then stores, and a copy's unreadable file withheld a correct
		// total. Copies are never summed, so they are not filled either. The
		// rows of a version slot (.versions/<id>/, a trashed or alternate
		// version's files) are not counted by the sums either, so they are not
		// measured here: split.Counted drops them with the copies.
		res.copies = len(split.Copies)
		segs = split.Counted(segs)
		res.segs = segs
	}
	if opts.onlyDisagreeing && !lengthsDisagree(&book, segs) {
		return res
	}

	var (
		missingRows []missingSeg
		presentRows []presentSeg
	)
	var (
		newDur      int
		changedBFs  []database.BookFile
		failedBFs   []database.BookFile
		skip        bool
		usedFfprobe bool
	)

	if len(segs) > 0 {
		for si := range segs {
			// A book whose context ended (its own bound on the native pool, or the
			// run) is not probed any further: mediainfo.Extract cannot be
			// cancelled, so every remaining call would start a subprocess nobody
			// waits for, and its DeadlineExceeded would be recorded as a timeout
			// strike on a file that was never read. process discards the result.
			if ctx.Err() != nil {
				return res
			}
			f := segs[si]
			// An empty path used to `continue`, which contributed 0 to the total
			// and left the book looking fully resolved: the book was then written
			// SHORT by exactly that segment and stamped verified, so the next run
			// skipped it for SkipAgeDays. Silently wrong beats loudly wrong only
			// if nobody reads the number. It is an unresolved segment.
			if f.FilePath == "" {
				res.unresolved++
				continue
			}
			var segDur int
			counted := false   // see bookProcessResult.countedBFs
			size := f.FileSize // what segDur is judged against
			fSec, fKnown := f.DurationSec()
			// A row whose file is gone is never summed from its stored or
			// fingerprint value: on prod (2026-12-07) 10 of 11 sampled "~2x"
			// corrections were a stale row of a moved or renamed file summed
			// beside the present file. Its last known duration is kept only to
			// recognise that twin below; without a present twin it is an
			// unresolved segment like any unreadable one.
			if durationFileMissing(f.FilePath) {
				d := 0
				switch {
				case f.AcoustIDFingerprintDurationSec > 0:
					d = int(math.Round(f.AcoustIDFingerprintDurationSec))
				case fKnown:
					d = fSec
				}
				missingRows = append(missingRows, missingSeg{path: f.FilePath, dur: d})
				continue
			}
			switch {
			case !opts.remeasure && f.AcoustIDFingerprintDurationSec > 0:
				segDur = int(math.Round(f.AcoustIDFingerprintDurationSec))
			case !opts.remeasure && f.ITunesPersistentID == "" && book.ITunesPersistentID == nil && fKnown:
				// Stored-duration fast path: non-iTunes segment with a known Duration.
				// The iTunes-ms bug (durations stored as milliseconds instead of seconds)
				// only affects iTunes-imported segments; organized-library files have
				// durations measured by the scanner and can be trusted without ffprobe.
				segDur = fSec
				res.usedStoredDur = true
			case f.DurationState() == database.DurationUnreadable &&
				!database.IsDurationTimeoutError(f.Scan.DurationOK.LastError):
				// At the attempt ceiling: probing it again would only add attempts
				// past the ceiling (and a stalled mount's worth of wall clock). It
				// stays unreadable until an explicit ResetDuration. A ceiling
				// reached through TIMEOUTS is not settled (a slow disk is not a
				// bad file) and falls through to be probed again. Unresolved, so
				// the book's total is withheld exactly as for any unmeasured
				// segment; it is not a new read failure, so nothing is recorded.
				res.unresolved++
				continue
			default:
				usedFfprobe = true
				info, mErr := durationProbe(ctx, f.FilePath)
				switch {
				case mErr != nil || info == nil || info.Duration <= 0:
					// One unreadable segment used to abandon the WHOLE book with no
					// duration written at all. With ~41.8% of book_file rows pointing
					// at paths that no longer exist, that meant a single stale row
					// denied a duration to every other file in the book — which is
					// why books with one good file and one phantom row read "0m".
					// Record it and keep going: the readable segments still get their
					// own correct durations, and the incomplete total is withheld.
					recordReadFailure(&res, f.FilePath, mErr, warns)
					failedBFs = noteSegmentProbeFailure(failedBFs, f, bookfileaudio.ProbeError(info, mErr))
					res.unresolved++
					continue
				case info.DurationEstimated:
					res.estimated++
					failedBFs = noteSegmentProbeFailure(failedBFs, f, bookfileaudio.ProbeError(info, nil))
					res.unresolved++
					continue
				}
				segDur = info.Duration
				// The length was just read from the file, so it is judged
				// against the file's own size: a row that stores another
				// file's size (497 KB for a 179 MB book) made a right length
				// look like milliseconds, and the book lost 99.9% of it.
				if st, statErr := os.Stat(f.FilePath); statErr == nil {
					size = st.Size()
				}
				fp := int(math.Round(f.AcoustIDFingerprintDurationSec))
				disagrees := opts.remeasure && fp > 0 && durationDiffMeaningful(fp, segDur)
				if disagrees {
					// Unless segDur is a frame count: then the header is wrong, and
					// fpcalc only repeated it.
					secs, miscounted, cErr := countMP3(ctx, f.FilePath)
					counted = miscounted && cErr == nil && !durationDiffMeaningful(int(math.Round(secs)), segDur)
				}
				if disagrees && !counted {
					// Every other run takes the fingerprint's length first, so the
					// measured one would be written back to it on the next run, and
					// a print made over another length may not cover the file. Not
					// settled here: the row is left alone and named.
					durLog.Warn("duration-backfill: remeasure: row %s of book %s measures %ds but its fingerprint says %ds; left alone",
						logger.SanitizeLogValue(f.ID), logger.SanitizeLogValue(book.ID), segDur, fp)
					res.fingerprintDisagrees++
					res.unresolved++
					continue
				}
			}
			// Millisecond correction, folded in from the former
			// maintenance.duration-backfill / maintenance.purge-millisecond-durations
			// ops: a stored value is only treated as milliseconds when reading it as
			// seconds implies an impossible file bitrate, so a genuine duration is
			// never touched. Applied to whatever source produced segDur, because an
			// ms-valued row can reach this point through the stored-duration fast
			// path as easily as through the iTunes importer.
			if durationLooksLikeMillis(size, segDur) {
				segDur /= 1000
				res.msFixed++
			}
			if segDur <= 0 {
				res.unresolved++
				continue
			}
			newDur += segDur
			presentRows = append(presentRows, presentSeg{dur: segDur, itunes: pathutil.UnderFrozenITunesTree(f.FilePath)})
			if (opts.worthWriting(fSec, segDur) || counted) && (!zeroRows || !fKnown) {
				nf := f
				// segDur > 0 here (the guard above continues otherwise), so the
				// measured-duration setter cannot reject it.
				if err := nf.SetMeasuredDuration(segDur); err == nil {
					changedBFs = append(changedBFs, nf)
					if counted {
						if res.countedBFs == nil {
							res.countedBFs = map[string]bool{}
						}
						res.countedBFs[nf.ID] = true
					}
				}
			}
		}
		newDur -= collapseDurationTwins(&res, missingRows, presentRows, warns)
	} else {
		usedFfprobe = true
		if book.FilePath == "" {
			res.noPath = true
			return res
		}
		if ctx.Err() != nil {
			return res // the book's bound or the run ended: see process
		}
		info, mErr := durationProbe(ctx, book.FilePath)
		if mErr != nil || info == nil || info.Duration <= 0 {
			recordReadFailure(&res, book.FilePath, mErr, warns)
			return res
		}
		if info.DurationEstimated {
			res.estimated++
			return res
		}
		newDur = info.Duration
	}

	res.failedBFs = failedBFs

	// A book with unresolved segments still yields correct PER-FILE durations
	// for the segments that resolved, so it stays eligible — but its total is
	// short by the unresolved ones, so the caller must not write Book.Duration
	// or stamp DurationVerifiedAt for it. Only a book with nothing left to
	// resolve, and a positive total, is complete.
	if skip || newDur <= 0 {
		// Nothing usable at all: if some segments were unresolved that is the
		// reason, and the missing/read-error/estimated counts say which.
		return res
	}

	res.eligible = true
	res.usedFfprobe = usedFfprobe
	res.newDur = newDur
	res.changedBFs = changedBFs

	oldDur := 0
	if book.Duration != nil {
		oldDur = *book.Duration
	}
	if zeroRows && len(changedBFs) == 0 {
		return res // the total alone is never written in zero-rows mode
	}
	if !opts.worthWriting(oldDur, newDur) && len(changedBFs) == 0 {
		return res // already correct
	}
	res.wouldChange = true
	if oldDur > 0 {
		ratio := float64(newDur) / float64(oldDur)
		if ratio >= 1.8 && ratio <= 2.2 {
			res.roughDouble = true
		}
	}
	// Name the unresolved count in the example. "36229s->1713s (36 seg)" reads
	// as a measured correction when it can equally mean 35 of 36 segments were
	// unreadable; the totals are not comparable in that case and the new one is
	// withheld. "(36 seg, 35 unresolved -> total withheld)" says which it is.
	if res.unresolved > 0 {
		res.example = fmt.Sprintf("%s %ds→%ds (%d seg, %d unresolved → total withheld)",
			book.ID, oldDur, newDur, len(segs), res.unresolved)
	} else {
		res.example = fmt.Sprintf("%s %ds→%ds (%d seg)", book.ID, oldDur, newDur, len(segs))
	}
	if res.copies > 0 {
		res.example += fmt.Sprintf(" +%d copies untouched", res.copies)
	}
	return res
}

// validateRemeasureParams refuses a remeasure run that names no books, or that
// is combined with a scope it would contradict.
func validateRemeasureParams(p durationReextractParams, zeroRows bool) error {
	switch {
	case !p.Remeasure && p.OnlyDisagreeing:
		return errors.New("invalid params: onlyDisagreeing needs remeasure: only the files can say which of the two lengths is right")
	case !p.Remeasure:
		return nil
	case len(p.BookIDs)+len(p.BookIDsSnake) == 0 && !p.OnlyDisagreeing:
		return errors.New("invalid params: remeasure needs bookIds or onlyDisagreeing: it reads every chosen book's files again")
	case zeroRows || p.OnlyMissingDuration:
		return errors.New("invalid params: remeasure re-reads known lengths; zeroRowsOnly and onlyMissingDuration skip them. Send one")
	case p.Mode != "" || len(p.FileIDs)+len(p.FileIDsSnake) > 0:
		return fmt.Errorf("invalid params: remeasure is a book-grain flag; it has no effect with mode=%q", durationModeUnknownRows)
	}
	return nil
}

// durationFileMissing reports whether a row's file is absent on disk. A var
// so tests whose rows name no real file can treat them as present.
var durationFileMissing = func(path string) bool {
	_, err := os.Stat(path)
	return errors.Is(err, fs.ErrNotExist)
}

// durationTwinTolerance is how far apart (seconds) two rows' durations may be
// and still be the same audio. Measured twins on prod differ by 0 or 1 s.
const durationTwinTolerance = 1

type missingSeg struct {
	path string
	dur  int
}

type presentSeg struct {
	dur    int
	itunes bool
}

func durationsTwin(a, b int) bool {
	d := a - b
	if d < 0 {
		d = -d
	}
	return a > 0 && b > 0 && d <= durationTwinTolerance
}

// collapseDurationTwins applies the two twin rules to one book's rows and
// returns the seconds to take back off the summed total:
//
//   - a missing row with a present row of the same duration is a stale twin
//     and is left out; a missing row without one is recorded as missing on
//     disk and left unresolved, so the book's total is withheld;
//
//   - a present row in the frozen iTunes tree with the same duration as a
//     present row outside it is the same audio imported twice, and is
//     subtracted once (each outside row absorbs at most one iTunes row).
//
//   - the rows still counted after that, when there are two or more and all
//     carry one duration of at least wholeBookCopyMinSec, are one whole-book
//     file kept more than once, and are counted once.
//
// Missing rows were never added to the total, so only the last two rules
// subtract. Equal-length short parts (chapters) are never collapsed.
func collapseDurationTwins(res *bookProcessResult, missing []missingSeg, present []presentSeg, warns *readWarnLimiter) int {
	for _, m := range missing {
		twin := false
		for _, p := range present {
			if durationsTwin(m.dur, p.dur) {
				twin = true
				break
			}
		}
		if twin {
			res.staleTwins++
			continue
		}
		recordReadFailure(res, m.path, fs.ErrNotExist, warns)
		res.unresolved++
	}
	sub := 0
	used := make([]bool, len(present))
	for i, it := range present {
		if !it.itunes {
			continue
		}
		for j, p := range present {
			if j == i || used[j] || p.itunes || !durationsTwin(it.dur, p.dur) {
				continue
			}
			used[j] = true
			used[i] = true
			sub += it.dur
			res.itunesTwins++
			break
		}
	}
	// What is left counted: when two or more rows remain and they all carry
	// one duration of at least wholeBookCopyMinSec, the book is that file kept
	// more than once (renamed copies, a near-size re-encode with an empty
	// hash), so it is counted once. Distinct parts of a multi-file book are
	// not hours long to the second each; a book of equal short chapters stays
	// summed.
	var left []int
	for i := range present {
		if !(present[i].itunes && used[i]) {
			left = append(left, present[i].dur)
		}
	}
	if len(left) >= 2 && left[0] >= wholeBookCopyMinSec {
		for _, d := range left[1:] {
			if !durationsTwin(left[0], d) {
				return sub
			}
		}
		for _, d := range left[1:] {
			sub += d
			res.sameLengthCopies++
		}
	}
	return sub
}

// wholeBookCopyMinSec is the shortest duration at which equal-length counted
// rows are read as copies of one whole-book file rather than separate parts.
const wholeBookCopyMinSec = 3600

// reextractSegmentProgressInterval throttles the "segment i/n" progress line
// written while one book's segments are being written. Liveness itself is
// stamped on every row regardless. A var so tests can set it to zero.
var reextractSegmentProgressInterval = 15 * time.Second

// durationBackfillKind is the native kind of maintenance.duration-backfill (rule R3).
const durationBackfillKind tasks.Kind = "books." + durationBackfillOpID

// durationBackfillEnv is what the core needs from its engine (rules R2 and R10).
// SetUnknownRowsResult persists the unknownRows mode's op result where the shell
// has a place for one (HEAD's reporter); the native shell leaves it nil and the
// result is the core's return value.
type durationBackfillEnv struct {
	t6g4Base
	SetUnknownRowsResult func(UnknownRowsResult) error
	// Pool processes the books the producer sends on jobs, workers at a time,
	// and returns when jobs is drained (rule R4). process handles one book and
	// reports whether the run may go on (false once ctx ended). progressTotal is
	// the bar's denominator when known (0 when not). A non-nil error means the
	// pool ended abnormally; the core then stops its producer.
	Pool func(ctx context.Context, workers, progressTotal int, jobs <-chan database.Book, process func(ctx context.Context, book database.Book) bool) error
}

// durationPoolReason is what bounds the book pool, as its loop declares it.
const durationPoolReason = "ffprobe subprocesses, bounded by the workers param (default 4, max 16)"

// durationBookTimeout bounds one book's processing on the native pool. A book
// is probed file by file under extractTimeout (30s each) and its segments are
// written one by one, so a book that takes this long is stuck, not slow. A var
// so a test can shorten it.
var durationBookTimeout = 30 * time.Minute

// durationPoolOn is the native pool: the books are the items of each's loop,
// declared Fixed(workers) (so the operator's parallelism cap applies). The
// producer's filtered stream is first drained into a list of book ids (a few
// megabytes for a whole library), then every book is one item: an operator
// pause is honoured before each book, durationBookTimeout bounds each, and the
// loop's own progress counts books against the same denominator as the
// collector's heartbeat. The item re-reads its book by id, so it processes the
// book as it is when its turn comes; a book deleted meanwhile is skipped.
func durationPoolOn(each t6g4EachFn, get func(id string) (*database.Book, error)) func(ctx context.Context, workers, progressTotal int, jobs <-chan database.Book, process func(context.Context, database.Book) bool) error {
	return func(ctx context.Context, workers, progressTotal int, jobs <-chan database.Book, process func(context.Context, database.Book) bool) error {
		var ids []string
		for book := range jobs {
			ids = append(ids, book.ID)
		}
		return each(ctx, len(ids), t6g4EachOpts{
			Concurrency:   workers,
			Reason:        durationPoolReason,
			ItemTimeout:   durationBookTimeout,
			ProgressTotal: progressTotal,
			PureLabel:     func(i, _ int) string { return "book " + ids[i] },
		}, func(ctx context.Context, i int) (err error) {
			// A panicking book ends the run with an error that names it (the
			// loop's own recovery names only the item's index). The panic is
			// wrapped as the loop's *tasks.PanicError, so the stack and the value
			// survive and the loop logs the stack once.
			defer func() {
				if r := recover(); r != nil {
					err = fmt.Errorf("book %s: %w", ids[i], &tasks.PanicError{Value: r, Stack: debug.Stack()})
				}
			}()
			book, gerr := get(ids[i])
			if gerr != nil {
				// A read error is not "gone": it ends the run, naming the book.
				return fmt.Errorf("book %s: re-read: %w", ids[i], gerr)
			}
			if book == nil {
				return nil // deleted since the producer saw it
			}
			process(ctx, *book)
			return nil
		})
	}
}

// durationBackfillNativeParams is durationReextractParams for the native run:
// the mode comes from the start request, so dryRun, dry_run and apply are
// accepted only to be refused. SkipAgeDays is raw because the unknownRows mode refuses
// the key when it is present at all, null included (HEAD reads that off the raw
// params): a pointer would decode null to nil and read as absent.
type durationBackfillNativeParams struct {
	Limit               int             `json:"limit"`
	Workers             int             `json:"workers"`
	SkipAgeDays         json.RawMessage `json:"skipAgeDays,omitempty"`
	Force               bool            `json:"force"`
	Remeasure           bool            `json:"remeasure,omitempty"`
	OnlyDisagreeing     bool            `json:"onlyDisagreeing,omitempty"`
	OnlyMissingDuration bool            `json:"onlyMissingDuration"`
	BookIDs             []string        `json:"bookIds,omitempty"`
	BookIDsSnake        []string        `json:"book_ids,omitempty"`
	ZeroRowsOnly        bool            `json:"zeroRowsOnly"`
	ZeroRowsOnlySnake   bool            `json:"zero_rows_only"`
	Mode                string          `json:"mode,omitempty"`
	FileIDs             []string        `json:"fileIds,omitempty"`
	FileIDsSnake        []string        `json:"file_ids,omitempty"`
	t6g4ModeKeys
}

// durationBackfillResult is the run's outcome. The book-grain run fills the
// counters; the unknownRows mode fills UnknownRows instead.
type durationBackfillResult struct {
	DryRun             bool `json:"dry_run"`
	Examined           int  `json:"examined"`
	Eligible           int  `json:"eligible"`
	FromFingerprint    int  `json:"from_fingerprint"`
	FromStored         int  `json:"from_stored"`
	FromFfprobe        int  `json:"from_ffprobe"`
	WouldChange        int  `json:"would_change"`
	RoughlyDouble      int  `json:"roughly_double"`
	MSCorrectedRows    int  `json:"ms_corrected_rows"`
	Incomplete         int  `json:"incomplete_books"`
	RecentlyVerified   int  `json:"recently_verified_skipped"`
	Estimated          int  `json:"estimated_segments"`
	MissingOnDisk      int  `json:"missing_on_disk"`
	ReadErrors         int  `json:"read_errors"`
	WriteErrors        int  `json:"write_errors"`
	NoFilePath         int  `json:"no_filepath"`
	NoOwnFolderSkipped int  `json:"no_own_folder_skipped"`
	ITunesSkipped      int  `json:"itunes_skipped"`
	CopyBooks          int  `json:"copy_books"`
	CopyRows           int  `json:"copy_rows_untouched"`
	StaleTwinRows      int  `json:"stale_twin_rows"`
	ITunesTwinRows     int  `json:"itunes_twin_rows"`
	SameLengthCopyRows int  `json:"same_length_copy_rows"`
	// FingerprintDisagrees counts rows a remeasure run left alone (see
	// bookProcessResult.fingerprintDisagrees).
	FingerprintDisagrees int                `json:"fingerprint_disagrees,omitempty"`
	Corrected            int                `json:"corrected"`
	Summary              string             `json:"summary,omitempty"`
	UnknownRows          *UnknownRowsResult `json:"unknown_rows,omitempty"`
}

// durationBackfillKindDef is the native shell (rule R2 item 3). HEAD has a
// preview, so a preview run counts and writes nothing.
func (p *Plugin) durationBackfillKind(deps t6g4Deps, sched *tasks.Schedule) tasks.Definition {
	return tasks.Task(durationBackfillKind, tasks.TaskSpec[durationBackfillNativeParams, durationBackfillResult]{
		Title: "Backfill book durations",
		Help: "The single duration operation. Reads the real per-file duration already stored from fingerprinting (AcoustIDFingerprintDurationSec) first — a fast DB pass — " +
			"and falls back to ffprobe only for never-fingerprinted files. Handles both multi-file and virtual single-file books. " +
			"Corrects Book.Duration where the old fileSize÷bitrate estimate was wrong (PR #1555; m4b/m4a were ~2× too short). " +
			"Never overwrites a real duration with an estimate, and skips books with any unreadable segment. " +
			"A preview counts what would change (incl. fingerprint vs ffprobe split); start in live mode to apply. " +
			"Workers param (default 4) controls ffprobe concurrency — higher = faster ffprobe tail. " +
			"Set onlyMissingDuration=true to scope the run to books with no known duration. " +
			"Set remeasure=true with bookIds to read those books' files again even when a length is stored, or with onlyDisagreeing=true to do that for every book whose length differs from its file records. " +
			"mode=unknownRows is the row-grain pass: it walks book_file rows in ANY book (copies and books/itunes rows included, read-only on disk) that no one has measured, " +
			"borrows a duration from a sibling row at the same path, promotes the fingerprint duration, then ffprobes the rest (absent files are not probed; rows excluded from scanning are skipped); narrow it with fileIds / bookIds. On demand only.",
		// Declared write-set (as HEAD, dispatcher Gate 3b): this op rewrites
		// book_file rows. It also writes the book's own Duration and
		// DurationVerifiedAt columns (ModifyBook), which HEAD never declared.
		// ModifyBook also stamps the metadata cache stale on an identity change and
		// stages the ident: rows (metadata_cache, indexes): the shared ModifyBook
		// row, declared whole whatever the closure sets (THE RULE,
		// kinds_resources.go).
		//
		// Each book is written with it held (internal/booklock), so the kind
		// runs beside the scan and waits only for the book it is writing.
		Effects: tasks.Writes(t6g4Res(bookres.BookFiles, bookres.Books, bookres.MetadataCache, bookres.Indexes)...).PerItem(t6g3Res(bookres.Books), t6g3Res(bookres.MetadataCache), t6g3Res(bookres.Indexes)),
		Perms:   taskkit.Scheduled(tasks.Permissions{Start: t6g4StartRequirement(), Manage: taskmanage.Requirement()}, sched),
		// FromZero after a restart: idempotent; a re-run finds rows already corrected
		// within tolerance and skips them, and never overwrites a real duration.
		Resume:         tasks.ResumeFromZero,
		Priority:       tasks.PriorityLow,
		ConcurrencyKey: tasks.Key("books." + durationBackfillOpID),
		Timeout:        120 * time.Minute,
		Schedule:       sched,
		Ready:          []tasks.ReadySignal{t6g4SignalMemDB},
		Run: func(rc *tasks.RC, in durationBackfillNativeParams) (durationBackfillResult, error) {
			if err := t6g4RefuseModeKeys(rc.Kind(), in.t6g4ModeKeys); err != nil {
				return durationBackfillResult{}, err
			}
			base, err := t6g4NativeBase(rc, deps, true)
			if err != nil {
				return durationBackfillResult{}, err
			}
			params := durationReextractParams{
				Workers: 4, SkipAgeDays: 90, // safe defaults, as HEAD's shell
				Limit: in.Limit, Force: in.Force, Remeasure: in.Remeasure, OnlyDisagreeing: in.OnlyDisagreeing, OnlyMissingDuration: in.OnlyMissingDuration,
				BookIDs: in.BookIDs, BookIDsSnake: in.BookIDsSnake,
				ZeroRowsOnly: in.ZeroRowsOnly, ZeroRowsOnlySnake: in.ZeroRowsOnlySnake,
				Mode: in.Mode, FileIDs: in.FileIDs, FileIDsSnake: in.FileIDsSnake,
			}
			if in.Workers != 0 {
				params.Workers = in.Workers
			}
			// validateUnknownRowsParams reads the presence of skipAgeDays off the raw
			// params, so a typed run presents the key exactly when it was set.
			// A null value leaves the default, as HEAD's decode of null into an int does,
			// but the key was still sent.
			var raw json.RawMessage
			if len(in.SkipAgeDays) > 0 {
				if err := json.Unmarshal(in.SkipAgeDays, &params.SkipAgeDays); err != nil {
					return durationBackfillResult{}, fmt.Errorf("%s: invalid params: skipAgeDays: %w", rc.Kind(), err)
				}
				raw, _ = json.Marshal(map[string]json.RawMessage{"skipAgeDays": in.SkipAgeDays})
			}
			return p.runDurationBackfillCore(rc.Context(), params, raw, durationBackfillEnv{t6g4Base: base, Pool: durationPoolOn(base.Each, base.Store.GetBookByID)})
		},
	})
}

// runDurationBackfillCore is HEAD's body (rule R2 item 1) after the shell
// decoded params, resolved the mode and the store: env.Live is true exactly when
// HEAD's dryRun is false. raw is the params as sent (the unknownRows validation
// needs the presence of skipAgeDays). It reads through env.Store and writes only
// through env.Writer.
func (p *Plugin) runDurationBackfillCore(ctx context.Context, params durationReextractParams, raw json.RawMessage, env durationBackfillEnv) (durationBackfillResult, error) {
	dryRun := !env.Live
	store := env.Store
	reporter := env.reporter(ctx)
	// Clamp worker count.
	if params.Workers < 1 {
		params.Workers = 4
	}
	if params.Workers > 16 {
		params.Workers = 16
	}
	// Compute skip threshold once; zero SkipAgeDays or Force disables age skipping.
	// Zero-rows mode ignores the verified stamp: a stamp written before
	// rescans zeroed the rows (fixed by 196f83c55) is exactly what hid them.
	zeroRows := params.ZeroRowsOnly || params.ZeroRowsOnlySnake
	var skipBefore time.Time
	if !params.Force && !params.Remeasure && !zeroRows && params.SkipAgeDays > 0 {
		skipBefore = time.Now().AddDate(0, 0, -params.SkipAgeDays)
	}

	if err := validateRemeasureParams(params, zeroRows); err != nil {
		return durationBackfillResult{DryRun: dryRun}, err
	}

	if dryRun {
		_ = reporter.Log(slog.LevelInfo, "DRY RUN — no changes will be written")
	}

	if params.Mode != "" || len(params.FileIDs) > 0 || len(params.FileIDsSnake) > 0 {
		if err := validateUnknownRowsParams(params, raw); err != nil {
			return durationBackfillResult{DryRun: dryRun}, err
		}
		// HEAD hands the row walk the store it resolves AsCapability off, and a
		// writer only when the store has BOTH capabilities the walk writes with:
		// the deferred row write and the write that recomputes inside itself and
		// reports it (nil otherwise, which the walk refuses up front, writing
		// nothing, rather than failing each closing row).
		var writer unknownRowsWriter
		if env.Store.DeferAggregatesAvailable() && env.Store.ReportingRecomputeAvailable() {
			writer = env.Writer
		}
		var ur UnknownRowsResult
		urSet := false
		err := p.t6g4RunUnknownRowsBackfill(ctx, t6g4View{env.Store, env.Writer}, writer, env.Each,
			func(r UnknownRowsResult) error {
				ur, urSet = r, true
				if env.SetUnknownRowsResult != nil {
					return env.SetUnknownRowsResult(r)
				}
				return nil
			}, params, dryRun, reporter)
		out := durationBackfillResult{DryRun: dryRun}
		if urSet {
			out.UnknownRows = &ur
		}
		return out, err
	}

	totalBooks, countErr := store.CountAllBooks()
	if countErr != nil || totalBooks <= 0 {
		totalBooks = 0
	}
	_ = reporter.UpdateProgress(0, totalBooks, "Correcting real durations (fingerprint-first, ffprobe fallback)…")

	const (
		pageSize    = 500
		logInterval = 15 * time.Second
		exampleCap  = 5
	)

	// All counters and the examples slice are owned exclusively by the collector
	// goroutine (the main goroutine after the workers start). No locking needed.
	var (
		examined      int
		eligible      int
		wouldChange   int
		roughlyDouble int
		// recentlyVerified counts books skipped because DurationVerifiedAt
		// is within SkipAgeDays. It used to be added to estimated, so the
		// summary's "estimated-segments" was mostly books nobody probed.
		recentlyVerified int
		estimated        int
		missingOnDisk    int
		missingExample   string
		readErrs         int
		readErrExample   string
		// writeErrs counts books whose segment write, aggregate recompute or
		// duration write failed. Those were added to the read-error count.
		writeErrs      int
		noPath         int
		noOwnFolder    int
		itunesSkipped  int
		copyBooks      int
		copyRows       int
		fpBooks        int
		ffprobeBooks   int
		storedDurBooks int
		written        int
		// incomplete counts books left unsealed because at least one segment
		// could not be resolved; they are retried on the next run instead of
		// being stamped with a short total.
		incomplete int
		// msFixedRows counts segments whose millisecond-valued duration was
		// corrected (the check folded in from the former duration-backfill /
		// purge-millisecond-durations ops).
		msFixedRows int
		// staleTwinRows and itunesTwinRows count rows left out of a book's
		// total as a second copy of a file that is already counted.
		staleTwinRows  int
		itunesTwinRows int
		// fingerprintDisagrees counts the rows a remeasure run left alone.
		fingerprintDisagrees int
		sameLengthCopies     int
		examples             = make([]string, 0, exampleCap)
		lastLog              = time.Now()
	)

	// snap is the result so far; only the collector (this goroutine) calls it.
	snap := func() durationBackfillResult {
		return durationBackfillResult{
			DryRun: dryRun, Examined: examined, Eligible: eligible,
			FromFingerprint: fpBooks, FromStored: storedDurBooks, FromFfprobe: ffprobeBooks,
			WouldChange: wouldChange, RoughlyDouble: roughlyDouble, MSCorrectedRows: msFixedRows,
			Incomplete: incomplete, RecentlyVerified: recentlyVerified, Estimated: estimated,
			MissingOnDisk: missingOnDisk, ReadErrors: readErrs, WriteErrors: writeErrs,
			NoFilePath: noPath, NoOwnFolderSkipped: noOwnFolder, ITunesSkipped: itunesSkipped,
			CopyBooks: copyBooks, CopyRows: copyRows, Corrected: written,
			StaleTwinRows: staleTwinRows, ITunesTwinRows: itunesTwinRows, SameLengthCopyRows: sameLengthCopies, FingerprintDisagrees: fingerprintDisagrees,
		}
	}

	heartbeat := func(force bool) {
		if !force && time.Since(lastLog) < logInterval {
			return
		}
		total := totalBooks
		if total == 0 {
			total = examined
		}
		_ = reporter.UpdateProgress(examined, total, fmt.Sprintf(
			"examined=%d eligible=%d (fp=%d stored=%d ffprobe=%d) would-change=%d (~2x=%d) recently-verified-skipped=%d est-seg=%d %s write-err=%d",
			examined, eligible, fpBooks, storedDurBooks, ffprobeBooks, wouldChange, roughlyDouble, recentlyVerified, estimated,
			readFailureCounts(missingOnDisk, missingExample, readErrs, readErrExample), writeErrs))
		lastLog = time.Now()
	}

	errLimitReached := fmt.Errorf("limit reached")

	// jobCh feeds books from the PageBooks producer to workers.
	// resultCh carries per-book results back to the collector (this goroutine).
	jobCh := make(chan database.Book, params.Workers*2)
	resultCh := make(chan bookProcessResult, params.Workers*2)

	// The worker pool is a seam (env.Pool): HEAD's shell runs params.Workers
	// goroutines each draining jobCh, the native shell runs the books as the
	// items of a tasks loop declared Fixed(params.Workers). process is one
	// book's work and is shared by both. warns is shared by every worker
	// (atomic).
	warns := &readWarnLimiter{}
	process := func(bctx context.Context, book database.Book) bool {
		res := processBookForReextractOpts(bctx, store, book,
			durationBookOpts{skipBefore: skipBefore, zeroRows: zeroRows, remeasure: params.Remeasure, onlyDisagreeing: params.OnlyDisagreeing}, warns)
		if bctx.Err() != nil {
			// The result was built under an expired context: it may stop part-way
			// through the book, so it is never sent (a random select between the
			// send and Done used to decide). If the run itself ended there is
			// nothing more to report. If only the book's own bound expired (the
			// native pool's ItemTimeout), the book is reported ONCE as unread:
			// no strike on any file (none was fully read), no duration written,
			// and the next run tries it again.
			if ctx.Err() != nil {
				return false
			}
			durLog.Warn("duration-backfill: book %s: gave up after %s; not recorded against any file",
				logger.SanitizeLogValue(book.ID), durationBookTimeout)
			res = bookProcessResult{book: book, readErrs: 1, readErrExample: "book " + book.ID + " (timed out)"}
		}
		select {
		case resultCh <- res:
			return true
		case <-ctx.Done():
			// The collector stops draining on cancel; without this
			// select every worker would block on the send forever.
			return false
		}
	}
	// pctx ends with the run, or when the pool ends without having drained jobCh
	// (a native worker that panicked): the producer then stops instead of
	// blocking on a send nobody will receive.
	pctx, stopProducer := context.WithCancel(ctx)
	defer stopProducer()
	poolErr := make(chan error, 1)
	go func() {
		err := env.Pool(ctx, params.Workers, totalBooks, jobCh, process)
		poolErr <- err
		if err != nil {
			stopProducer()
		}
		// resultCh closes on every way the pool can end, so the collector's
		// range always finishes.
		close(resultCh)
	}()

	// Producer: iterate all books and feed them into jobCh.
	// Runs in its own goroutine so the collector can drain resultCh concurrently.
	producerErr := make(chan error, 1)
	go func() {
		dispatched := 0
		// Zero-rows mode repairs exactly what ABS lists: the shared filter,
		// not a hand-written copy (which read a nil primary flag as NOT
		// primary and ignored quarantine; visibility audit 2026-10-01 #2).
		absLists := database.ABSLibraryFilter()
		visit := func(book database.Book) error {
			if params.Limit > 0 && dispatched >= params.Limit {
				return errLimitReached
			}
			if zeroRows && !absLists.Matches(&book) {
				return nil // zero-rows mode: only books ABS lists
			}
			if params.OnlyMissingDuration && book.Duration != nil && *book.Duration > 0 {
				return nil // skip: duration already known, out of scope for this run
			}
			dispatched++
			select {
			case jobCh <- book:
			case <-pctx.Done():
				// pctx ends with the run (it derives from ctx) or when the pool ended
				// in error with jobCh undrained; ctx alone would never fire for the
				// second and this send would block forever.
				return pctx.Err()
			}
			return nil
		}
		var err error
		if ids := append(append([]string(nil), params.BookIDs...), params.BookIDsSnake...); len(ids) > 0 {
			for _, id := range ids {
				book, gErr := store.GetBookByID(id)
				if gErr != nil || book == nil {
					err = fmt.Errorf("book %s: not found: %v", id, gErr)
					break
				}
				if err = visit(*book); err != nil {
					break
				}
			}
		} else {
			err = bookpage.Each(pctx, store, reporter, pageSize, visit)
		}
		close(jobCh)
		producerErr <- err
	}()

	// Collector: drain results, update counters, apply writes.
	//
	// handle applies one book's result. Its writes are made with the book held
	// (internal/booklock): the hold is taken just before the first write and
	// released when handle returns, so the scan and other writers of the book
	// wait for it only while it is being written, never while the collector
	// waits on the probing workers, and nothing else waits for the run.
	handle := func(res bookProcessResult) error {
		var release func()
		defer func() {
			if release != nil {
				release()
			}
		}()
		// hold takes the book's lock once; stop says the result must not be
		// applied (err is the run's end, or nil when only this book is skipped).
		hold := func() (stop bool, err error) {
			if release != nil {
				return false, nil
			}
			r, lerr := booklock.Hold(ctx, res.book.ID)
			if lerr != nil {
				if ctx.Err() != nil {
					return true, ctx.Err()
				}
				writeErrs++
				_ = reporter.Log(slog.LevelWarn, fmt.Sprintf(
					"book %s: could not lock the book for its write: %v", res.book.ID, lerr))
				return true, nil
			}
			release = r
			return false, nil
		}
		if err := ctx.Err(); err != nil {
			_ = reporter.Log(slog.LevelWarn, fmt.Sprintf(
				"cancelled after %d books examined, %d corrected", examined, written))
			return err
		}
		examined++
		heartbeat(false)

		if res.recentlyVerified {
			recentlyVerified++
			return nil
		}
		if res.noPath {
			noPath++
			return nil
		}
		if res.noOwnFolder {
			noOwnFolder++
			return nil
		}
		if res.itunes {
			itunesSkipped++
			return nil
		}
		if res.copies > 0 {
			copyBooks++
			copyRows += res.copies
		}
		// Read failures / estimates are PER-SEGMENT facts, not verdicts on the
		// book. Count them, but keep going when the book still produced usable
		// per-file durations — abandoning the whole book on one bad segment is
		// what left every book holding a stale row with no duration at all.
		missingOnDisk += res.missingOnDisk
		if missingExample == "" {
			missingExample = res.missingExample
		}
		readErrs += res.readErrs
		if readErrExample == "" {
			readErrExample = res.readErrExample
		}
		estimated += res.estimated
		msFixedRows += res.msFixed
		staleTwinRows += res.staleTwins
		itunesTwinRows += res.itunesTwins
		sameLengthCopies += res.sameLengthCopies
		fingerprintDisagrees += res.fingerprintDisagrees
		// Probe failures of present files are recorded on their rows whether or
		// not the book is eligible, and never in a dry run. This precedes the
		// eligibility check on purpose: an all-failed book is ineligible.
		if !dryRun && len(res.failedBFs) > 0 {
			if stop, err := hold(); stop {
				return err
			}
			if !store.DeferAggregatesAvailable() {
				writeErrs++
				_ = reporter.Log(slog.LevelWarn, fmt.Sprintf(
					"book %s: the store cannot defer aggregates; %d probe failure(s) not recorded", res.book.ID, len(res.failedBFs)))
			} else {
				_, nErr, fErr := recordSegmentProbeFailures(ctx, env.Writer, reporter, res.failedBFs)
				if nErr > 0 || fErr != nil {
					if ctx.Err() != nil {
						return ctx.Err()
					}
					writeErrs += nErr
					_ = reporter.Log(slog.LevelWarn, fmt.Sprintf(
						"book %s: recording probe failure(s) failed: %v", res.book.ID, fErr))
				}
			}
		}
		if !res.eligible {
			return nil
		}

		eligible++
		if res.usedFfprobe {
			ffprobeBooks++
		} else if res.usedStoredDur {
			storedDurBooks++
		} else {
			fpBooks++
		}
		if !res.wouldChange {
			// Duration is already correct — stamp verified and move on. An
			// INCOMPLETE book is never stamped: stamping it would hide it from
			// the next run for SkipAgeDays while its total is still short by
			// every unresolved segment.
			if !dryRun && res.unresolved == 0 {
				if stop, err := hold(); stop {
					return err
				}
				stampVerifiedAt(env.Writer, reporter, res.book.ID)
			}
			return nil
		}

		wouldChange++
		if res.roughDouble {
			roughlyDouble++
		}
		if len(examples) < exampleCap {
			examples = append(examples, res.example)
		}

		// Count the withheld books in DRY RUN TOO. incomplete++ used to live
		// only in the apply path below, past this guard, so a preview always
		// reported incomplete-books=0 — it could not preview the one behaviour
		// that matters most here, namely which books have their total withheld
		// because a segment could not be resolved.
		//
		// That gap is not cosmetic. Without it a preview line like
		// "36229s->1713s (36 seg)" is unreadable: a book that really is shorter
		// and a book where 35 of 36 segments were unreadable produce the same
		// text, and the only number that separates them reads 0 either way.
		if res.unresolved > 0 {
			incomplete++
		}

		if dryRun {
			return nil
		}

		// Apply. Drifted segments go through ONE UpdateBookFiles call, which
		// recomputes the book's aggregates once after the rows. A book whose
		// total drifted with no segment drifting needs the recompute alone.
		if stop, err := hold(); stop {
			return err
		}
		// Under the hold the book and its rows are read again: a book deleted
		// since its probe is skipped, and each drifted segment is written as
		// its row is now with only the measured duration set, so a column
		// another writer committed meanwhile is kept. A segment whose file
		// changed (path or hash) or left the book since it was probed leaves
		// the whole book for the next run.
		if cur, gErr := store.GetBookByID(res.book.ID); gErr == nil && cur == nil {
			_ = reporter.Log(slog.LevelInfo, fmt.Sprintf(
				"book %s: deleted before its duration write; skipped", res.book.ID))
			return nil
		}
		if len(res.changedBFs) > 0 {
			rows, fresh := durationRowsUnderLock(store, res.book.ID, res.changedBFs, res.countedBFs)
			if !fresh {
				_ = reporter.Log(slog.LevelInfo, fmt.Sprintf(
					"book %s: a segment changed underneath since it was probed, left for the next run", res.book.ID))
				return nil
			}
			bookID, nSeg := res.book.ID, len(rows)
			lastSegLog := time.Now()
			_, uErr := env.Writer.UpdateBookFiles(ctx, rows, func(i int, _ bool) {
				// A row write just finished: real work, so stamp liveness.
				taskkit.TouchLiveness(reporter)
				if time.Since(lastSegLog) >= reextractSegmentProgressInterval {
					total := totalBooks
					if total == 0 {
						total = examined
					}
					_ = reporter.UpdateProgress(examined, total, fmt.Sprintf(
						"book %s: wrote segment %d/%d (examined=%d corrected=%d)",
						bookID, i+1, nSeg, examined, written))
					lastSegLog = time.Now()
				}
			})
			if uErr != nil {
				if ctx.Err() != nil {
					_ = reporter.Log(slog.LevelWarn, fmt.Sprintf(
						"cancelled while writing book %s's segments, after %d books examined, %d corrected",
						bookID, examined, written))
					return ctx.Err()
				}
				// Not stamped verified, so the next run retries this book.
				_ = reporter.Log(slog.LevelWarn, fmt.Sprintf(
					"book %s: segment write or aggregate recompute failed: %v", bookID, uErr))
				writeErrs++
				return nil
			}
		} else if len(res.segs) > 0 {
			if rErr := env.Writer.RecomputeBookAggregates(res.book.ID); rErr != nil {
				_ = reporter.Log(slog.LevelWarn, fmt.Sprintf(
					"book %s: RecomputeBookAggregates failed: %v", res.book.ID, rErr))
				writeErrs++
				return nil
			}
		} else if res.unresolved > 0 {
			// Nothing to write: with no drifted segments, the only candidate
			// write is the book TOTAL, and this book's total is short by every
			// unresolved segment. Writing it would replace an absent duration
			// with a confidently wrong one.
			_ = reporter.Log(slog.LevelInfo, fmt.Sprintf(
				"book %s: %d segment(s) unresolved; leaving the total alone for a later run", res.book.ID, res.unresolved))
			return nil
		} else {
			// The new duration was measured against res.book's stored value
			// before the slow fingerprint/ffprobe work. Write only Duration,
			// under the book's write lock (ModifyBook), so a column another
			// writer commits meanwhile is not reverted (audit A1#15), and only
			// while the stored duration is still the one the diff was
			// measured against.
			nd := res.newDur
			oldDur := res.book.Duration
			applied := false
			row, _, uErr := database.ModifyLiveBook(env.Writer, res.book.ID, func(cur *database.Book) error {
				if !sameIntPtr(cur.Duration, oldDur) {
					return database.ErrSkipBookWrite
				}
				cur.Duration = &nd
				applied = true
				return nil
			})
			if uErr != nil {
				_ = reporter.Log(slog.LevelWarn, fmt.Sprintf(
					"book %s: ModifyBook failed: %v", res.book.ID, uErr))
				writeErrs++
				return nil
			}
			if row == nil {
				_ = reporter.Log(slog.LevelWarn, fmt.Sprintf(
					"book %s: gone before the duration write", res.book.ID))
				writeErrs++
				return nil
			}
			if !applied {
				_ = reporter.Log(slog.LevelInfo, fmt.Sprintf(
					"book %s: duration changed underneath, left for the next run", res.book.ID))
				return nil
			}
		}
		written++
		// Only a book with every segment resolved is sealed. Stamping an
		// incomplete book would hide its short total from the next run for
		// SkipAgeDays.
		if res.unresolved == 0 {
			stampVerifiedAt(env.Writer, reporter, res.book.ID)
		}
		heartbeat(false)
		return nil
	}
	for res := range resultCh {
		if err := handle(res); err != nil {
			return snap(), err
		}
	}

	// Wait for producer and surface any non-limit error. A pool that ended in
	// error is reported before the producer's context error it caused.
	perr := <-producerErr
	if err := <-poolErr; err != nil {
		return snap(), fmt.Errorf("book workers: %w", err)
	}
	if err := perr; err != nil && err != errLimitReached {
		return snap(), fmt.Errorf("book scan: %w", err)
	}

	if n := warns.suppressed(); n > 0 {
		durLog.Warn("duration-backfill: %d further per-file read-error warnings suppressed after the first %d; see read-errors in the summary",
			n, readWarnLimit)
	}

	verb := "would correct"
	if !dryRun {
		verb = fmt.Sprintf("corrected %d;", written)
	}
	summary := fmt.Sprintf(
		"examined=%d eligible=%d (from-fingerprint=%d from-stored=%d from-ffprobe=%d) %s would-change=%d (~2x=%d) ms-corrected-rows=%d incomplete-books=%d recently-verified-skipped=%d estimated-segments=%d %s write-errors=%d no-filepath=%d no-own-folder-skipped=%d itunes-skipped=%d copy-books=%d copy-rows-untouched=%d stale-twin-rows=%d itunes-twin-rows=%d same-length-copy-rows=%d | e.g. %s",
		examined, eligible, fpBooks, storedDurBooks, ffprobeBooks, verb, wouldChange, roughlyDouble, msFixedRows, incomplete,
		recentlyVerified, estimated, readFailureCounts(missingOnDisk, missingExample, readErrs, readErrExample), writeErrs,
		noPath, noOwnFolder, itunesSkipped, copyBooks, copyRows, staleTwinRows, itunesTwinRows, sameLengthCopies,
		strings.Join(examples, ", "))
	_ = reporter.Log(slog.LevelInfo, summary)
	total := totalBooks
	if total == 0 {
		total = examined
	}
	_ = reporter.UpdateProgress(total, total, summary)
	out := snap()
	out.Summary = summary
	return out, nil
}

// readFailureCounts renders the two read-failure counters for the progress and
// summary lines, each followed by one example path when there is one:
// "missing-on-disk=3 (e.g. /a/b.mp3) read-errors=1 (e.g. /c/d.m4b)".
func readFailureCounts(missing int, missingEx string, readErrs int, readErrEx string) string {
	part := func(label string, n int, ex string) string {
		if n == 0 || ex == "" {
			return fmt.Sprintf("%s=%d", label, n)
		}
		return fmt.Sprintf("%s=%d (e.g. %s)", label, n, logger.SanitizeLogValue(ex))
	}
	return part("missing-on-disk", missing, missingEx) + " " + part("read-errors", readErrs, readErrEx)
}

// stampVerifiedAt writes DurationVerifiedAt=now to the book record. Called
// after confirming or correcting a book's duration so future runs can skip it.
func stampVerifiedAt(store bookModifier, reporter taskkit.Reporter, bookID string) {
	now := time.Now()
	// Only DurationVerifiedAt changes, under the book's write lock
	// (ModifyBook), so a column another writer commits meanwhile is not
	// reverted (audit A1#15). A book gone meanwhile is not stamped, as before.
	if _, _, err := database.ModifyLiveBook(store, bookID, func(cur *database.Book) error {
		cur.DurationVerifiedAt = &now
		return nil
	}); err != nil {
		_ = reporter.Log(slog.LevelWarn, fmt.Sprintf("book %s: failed to stamp DurationVerifiedAt: %v", bookID, err))
	}
}

// durationRowsUnderLock reads bookID's rows again (the caller holds the book)
// and returns, for every drifted segment in changed, the row as stored now with
// only its measured duration set from changed, and its fingerprint's length with
// it for the ids in counted. fresh is false when the rows
// cannot be read or a segment left the book or changed file (path or hash) since
// it was probed: the book is then left for the next run.
func durationRowsUnderLock(store interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
}, bookID string, changed []database.BookFile, counted map[string]bool) (rows []*database.BookFile, fresh bool) {
	current, err := store.GetBookFiles(bookID)
	if err != nil {
		return nil, false
	}
	byID := make(map[string]database.BookFile, len(current))
	for _, r := range current {
		byID[r.ID] = r
	}
	rows = make([]*database.BookFile, 0, len(changed))
	for _, nf := range changed {
		cur, ok := byID[nf.ID]
		if !ok || nf.Duration == nil || cur.FilePath != nf.FilePath || cur.FileHash != nf.FileHash {
			return nil, false
		}
		if err := cur.SetMeasuredDuration(*nf.Duration); err != nil {
			return nil, false
		}
		if counted[cur.ID] && cur.AcoustIDFingerprintDurationSec > 0 {
			cur.AcoustIDFingerprintDurationSec = float64(*nf.Duration)
		}
		rows = append(rows, &cur)
	}
	return rows, true
}

// sameIntPtr reports whether two optional ints hold the same value.
func sameIntPtr(a, b *int) bool {
	if a == nil || b == nil {
		return a == nil && b == nil
	}
	return *a == *b
}

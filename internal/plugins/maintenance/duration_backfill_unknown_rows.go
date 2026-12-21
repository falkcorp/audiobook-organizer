// file: internal/plugins/maintenance/duration_backfill_unknown_rows.go
// guid: 30470edd-3683-43f8-963e-07e058ba2a3e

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
	"path/filepath"
	"sort"
	"strings"
	"sync"
	"sync/atomic"

	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/tasks"
	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/audioext"
	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// Row-grain mode of maintenance.duration-backfill: mode "unknownRows".
//
// The book-grain modes miss the rows this one exists for. SplitOwnFolderFiles
// drops copies, ZeroRowsOnly is scoped to books ABS lists, and the duplicate
// rows of a megarow are exactly what both skip. A held folder-books group, or a
// "possible bad file" nobody ever probed, is a ROW problem, so this mode walks
// book_file rows in any book.
//
// Scope. A row is a candidate when its DurationState is Unprobed or ProbeFailed,
// or Unreadable with a TIMEOUT as the last error (a slow mount is not a bad
// file; the same ceiling rule the book-grain loop applies). Rows that are
// settled without any action are counted and left alone: Unreadable for any
// other reason (until an explicit ResetDuration), no file path, and rows the
// user excluded from scanning (SkipScan: neither probed nor borrowed into).
// A row marked Missing is not looked at. Copies and books/itunes/** rows are
// included: probing is a header READ, and the write is a DB-only row update; no
// file is opened for writing, moved or touched.
//
// Limit counts rows that would be acted on (borrow, promote or probe). Settled
// rows are classified BEFORE the cap and never consume it: otherwise a library
// whose first N rows are unreadable would make a limited run examine the same N
// rows forever and never progress.
//
// Pass 1 is DB only: a sibling borrow (database.KnownDurationAtPath, the rule
// the scanner and folder-books share), then AcoustIDFingerprintDurationSec, the
// first source the book-grain loop uses. The donor index is built from the WHOLE
// library, never from the narrowed candidate set: the donor that settles a
// held folder-books group is the OTHER book's row at the same path, and a
// fileIds narrowing to the unknown rows would otherwise hide it and probe every
// file. The index holds positions into the one row slice the walk already has,
// not a second copy of every known row.
//
// Pass 2 runs ffprobe through registry.RunItems with Concurrency set EXPLICITLY
// (RunItems is sequential unless told otherwise). Rows that are the same file
// (same path, size and hash; an unknown hash groups only with unknown hashes)
// share ONE probe: a megarow has many rows at one path, and probing each would
// run ffprobe N times on the same bytes. Counts stay per row. Before the probe a
// single stat per group settles what needs no ffprobe at all: a file that is
// absent (a stale row; the common case on a library with many of them), or one
// whose on-disk size no longer matches the row, which is not the file the row
// describes. Outcomes are classified by bookfileaudio.ClassifyProbeError, the
// one classifier every duration writer shares: a file failure or timeout is an
// attempt on the row, an environment failure (ffprobe missing, file absent,
// permission, stale mount) records nothing.
//
// Writes. Every row goes through ModifyBookFileDeferAggregates rather than a new
// store method: it already reads the row under its stripe, hands a copy to the
// callback, writes through the compare-and-swap commit (re-running the callback
// on a fresh copy when a concurrent writer wins) and honours
// ErrSkipBookFileWrite, which is the whole RecordDurationProbe contract. It is
// also what recordSegmentProbeFailures uses, so the two cannot disagree. The
// deferral is the point: a book's aggregates are recomputed ONCE per book, and
// only for books where a Duration was set. A failure record moves nothing an
// aggregate reads.
//
// The recompute belongs to the item that finishes the book, not to the end of
// the run. Every row, whatever its pass and outcome, settles ONCE, right after
// its own write (or its decision not to write); the worker that settles a book's
// last row recomputes the book inside that same item, so a long probe pass does
// not leave measured books reading stale totals until the last file finishes, and
// nothing is owed to a point after the loop.
//
// That matters because the recompute is a write. Natively it goes through the
// run's gated writer, which refuses with tasks.ErrFenced once the run is
// canceled, timed out or abandoned, so a recompute that waited for "after the
// run" would never happen on exactly the runs that need it. There is no write
// outside the fence here: the final sweep below still runs on every exit path
// (HEAD's store is ungated, so a HEAD run recomputes the books of a cancelled
// run), but natively it is the net for a book whose item failed with the run
// still alive, and a book it cannot reach is reported by name (see
// unknownRowsRecompute.owed), never counted as done.
//
// A book that is cut mid-run is found again by a rerun, because the rerun
// re-plans from the store: a row is a candidate while it is unknown, and a cut
// book has at least one row that was not settled, i.e. not yet written (the
// native kind is ResumeDrop; it keeps no cursor for this grain, and needs
// none).
//
// THE RECOMPUTE IS OWED BY THE BOOK'S STATE, NOT BY THIS RUN'S WRITES. A book
// whose rows are measured but whose aggregate was never refreshed is owed a
// recompute, whichever run wrote those rows. A rerun of a cancelled run finds
// only the rows the cancel cut, and those may all end unwritten (the file is
// gone, the row changed, the probe failed) so that this run writes no measured
// row for the book at all; a rule of "recompute the books I wrote" never reaches
// it, and nothing else does. So the plan marks every candidate book that already
// has a measured row (newUnknownRowsRun's hasMeasured), and the book is
// recomputed when its last row settles, whatever that row's outcome.
//
// The same reasoning closes the in-run window. A book with rows in both passes
// is not finished until pass 2 is, so a cancel in pass 2 would leave its pass-1
// rows unreflected; that is the case above, and the state rule repairs it on the
// rerun. What the rerun cannot repair is a book whose rows are ALL measured (no
// candidate row is left, so the rerun never reaches it), and that is exactly the
// book whose last write succeeded and whose recompute was cut. So the book's
// last row, when the book is owed a recompute (the row measures, or an earlier
// row of the book did or already had), is written with
// ModifyBookFileReportingRecompute: ModifyBookFile's write, which recomputes the
// book inside the one gated write (there is no second write to cut), but which
// returns the recompute's error where ModifyBookFile only logs it. So a book
// whose closing recompute failed is a recompute failure exactly as one whose
// final-sweep RecomputeBookAggregates failed: it fails the run, is never counted
// in books_recomputed, and a fenced one is listed as owed.
//
// Dry run (the default) runs pass 1's decisions and reports what pass 2 would
// probe (would_probe) but does NOT run ffprobe or stat anything: a preview that
// shells out per file over a library-scale population is hours of wall clock
// that writes nothing. probed_known and probe_failed are therefore 0 in a dry
// run, and a stale row shows up as would_probe, not as an environment skip.

// durationModeUnknownRows is the Mode value that selects this row-grain run.
const durationModeUnknownRows = "unknownRows"

const (
	unknownRowsDefaultWorkers = 4
	unknownRowsMaxWorkers     = 16
	// unknownRowsBookReportCap bounds the per-book breakdown a dry run puts in
	// its result: the books with the most rows to act on come first.
	unknownRowsBookReportCap = 100
)

// unknownRowsProbe is the header read of pass 2: extractWithTimeout in
// production. A variable so a test can observe or interleave with a probe (prove
// two are in flight at once, change a row while its probe runs) while the shell
// stub still runs underneath. Only this mode uses it.
var unknownRowsProbe = extractWithTimeout

// unknownRowsConcurrency is the pass-2 pool size: workers clamped to [1, 16],
// 4 when unset. The same bound the book-grain loop applies to its ffprobe
// subprocesses.
func unknownRowsConcurrency(workers int) int {
	if workers < 1 {
		return unknownRowsDefaultWorkers
	}
	return min(workers, unknownRowsMaxWorkers)
}

// validateUnknownRowsParams rejects every param combination that would
// otherwise be silently misread: encoding/json drops a key it does not know, so
// fileIds without the mode would become a whole-library book-grain run that
// writes. raw is the params as sent: skipAgeDays has a non-zero default, so only
// the key's presence says the caller set it.
func validateUnknownRowsParams(p durationReextractParams, raw json.RawMessage) error {
	switch p.Mode {
	case "", durationModeUnknownRows:
	default:
		return fmt.Errorf("invalid params: mode %q is not recognised (the only mode is %q)", p.Mode, durationModeUnknownRows)
	}
	if p.Mode != durationModeUnknownRows {
		return fmt.Errorf("invalid params: fileIds / file_ids is only valid with mode=%q", durationModeUnknownRows)
	}
	if p.ZeroRowsOnly || p.ZeroRowsOnlySnake {
		return fmt.Errorf("invalid params: mode=%q and zeroRowsOnly are different runs; send one", durationModeUnknownRows)
	}
	// force, onlyMissingDuration and skipAgeDays steer the book-grain loop. Here
	// they would be accepted and do nothing, which reads as a safeguard that is
	// not there (an operator sending force or skipAgeDays expects rows to be
	// re-examined or skipped).
	if p.Force {
		return fmt.Errorf("invalid params: force has no effect with mode=%q (it is a book-grain flag); remove it", durationModeUnknownRows)
	}
	if p.OnlyMissingDuration {
		return fmt.Errorf("invalid params: onlyMissingDuration has no effect with mode=%q (every candidate row is unmeasured already); remove it", durationModeUnknownRows)
	}
	var keys map[string]json.RawMessage
	if len(raw) > 0 {
		_ = json.Unmarshal(raw, &keys) // already decoded once by the caller
	}
	if _, set := keys["skipAgeDays"]; set {
		return fmt.Errorf("invalid params: skipAgeDays has no effect with mode=%q (rows are not age-skipped); remove it", durationModeUnknownRows)
	}
	return nil
}

// UnknownRowsBookCounts is one book's share of a dry run. Its columns sum to
// Rows.
type UnknownRowsBookCounts struct {
	BookID                  string `json:"book_id"`
	Rows                    int    `json:"rows"`
	Borrowed                int    `json:"borrowed"`
	PromotedFromFingerprint int    `json:"promoted_from_fingerprint"`
	WouldProbe              int    `json:"would_probe"`
	SkippedUnreadable       int    `json:"skipped_unreadable"`
	SkippedNoPath           int    `json:"skipped_no_path"`
	SkippedUserExcluded     int    `json:"skipped_user_excluded"`
	SkippedBadPath          int    `json:"skipped_bad_path"`
	SkippedNotAudio         int    `json:"skipped_not_audio"`
}

// UnknownRowsResult is the op result of an unknownRows run.
//
// In an apply run, Scanned equals Borrowed + PromotedFromFingerprint +
// ProbedKnown + ProbeFailed + EnvironmentSkipped + SkippedChanged +
// SkippedUnreadable + SkippedNoPath + SkippedUserExcluded + SkippedBadPath +
// SkippedNotAudio + SkippedNotRegular + WriteErrors (a run that was cancelled
// has rows that reached none of them). In a dry run it equals Borrowed +
// PromotedFromFingerprint + WouldProbe + SkippedUnreadable + SkippedNoPath +
// SkippedUserExcluded + SkippedBadPath + SkippedNotAudio (the first two read
// "would be"; a dry run does not touch the disk, so it cannot see
// SkippedNotRegular and counts such a row as WouldProbe).
type UnknownRowsResult struct {
	DryRun bool `json:"dry_run"`
	// Scanned is the candidate rows examined: unmeasured rows, present, inside
	// the fileIds / bookIds narrowing, and (rows that would be acted on) up to
	// limit. Known and Missing rows are not in it.
	Scanned int `json:"scanned"`
	// Borrowed: took the known duration of a sibling row at the same path.
	Borrowed int `json:"borrowed"`
	// PromotedFromFingerprint: took AcoustIDFingerprintDurationSec.
	PromotedFromFingerprint int `json:"promoted_from_fingerprint"`
	// ProbedKnown: ffprobe measured it.
	ProbedKnown int `json:"probed_known"`
	// ProbeFailed: ffprobe ran on the present file and failed; one more attempt
	// was recorded on the row.
	ProbeFailed int `json:"probe_failed"`
	// EnvironmentSkipped: the probe could not run or the file could not be
	// reached (ffprobe missing, file absent, permission, stale mount). Nothing
	// was recorded.
	EnvironmentSkipped int `json:"environment_skipped"`
	// SkippedChanged: the row changed between the walk and the write (moved,
	// rewritten, marked missing, retired, excluded, measured by someone else),
	// is gone, or its file on disk no longer has the size the row records.
	SkippedChanged int `json:"skipped_changed"`
	// SkippedUnreadable: Unreadable for a reason other than a timeout.
	SkippedUnreadable int `json:"skipped_unreadable"`

	// ProbesRun is the ffprobe runs of pass 2 (apply only). It is at most
	// ProbedKnown + ProbeFailed + the rows skipped as changed after a probe: rows
	// that are the same file (same path, size and hash) share ONE probe, whose
	// outcome is applied to each of them, and a group whose file is absent or
	// changed on disk is never probed.
	ProbesRun int `json:"probes_run,omitempty"`
	// WouldProbe is the rows pass 2 would probe: a dry run only.
	WouldProbe int `json:"would_probe,omitempty"`
	// SkippedNoPath: the row has no file path.
	SkippedNoPath int `json:"skipped_no_path,omitempty"`
	// SkippedUserExcluded: the user excluded the row from scanning (SkipScan). It
	// is neither probed nor borrowed into.
	SkippedUserExcluded int `json:"skipped_user_excluded,omitempty"`
	// SkippedBadPath: the row's path is not absolute and clean
	// (library.CleanAbsolutePath refuses it), so it is never opened.
	SkippedBadPath int `json:"skipped_bad_path,omitempty"`
	// SkippedNotAudio: the row needs a probe but its extension is not one the
	// duration probe reads (audioext.DefaultSet), so no subprocess is started.
	SkippedNotAudio int `json:"skipped_not_audio,omitempty"`
	// SkippedNotRegular: the path is on disk but is a directory or another
	// special file, not a file a probe can read (apply only: it takes a stat).
	SkippedNotRegular int `json:"skipped_not_regular,omitempty"`
	// SkippedMissing: rows marked Missing that no mode looks at. Not in Scanned.
	SkippedMissing int `json:"skipped_missing,omitempty"`
	// NotFound: fileIds that match no book_file row (a row merged away since the
	// caller read it). Reported, never an error.
	NotFound int `json:"not_found,omitempty"`
	// WriteErrors: rows whose write failed. A write whose fsync failed is applied
	// but in doubt (database.ErrBookFileDurabilityUnknown): it is counted here,
	// not as a success, and its book is still recomputed.
	WriteErrors int `json:"write_errors,omitempty"`
	// BooksRecomputed: books whose aggregates were recomputed and the recompute
	// reported success, once each: by the book's last row's write
	// (ModifyBookFileReportingRecompute) or by an explicit RecomputeBookAggregates.
	BooksRecomputed int `json:"books_recomputed,omitempty"`

	// Books is the per-book breakdown, in a dry run only, the busiest
	// unknownRowsBookReportCap books first; BooksOmitted is the rest.
	Books        []UnknownRowsBookCounts `json:"books,omitempty"`
	BooksOmitted int                     `json:"books_omitted,omitempty"`
}

// unknownRowsCounters are the live counters of an apply run. They are written
// by worker goroutines and read by RunItems' Label closure (also a worker
// goroutine), so each is atomic.
type unknownRowsCounters struct {
	borrowed, promoted, probedKnown, probeFailed atomic.Int64
	envSkipped, changed, writeErrs               atomic.Int64
	notRegular                                   atomic.Int64
	// done counts items finished in the current pass, for the progress label.
	done atomic.Int64
	// probes counts ffprobe runs: one per (path, size, hash) group.
	probes atomic.Int64
}

type unknownRowSource int

const (
	srcBorrow unknownRowSource = iota
	srcFingerprint
	srcProbe
)

// unknownRowSettled is what the unknownRows mode does with one book_file row,
// the single rule both the mode's own walk and every caller that offers to start
// it (the folder-books holds' "Probe these files") read, so an offer names a row
// only when the run would not decline it for the reasons the row and the file
// can show (a hold whose action loops forever is the failure this prevents).
// The checks run in this order and the first that applies wins.
//
// What it cannot see is an outcome that depends on the world beyond the file's
// stat: ffprobe missing, a stale mount, or a file the process cannot open. Those
// are environment skips of the run, nothing is recorded, and a caller that wants
// to fail closed on them has to look itself (the folder-books fixer opens the
// file).
type unknownRowSettled int

const (
	// unknownRowActs: the mode borrows, promotes or probes the row.
	unknownRowActs unknownRowSettled = iota
	// unknownRowKnown: the row has a duration; there is nothing to do.
	unknownRowKnown
	// unknownRowMissing: flagged Missing. A library scan, not this mode, settles
	// whether the file is there.
	unknownRowMissing
	// unknownRowUnreadable: at the attempt ceiling for a reason that is not a
	// timeout; it stays unreadable until an explicit ResetDuration.
	unknownRowUnreadable
	unknownRowNoPath
	// unknownRowUserExcluded: the user excluded the file from scanning (SkipScan);
	// it is not probed and not borrowed into.
	unknownRowUserExcluded
	// unknownRowBadPath: the path is not absolute and clean, which the probe pass
	// refuses (library.CleanAbsolutePath) before it looks at the file.
	unknownRowBadPath
	// unknownRowNotAudio: the extension is not one mediainfo reads, so it returns
	// ErrUnsupportedFormat without starting a probe. The scanner admits the
	// configured SupportedExtensions, which can be wider.
	unknownRowNotAudio
	// unknownRowNotRegular: the path is on disk but is not a regular file. Decided
	// only when the caller has looked at the file.
	unknownRowNotRegular
	// unknownRowChanged: the file on disk is not the size the row records, so it
	// is not the file the row describes and a measurement would be about other
	// bytes. Decided only when the caller has looked at the file.
	unknownRowChanged
)

// unknownRowDisk is what a caller saw of the file at a row's path: its size and
// whether it is a regular file. A nil *unknownRowDisk means the caller has not
// looked (the walk decides nothing from the disk; the probe pass stats each file
// and asks again with this filled in).
type unknownRowDisk struct {
	Size    int64
	Regular bool
}

// unknownRowsAudioExts is the set of extensions the duration probe reads: the
// same set mediainfo.Extract checks (audioext.DefaultSet).
var unknownRowsAudioExts = audioext.DefaultSet()

// unknownRowPromotable reports whether pass 1 promotes r's fingerprint duration
// into its row, which it does without looking at the disk, the path or the
// extension.
func unknownRowPromotable(r database.BookFileCore) bool {
	return r.AcoustIDFingerprintDurationSec > 0 &&
		database.NormalizeDurationSec(r.FileSize, int(math.Round(r.AcoustIDFingerprintDurationSec))) > 0
}

// unknownRowVerdict classifies r. disk is what the caller saw of the file at r's
// path, nil when it has not looked.
//
// The path, extension and disk checks govern only a row that needs a PROBE: one
// the walk would borrow a sibling's duration into is acted on whatever its
// extension (the walk checks the borrow first), and one with a fingerprint
// duration is promoted without a disk look, so a size mismatch says nothing
// about it.
func unknownRowVerdict(r database.BookFileCore, disk *unknownRowDisk) unknownRowSettled {
	switch {
	case r.DurationState() == database.DurationKnown:
		return unknownRowKnown
	case r.Missing:
		return unknownRowMissing
	case r.DurationState() == database.DurationUnreadable && !database.IsDurationTimeoutError(r.Scan.DurationOK.LastError):
		return unknownRowUnreadable
	case r.FilePath == "":
		return unknownRowNoPath
	case r.SkipScan:
		return unknownRowUserExcluded
	case unknownRowPromotable(r):
		return unknownRowActs
	}
	path, err := library.CleanAbsolutePath(r.FilePath)
	switch {
	case err != nil:
		return unknownRowBadPath
	case !unknownRowsAudioExts[strings.ToLower(filepath.Ext(path))]:
		return unknownRowNotAudio
	case disk != nil && !disk.Regular:
		return unknownRowNotRegular
	case disk != nil && r.FileSize > 0 && disk.Size > 0 && disk.Size != r.FileSize:
		return unknownRowChanged
	}
	return unknownRowActs
}

// unknownRowActionable reports whether the unknownRows mode acts on r, given
// what the caller saw of the file (nil when it has not looked), and when it does
// not, why and what would settle it, in words a hold can show.
func unknownRowActionable(r database.BookFileCore, disk *unknownRowDisk) (ok bool, why string) {
	switch unknownRowVerdict(r, disk) {
	case unknownRowActs:
		return true, ""
	case unknownRowKnown:
		return false, "its duration is already known"
	case unknownRowMissing:
		return false, "the row is flagged missing although the file is on disk: a library scan refreshes the row"
	case unknownRowUnreadable:
		return false, "its probes failed to the attempt ceiling for a reason that is not a timeout: the row's duration " +
			"state needs an explicit reset before it is probed again"
	case unknownRowNoPath:
		return false, "the row has no file path"
	case unknownRowUserExcluded:
		return false, "the file is excluded from scanning (skip scan)"
	case unknownRowBadPath:
		return false, "the row's path is not an absolute, clean path, so the backfill will not open it"
	case unknownRowNotAudio:
		return false, fmt.Sprintf("its extension %q is not one the duration probe reads (the scanner admits it through the "+
			"configured supported extensions, the probe does not)", strings.ToLower(filepath.Ext(r.FilePath)))
	case unknownRowNotRegular:
		return false, "the path is not a regular file (a directory or special file): a library scan refreshes the row"
	case unknownRowChanged:
		return false, fmt.Sprintf("the file is %d bytes on disk but the row records %d: a library scan refreshes the row",
			disk.Size, r.FileSize)
	default:
		return false, "the backfill leaves this row alone"
	}
}

// unknownRowWork is one row's decided action. sec is the duration to write for
// srcBorrow / srcFingerprint; a srcProbe row is measured by pass 2.
type unknownRowWork struct {
	row database.BookFileCore
	sec int
	src unknownRowSource
}

// stillTheProbedRow reports whether cur is still the row the walk saw, in every
// respect a duration or a failure record depends on: not measured since, not
// marked missing, retired or excluded from scanning, same path, and the same
// bytes (hash and size: a failure of the OLD bytes says nothing about the new,
// and a borrowed duration was matched on size).
func stillTheProbedRow(cur *database.BookFile, seen database.BookFileCore) bool {
	return cur.Duration == nil && !cur.Missing && !cur.Retired && !cur.SkipScan &&
		cur.FilePath == seen.FilePath && cur.FileHash == seen.FileHash && cur.FileSize == seen.FileSize
}

// unknownRowModify is the row write writeUnknownRowVia goes through:
// ModifyBookFileDeferAggregates (the aggregate is the caller's) or
// ModifyBookFileReportingRecompute (the write recomputes the book's aggregates
// itself and returns that recompute's error).
type unknownRowModify func(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error)

// writeUnknownRowVia applies mutate to the stored row under its write lock, but
// only while the stored row is still the one the walk saw. wrote is false for a
// row that changed or vanished (the caller counts skipped_changed). The callback
// may run more than once for one row (a retried compare-and-swap), so each run
// starts from "not written", and mutate runs on the FRESH copy, never on the
// walked one: a failure's attempt count must grow from the stored count.
//
// A write whose fsync failed returns database.ErrBookFileDurabilityUnknown WITH
// wrote true: the row WAS written (bookFileApplied's contract: only its fsync is
// in doubt), so the caller counts the error and still recomputes the book. Any
// other error means nothing was written and wrote is false, whatever the last
// callback run saw. modify is either row write (unknownRowModify).
//
// A recomputing write whose row was written but whose recompute failed
// (database.ErrBookAggregatesStale) is NOT a write failure: wrote is true,
// writeErr is nil, and the recompute's error is returned apart as recomputeErr,
// for the caller to count as a recompute failure. When that same write's fsync
// was also in doubt, writeErr is the durability error and recomputeErr the stale
// one.
func writeUnknownRowVia(modify unknownRowModify, seen database.BookFileCore, mutate func(cur *database.BookFile) error) (wrote bool, writeErr, recomputeErr error) {
	got, err := modify(seen.BookID, seen.ID, func(cur *database.BookFile) error {
		wrote = false
		if !stillTheProbedRow(cur, seen) {
			return database.ErrSkipBookFileWrite
		}
		if err := mutate(cur); err != nil {
			return err
		}
		wrote = true
		return nil
	})
	if err != nil {
		if errors.Is(err, database.ErrBookAggregatesStale) {
			recomputeErr = err
			if !errors.Is(err, database.ErrBookFileDurabilityUnknown) {
				return wrote, nil, recomputeErr // applied; only the recompute failed
			}
			return wrote, err, recomputeErr
		}
		if errors.Is(err, database.ErrBookFileDurabilityUnknown) {
			return wrote, err, nil
		}
		return false, err, nil
	}
	if got == nil {
		return false, nil, nil // the row is gone, or no longer keyed under this book
	}
	return wrote, nil, nil
}

// unknownRowsRecompute owns the "recompute each measured book's aggregates once"
// rule. A book is touched when a Duration was set on one of its rows and claimed
// when its recompute starts; claiming is what makes "exactly once" hold however
// many paths (the worker that settled its last row, the end of pass 1, the final
// leftover sweep) reach it.
type unknownRowsRecompute struct {
	store unknownRowsStore
	// lockCtx is the run's context without its cancel: a recompute holds its
	// book (internal/booklock) and the final sweep runs after a cancel too.
	// Nil outside a run (tests): the hold then takes the scan lock only.
	lockCtx context.Context

	mu      sync.Mutex
	touched map[string]struct{}
	claimed map[string]struct{}

	// done counts recomputes that reported success (run, or the last row's write:
	// recomputedByWrite); failed counts those that did not.
	done, failed atomic.Int64
	firstErr     atomic.Pointer[error]

	// owed is the books whose recompute the gate refused (tasks.ErrFenced):
	// their rows are measured and their aggregates are stale.
	owedMu sync.Mutex
	owed   []string
}

func (r *unknownRowsRecompute) touch(bookID string) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.touched == nil {
		r.touched = map[string]struct{}{}
	}
	r.touched[bookID] = struct{}{}
}

func (r *unknownRowsRecompute) isTouched(bookID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	_, ok := r.touched[bookID]
	return ok
}

// pending returns, sorted, the touched books not yet claimed that keep accepts.
func (r *unknownRowsRecompute) pending(keep func(bookID string) bool) []string {
	r.mu.Lock()
	defer r.mu.Unlock()
	var out []string
	for id := range r.touched {
		if _, done := r.claimed[id]; done {
			continue
		}
		if keep == nil || keep(id) {
			out = append(out, id)
		}
	}
	sort.Strings(out)
	return out
}

// claim marks a book's recompute as taken and reports whether the caller took it.
func (r *unknownRowsRecompute) claim(bookID string) bool {
	r.mu.Lock()
	defer r.mu.Unlock()
	if _, done := r.claimed[bookID]; done {
		return false
	}
	if r.claimed == nil {
		r.claimed = map[string]struct{}{}
	}
	r.claimed[bookID] = struct{}{}
	return true
}

// recomputedByWrite records that a row write recomputed the book itself
// (ModifyBookFileReportingRecompute) and the recompute reported success, so no
// later path recomputes it again.
func (r *unknownRowsRecompute) recomputedByWrite(bookID string) {
	if r.claim(bookID) {
		r.done.Add(1)
	}
}

// recomputeFailedInWrite records that a row write was applied but its recompute
// failed (database.ErrBookAggregatesStale): the same accounting as a failed
// run(), and the book is claimed so no later path recomputes it again (the row
// is written, so a rerun does not plan it; a retry here would only be refused or
// fail the same way).
func (r *unknownRowsRecompute) recomputeFailedInWrite(bookID string, err error) {
	if r.claim(bookID) {
		r.fail(bookID, err)
	}
}

// fail counts one book's failed recompute: the run's error, and the book owed
// when the gate refused it.
func (r *unknownRowsRecompute) fail(bookID string, err error) {
	if errors.Is(err, tasks.ErrFenced) {
		r.owedMu.Lock()
		r.owed = append(r.owed, bookID)
		r.owedMu.Unlock()
	}
	r.failed.Add(1)
	e := fmt.Errorf("book %s: RecomputeBookAggregates: %w", bookID, err)
	r.firstErr.CompareAndSwap(nil, &e)
}

// run recomputes one book's aggregates, once: a second call for the same book is
// a no-op.
func (r *unknownRowsRecompute) run(bookID string) {
	if !r.claim(bookID) {
		return
	}
	release, lerr := booklock.Hold(ctxOrBackground(r.lockCtx), bookID)
	if lerr != nil {
		r.fail(bookID, fmt.Errorf("lock the book: %w", lerr))
		return
	}
	defer release()
	if err := r.store.RecomputeBookAggregates(bookID); err != nil {
		r.fail(bookID, err)
		return
	}
	r.done.Add(1)
}

// runAll recomputes ids over a bounded pool: the final sweep. It deliberately
// does NOT go through registry.RunItems, whose pause gate would block a sweep
// that runs after a cancelled run; an errgroup with SetLimit has no gate and no
// context to cancel. It is a net, not the mechanism: a book is normally
// recomputed by the item that settled its last row (settleNoWrite, writeRow).
func (r *unknownRowsRecompute) runAll(reporter sdk.Reporter, ids []string, workers int) {
	if len(ids) == 0 {
		return
	}
	var g errgroup.Group
	g.SetLimit(max(1, workers))
	for _, id := range ids {
		g.Go(func() error {
			defer registry.TouchLiveness(reporter)
			r.run(id)
			return nil
		})
	}
	_ = g.Wait()
}

// owedBooks returns, sorted, the books whose recompute was refused by the gate.
func (r *unknownRowsRecompute) owedBooks() []string {
	r.owedMu.Lock()
	defer r.owedMu.Unlock()
	out := append([]string(nil), r.owed...)
	sort.Strings(out)
	return out
}

func (r *unknownRowsRecompute) err() error {
	if p := r.firstErr.Load(); p != nil {
		return fmt.Errorf("unknownRows: %d book(s) failed their aggregate recompute, first: %w", r.failed.Load(), *p)
	}
	return nil
}

// unknownRowsStore is what the row walk reads and the recompute writes.
type unknownRowsStore interface {
	GetAllBookFilesCore() ([]database.BookFileCore, error)
	RecomputeBookAggregates(bookID string) error
}

func idSet(lists ...[]string) map[string]struct{} {
	var set map[string]struct{}
	for _, l := range lists {
		for _, id := range l {
			if id == "" {
				continue
			}
			if set == nil {
				set = map[string]struct{}{}
			}
			set[id] = struct{}{}
		}
	}
	return set
}

// unknownRowsRun is the state of one apply run's two passes.
type unknownRowsRun struct {
	// writer is the run's store writer. A run's is a heldUnknownRowsWriter, so
	// each row is written with its book held (internal/booklock).
	writer unknownRowsWriter
	ctr    unknownRowsCounters
	warns  *readWarnLimiter
	books  *unknownRowsRecompute
	// progress holds, per book, how far its rows are. The map is built before pass
	// 1 and never written again (only the state inside changes), so workers read
	// it without a lock. A book is absent when it has no row to act on.
	progress map[string]*unknownRowsBookProgress
}

// unknownRowsBookProgress tracks one book's rows through both passes so that
// exactly one worker, the book's closer, finishes the book. A row BEGINS when its
// item decides its outcome (just before its write, or when it is left alone), and
// the closer is the row that begins last. The closer waits until every other
// row's write has returned, then recomputes the book: the recompute is therefore
// never ahead of a sibling's write, however the pool interleaves the rows.
// Waiting cannot deadlock: a write in flight depends on nothing the closer holds,
// and a row that has not begun does not exist as far as the closer is concerned
// (the closer is the last to begin).
type unknownRowsBookProgress struct {
	mu      sync.Mutex
	idle    *sync.Cond
	unbegun int // rows whose item has not yet reached its outcome
	writing int // writes begun and not yet returned
}

func (b *unknownRowsBookProgress) begin(write bool) (closer bool) {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.unbegun--
	if b.unbegun == 0 {
		for b.writing > 0 {
			b.idle.Wait()
		}
		return true
	}
	if write {
		b.writing++
	}
	return false
}

func (b *unknownRowsBookProgress) end() {
	b.mu.Lock()
	defer b.mu.Unlock()
	if b.writing--; b.writing == 0 {
		b.idle.Broadcast()
	}
}

// newUnknownRowsRun plans the run's per-book progress. hasMeasured is the set of
// books that already have a measured row in the store (read before the run
// changes anything): such a book is owed a recompute whatever this run writes, so
// it is marked here and recomputed when its last row settles (see the header
// comment, "the recompute is owed by the book's state").
func newUnknownRowsRun(writer unknownRowsWriter, store unknownRowsStore, pass1, pass2 []unknownRowWork, hasMeasured map[string]struct{}) *unknownRowsRun {
	r := &unknownRowsRun{
		writer:   writer,
		warns:    &readWarnLimiter{},
		books:    &unknownRowsRecompute{store: store},
		progress: map[string]*unknownRowsBookProgress{},
	}
	for _, rows := range [][]unknownRowWork{pass1, pass2} {
		for _, w := range rows {
			b := r.progress[w.row.BookID]
			if b == nil {
				b = &unknownRowsBookProgress{}
				b.idle = sync.NewCond(&b.mu)
				r.progress[w.row.BookID] = b
			}
			b.unbegun++
		}
	}
	for id := range r.progress {
		if _, ok := hasMeasured[id]; ok {
			r.books.touch(id)
		}
	}
	return r
}

// recordWrite counts one write's outcome. counter is bumped only when the row
// was written cleanly; measured says a Duration was set (its book is recomputed).
func (r *unknownRowsRun) recordWrite(w unknownRowWork, wrote bool, wErr error, counter *atomic.Int64, measured bool) {
	switch {
	case wErr != nil:
		r.ctr.writeErrs.Add(1)
		if r.warns.allow() {
			durLog.Warn("duration-backfill unknownRows: book %s file %s: write failed: %s",
				logger.SanitizeLogValue(w.row.BookID), logger.SanitizeLogValue(w.row.ID), logger.SanitizeLogValue(wErr.Error()))
		}
		// A write whose fsync failed was still applied: the row carries the
		// duration, so the aggregates must follow it even though the row is
		// counted as an error.
		if wrote && measured {
			r.books.touch(w.row.BookID)
		}
	case !wrote:
		r.ctr.changed.Add(1)
	default:
		counter.Add(1)
		if measured {
			r.books.touch(w.row.BookID)
		}
	}
}

// settleNoWrite is called once per row, of either pass, that is deliberately left
// alone (no write), in the item that decided it. If it is the book's last row the
// book is recomputed right then, when the book is owed one (a measured row, from
// this run or an earlier one: unknownRowsBookProgress). A row whose item was cut
// (the run's context ended first) never settles: it was not written either, so it
// is still a candidate on a rerun.
func (r *unknownRowsRun) settleNoWrite(bookID string) {
	b := r.progress[bookID]
	if b == nil {
		return
	}
	if b.begin(false) {
		r.closeBook(bookID)
	}
}

// closeBook recomputes a book whose last row has settled, when it is owed one.
func (r *unknownRowsRun) closeBook(bookID string) {
	if r.books.isTouched(bookID) {
		r.books.run(bookID)
	}
}

// writeRow writes one row of either pass and settles it, in the same item. The
// row that closes its book, when the book is owed a recompute (the row measures,
// or the book is already touched: an earlier row measured, or the plan found a
// measured row), is written with ModifyBookFileReportingRecompute, which
// recomputes the book inside the write: one gated write, so a cancel cannot fall
// between the row and the recompute, and a failed recompute comes back as an
// error (recomputeFailedInWrite) rather than a log line. That holds for a failure record too (a probe failure at the attempt
// ceiling), which would otherwise leave an Unreadable row that no rerun plans.
// Every other row defers the aggregate. When the closing row is not written
// (skipped, failed), the book is recomputed afterwards if it is owed one.
func (r *unknownRowsRun) writeRow(w unknownRowWork, counter *atomic.Int64, measured bool, mutate func(cur *database.BookFile) error) {
	b := r.progress[w.row.BookID]
	closer := b != nil && b.begin(true)
	if b != nil && !closer {
		defer b.end() // after recordWrite below: the closer waits for this write to be recorded
	}
	modify := r.writer.ModifyBookFileDeferAggregates
	recomputes := closer && (measured || r.books.isTouched(w.row.BookID))
	if recomputes {
		modify = r.writer.ModifyBookFileReportingRecompute
	}
	// In a run the writer holds the row's book for the write alone
	// (heldUnknownRowsWriter): taken after begin (a closer waits there for its
	// siblings' writes, which take this same hold) and released before the book
	// is closed below (closeBook holds the book itself).
	wrote, wErr, rcErr := writeUnknownRowVia(modify, w.row, mutate)
	r.recordWrite(w, wrote, wErr, counter, measured)
	switch {
	case !closer:
	case errors.Is(wErr, tasks.ErrFenced):
		// The run ended: this row is cut, not settled. Recomputing the book would
		// only be refused too; a rerun finds the row, and its book (owed by state)
		// is recomputed when that rerun settles it.
	case recomputes && wrote && rcErr != nil:
		r.books.recomputeFailedInWrite(w.row.BookID, rcErr)
	case recomputes && wrote:
		r.books.recomputedByWrite(w.row.BookID)
	default:
		r.closeBook(w.row.BookID)
	}
}

// t6g4RunUnknownRowsBackfill is the unknown-rows backfill with its four reaches
// outside the row walk passed in, so HEAD's shell and the native kind run the
// one implementation: writer (nil when the store lacks the deferred row write or
// the reporting recompute write), each (the pool runner), setResult (persists the
// op result) and the store, whose RecomputeBookAggregates is the recompute's
// write.
func (p *Plugin) t6g4RunUnknownRowsBackfill(ctx context.Context, store unknownRowsStore, writer unknownRowsWriter,
	each t6g4EachFn, setResult func(UnknownRowsResult) error, params durationReextractParams,
	dryRun bool, reporter sdk.Reporter) error {
	workers := unknownRowsConcurrency(params.Workers)
	res := UnknownRowsResult{DryRun: dryRun}

	all, err := store.GetAllBookFilesCore()
	if err != nil {
		return fmt.Errorf("unknownRows: read book files: %w", err)
	}

	fileSet := idSet(params.FileIDs, params.FileIDsSnake)
	bookSet := idSet(params.BookIDs, params.BookIDsSnake)

	// donorIdx indexes the WHOLE library by path (rows that could lend a
	// duration), before any narrowing. It holds positions into all, so the index
	// costs an int per known row rather than a second copy of the row.
	donorIdx := make(map[string][]int)
	var cand []int
	seenFile := make(map[string]struct{}, len(fileSet))
	for i := range all {
		r := &all[i]
		if _, known := r.DurationSec(); known && !r.Missing && r.FilePath != "" {
			donorIdx[r.FilePath] = append(donorIdx[r.FilePath], i)
		}
		if _, ok := fileSet[r.ID]; ok {
			seenFile[r.ID] = struct{}{}
		}
		if fileSet != nil {
			if _, ok := fileSet[r.ID]; !ok {
				continue
			}
		}
		if bookSet != nil {
			if _, ok := bookSet[r.BookID]; !ok {
				continue
			}
		}
		switch unknownRowVerdict(*r, nil) {
		case unknownRowKnown:
			continue
		case unknownRowMissing:
			res.SkippedMissing++
			continue
		}
		cand = append(cand, i)
	}
	res.NotFound = len(fileSet) - len(seenFile)

	sort.Slice(cand, func(x, y int) bool {
		a, b := &all[cand[x]], &all[cand[y]]
		if a.BookID != b.BookID {
			return a.BookID < b.BookID
		}
		if a.FilePath != b.FilePath {
			return a.FilePath < b.FilePath
		}
		return a.ID < b.ID
	})

	// donorRows adapts the index to database.KnownDurationAtPath, the one shared
	// borrow rule. A path's rows are copied once, on first use, so only the paths
	// a candidate actually sits at are ever materialised.
	donorCache := map[string][]database.BookFileCore{}
	donorRows := func(path string) []database.BookFileCore {
		idx := donorIdx[path]
		if len(idx) == 0 {
			return nil
		}
		if rows, ok := donorCache[path]; ok {
			return rows
		}
		rows := make([]database.BookFileCore, 0, len(idx))
		for _, j := range idx {
			rows = append(rows, all[j])
		}
		donorCache[path] = rows
		return rows
	}

	// Pass 1 decisions: pure DB, in memory.
	var (
		pass1  []unknownRowWork
		pass2  []unknownRowWork
		perBkt = map[string]*UnknownRowsBookCounts{}
	)
	book := func(id string) *UnknownRowsBookCounts {
		c := perBkt[id]
		if c == nil {
			c = &UnknownRowsBookCounts{BookID: id}
			perBkt[id] = c
		}
		c.Rows++
		return c
	}
	actionable := 0
	for _, i := range cand {
		r := all[i]
		// The disk is looked at in the probe pass (probeGroup), per file: nothing
		// of it is known here.
		verdict := unknownRowVerdict(r, nil)
		// A sibling's duration is borrowed whatever the row's path or extension:
		// those verdicts are for a row that would need a probe.
		borrowSec := 0
		if verdict == unknownRowBadPath || verdict == unknownRowNotAudio {
			if borrowSec = database.KnownDurationAtPath(donorRows(r.FilePath), r.FileSize, r.FileHash); borrowSec > 0 {
				verdict = unknownRowActs
			}
		}
		// Settled rows take no action, so they never spend the limit; only a row
		// that would be borrowed, promoted or probed does.
		if verdict == unknownRowActs && params.Limit > 0 && actionable >= params.Limit {
			continue
		}
		res.Scanned++
		bc := book(r.BookID)
		switch verdict {
		case unknownRowUnreadable:
			res.SkippedUnreadable++
			bc.SkippedUnreadable++
			continue
		case unknownRowNoPath:
			res.SkippedNoPath++
			bc.SkippedNoPath++
			continue
		case unknownRowUserExcluded:
			res.SkippedUserExcluded++
			bc.SkippedUserExcluded++
			continue
		case unknownRowBadPath:
			res.SkippedBadPath++
			bc.SkippedBadPath++
			continue
		case unknownRowNotAudio:
			res.SkippedNotAudio++
			bc.SkippedNotAudio++
			continue
		}
		actionable++
		if borrowSec == 0 {
			borrowSec = database.KnownDurationAtPath(donorRows(r.FilePath), r.FileSize, r.FileHash)
		}
		if borrowSec > 0 {
			pass1 = append(pass1, unknownRowWork{row: r, sec: borrowSec, src: srcBorrow})
			bc.Borrowed++
			continue
		}
		if unknownRowPromotable(r) {
			sec := database.NormalizeDurationSec(r.FileSize, int(math.Round(r.AcoustIDFingerprintDurationSec)))
			pass1 = append(pass1, unknownRowWork{row: r, sec: sec, src: srcFingerprint})
			bc.PromotedFromFingerprint++
			continue
		}
		pass2 = append(pass2, unknownRowWork{row: r, src: srcProbe})
		bc.WouldProbe++
	}
	// The recompute is owed by a book's state, not by this run's writes: a book
	// the run will act on that already has a measured row is owed one even if every
	// row this run reaches ends unwritten (see the header comment). Read from the
	// whole-library rows, before the run changes anything.
	var hasMeasured map[string]struct{}
	if !dryRun {
		acting := map[string]struct{}{}
		for _, rows := range [][]unknownRowWork{pass1, pass2} {
			for _, w := range rows {
				acting[w.row.BookID] = struct{}{}
			}
		}
		hasMeasured = map[string]struct{}{}
		for i := range all {
			if _, ok := acting[all[i].BookID]; !ok {
				continue
			}
			if _, known := all[i].DurationSec(); known {
				hasMeasured[all[i].BookID] = struct{}{}
			}
		}
	}
	// The decisions hold copies of what they need.
	all, cand, donorIdx, donorCache = nil, nil, nil, nil

	if dryRun {
		return finishUnknownRowsDryRun(reporter, setResult, res, pass1, pass2, perBkt)
	}

	if len(pass1)+len(pass2) > 0 && writer == nil {
		return fmt.Errorf("unknownRows: the store cannot defer aggregates and report a book's recompute, so nothing was written")
	}
	run := newUnknownRowsRun(heldUnknownRowsWriter{ctx: ctx, w: writer}, store, pass1, pass2, hasMeasured)
	run.books.lockCtx = context.WithoutCancel(ctx)

	// Every book is recomputed by the item that settles its last row; the sweep
	// below runs on every exit path and is the net for a book whose item failed.
	runErr := func() error {
		if err := t6g4UnknownRowsPool(ctx, each, reporter, workers, &run.ctr, pass1, "borrowing/promoting", func(_ context.Context, w unknownRowWork) error {
			counter := &run.ctr.borrowed
			if w.src == srcFingerprint {
				counter = &run.ctr.promoted
			}
			run.writeRow(w, counter, true, func(cur *database.BookFile) error {
				return cur.SetMeasuredDuration(w.sec)
			})
			return nil
		}); err != nil {
			return err
		}
		return t6g4UnknownRowsPool(ctx, each, reporter, workers, &run.ctr, groupProbeRows(pass2), "probing", run.probeGroup)
	}()

	run.books.runAll(reporter, run.books.pending(nil), workers)
	if owed := run.books.owedBooks(); len(owed) > 0 {
		shown := owed[:min(len(owed), 5)]
		for i := range shown {
			shown[i] = logger.SanitizeLogValue(shown[i])
		}
		durLog.Warn("duration-backfill unknownRows: %d book(s) have a stale aggregate, because the run was fenced before their recompute (first %d: %s); a rerun recomputes a book that still has an unmeasured row, and a book-grain duration-backfill run with force recomputes any other",
			len(owed), len(shown), strings.Join(shown, ", "))
	}
	rcErr := run.books.err()
	res.BooksRecomputed = int(run.books.done.Load())

	res.Borrowed = int(run.ctr.borrowed.Load())
	res.PromotedFromFingerprint = int(run.ctr.promoted.Load())
	res.ProbedKnown = int(run.ctr.probedKnown.Load())
	res.ProbeFailed = int(run.ctr.probeFailed.Load())
	res.EnvironmentSkipped = int(run.ctr.envSkipped.Load())
	res.SkippedChanged = int(run.ctr.changed.Load())
	res.SkippedNotRegular = int(run.ctr.notRegular.Load())
	res.WriteErrors = int(run.ctr.writeErrs.Load())
	res.ProbesRun = int(run.ctr.probes.Load())
	if n := run.warns.suppressed(); n > 0 {
		durLog.Warn("duration-backfill unknownRows: %d further warnings suppressed after the first %d; see the counts in the result", n, readWarnLimit)
	}

	summary := unknownRowsSummary(res)
	_ = reporter.Log(slog.LevelInfo, summary)
	_ = reporter.UpdateProgress(res.Scanned, max(res.Scanned, 1), summary)
	setErr := setResult(res)
	switch {
	case runErr != nil:
		return runErr
	case rcErr != nil:
		return rcErr
	case setErr != nil:
		return fmt.Errorf("unknownRows: persist result: %w", setErr)
	}
	return nil
}

// t6g4UnknownRowsPool runs fn over items through any loop runner (each is HEAD's
// registry.RunItems or the native tasks.RunItems) with the pool size set
// EXPLICITLY (RunItems is sequential by default). Each item checks ctx first and
// stamps liveness when done. Label runs inside the worker goroutines, so every
// counter it reads is atomic.
func t6g4UnknownRowsPool[T any](ctx context.Context, each t6g4EachFn, reporter sdk.Reporter, workers int, ctr *unknownRowsCounters,
	items []T, name string, fn func(context.Context, T) error) error {
	ctr.done.Store(0)
	total := len(items)
	return each(ctx, total, t6g4EachOpts{
		Concurrency: workers,
		Reason:      "the run's workers parameter, clamped to [1, unknownRowsMaxWorkers] by unknownRowsConcurrency",
		Collect:     true,
		Label: func(i, _ int) string {
			return fmt.Sprintf("%s %d/%d (measured=%d failed=%d env-skipped=%d changed=%d write-err=%d probes=%d)",
				name, ctr.done.Load(), total,
				ctr.borrowed.Load()+ctr.promoted.Load()+ctr.probedKnown.Load(), ctr.probeFailed.Load(),
				ctr.envSkipped.Load(), ctr.changed.Load(), ctr.writeErrs.Load(), ctr.probes.Load())
		},
	}, func(ctx context.Context, i int) error {
		if err := ctx.Err(); err != nil {
			return err
		}
		defer func() {
			ctr.done.Add(1)
			registry.TouchLiveness(reporter)
		}()
		return fn(ctx, items[i])
	})
}

// probeGroupKey identifies one file for probing: rows at the same path with the
// same size and the same hash are the same bytes, so one probe answers for all.
// An unknown hash ("") is a key of its own: such a row groups only with other
// unknown-hash rows at that path and size, never with a row whose hash is known,
// and rows with differing known hashes never share a group.
type probeGroupKey struct {
	path string
	size int64
	hash string
}

// groupProbeRows partitions rows by probeGroupKey, in first-seen order.
func groupProbeRows(rows []unknownRowWork) [][]unknownRowWork {
	index := map[probeGroupKey]int{}
	var groups [][]unknownRowWork
	for _, w := range rows {
		k := probeGroupKey{w.row.FilePath, w.row.FileSize, w.row.FileHash}
		i, ok := index[k]
		if !ok {
			i = len(groups)
			index[k] = i
			groups = append(groups, nil)
		}
		groups[i] = append(groups[i], w)
	}
	return groups
}

// settleGroup settles every row of a group whose outcome is final without a write.
func (r *unknownRowsRun) settleGroup(group []unknownRowWork) {
	for _, w := range group {
		r.settleNoWrite(w.row.BookID)
	}
}

// skipGroupEnvironment records that a whole group was left alone for a reason
// that says nothing about the file's bytes: nothing is written to any row.
func (r *unknownRowsRun) skipGroupEnvironment(group []unknownRowWork) {
	r.ctr.envSkipped.Add(int64(len(group)))
	r.settleGroup(group)
}

// probeGroup is pass 2 for one group of rows that are the same file
// (probeGroupKey): at most ONE header probe, then the outcome applied to every
// row. Each row settles (settleNoWrite, writeRow) as soon as its own outcome is final, not
// when the group ends, so a book whose last row is in this group is recomputed
// before a cancel can cut the group's later rows; a row the cancel cuts is not
// settled and, not being written, is still a candidate on a rerun. Each row's write has its own precondition (writeUnknownRowVia), so a row that
// changed underneath is skipped and its siblings still get the result. Counts
// stay per row.
//
// One stat per group runs first. A file that is absent is a stale row, not a bad
// file, and starting an ffprobe process to learn that is the cost this avoids; a
// file whose size no longer matches the row is not the file the row describes,
// so a duration measured from it (or a failure recorded against the row) would
// be about other bytes; a path that is a directory or special file is left
// alone and counted under its own reason (SkippedNotRegular). Both of those
// decisions are unknownRowVerdict's, so the folder-books holds read them too.
func (r *unknownRowsRun) probeGroup(ctx context.Context, group []unknownRowWork) error {
	first := group[0]
	path, pathErr := library.CleanAbsolutePath(first.row.FilePath)
	if pathErr != nil {
		r.skipGroupEnvironment(group)
		if r.warns.allow() {
			durLog.Warn("duration-backfill unknownRows: book %s file %s (+%d row(s) at the same path): path cannot be probed: %s; rows left unprobed",
				logger.SanitizeLogValue(first.row.BookID), logger.SanitizeLogValue(first.row.ID), len(group)-1, logger.SanitizeLogValue(pathErr.Error()))
		}
		return nil
	}
	fi, statErr := os.Stat(path)
	switch {
	case statErr != nil && errors.Is(statErr, fs.ErrNotExist):
		// A stale row: the common case on a library with many of them, so it is
		// Debug (the count is in the result), not a warning per file.
		r.skipGroupEnvironment(group)
		durLog.Debug("duration-backfill unknownRows: book %s file %s (+%d row(s) at the same path): file is absent; not probed",
			logger.SanitizeLogValue(first.row.BookID), logger.SanitizeLogValue(first.row.ID), len(group)-1)
		return nil
	case statErr != nil:
		r.skipGroupEnvironment(group)
		if r.warns.allow() {
			durLog.Warn("duration-backfill unknownRows: book %s file %s (+%d row(s) at the same path): file cannot be examined: %s; rows left unprobed",
				logger.SanitizeLogValue(first.row.BookID), logger.SanitizeLogValue(first.row.ID), len(group)-1, logger.SanitizeLogValue(statErr.Error()))
		}
		return nil
	}
	// The shared verdict, now that the file has been looked at: a path that is
	// not a regular file, or one whose size is no longer the row's.
	switch unknownRowVerdict(first.row, &unknownRowDisk{Size: fi.Size(), Regular: fi.Mode().IsRegular()}) {
	case unknownRowNotRegular:
		r.ctr.notRegular.Add(int64(len(group)))
		r.settleGroup(group)
		if r.warns.allow() {
			durLog.Warn("duration-backfill unknownRows: book %s file %s (+%d row(s) at the same path): not a regular file; rows left unprobed",
				logger.SanitizeLogValue(first.row.BookID), logger.SanitizeLogValue(first.row.ID), len(group)-1)
		}
		return nil
	case unknownRowChanged:
		r.ctr.changed.Add(int64(len(group)))
		r.settleGroup(group)
		if r.warns.allow() {
			durLog.Warn("duration-backfill unknownRows: book %s file %s (+%d row(s) at the same path): file is %d bytes on disk but the row records %d; not probed",
				logger.SanitizeLogValue(first.row.BookID), logger.SanitizeLogValue(first.row.ID), len(group)-1, fi.Size(), first.row.FileSize)
		}
		return nil
	}

	r.ctr.probes.Add(1)
	info, mErr := unknownRowsProbe(ctx, path)
	if err := ctx.Err(); err != nil {
		return err // a cancelled probe says nothing about the file
	}
	pErr := bookfileaudio.ProbeError(info, mErr)
	if pErr == nil {
		sec := database.NormalizeDurationSec(first.row.FileSize, info.Duration)
		for _, w := range group {
			if err := ctx.Err(); err != nil {
				return err
			}
			r.writeRow(w, &r.ctr.probedKnown, true, func(cur *database.BookFile) error {
				return cur.SetMeasuredDuration(sec)
			})
		}
		return nil
	}
	kind, msg := bookfileaudio.ClassifyProbeError(pErr)
	if !kind.CountsAsAttempt() {
		// Says nothing about the file: record nothing.
		r.skipGroupEnvironment(group)
		if kind == bookfileaudio.FailureAbsent {
			durLog.Debug("duration-backfill unknownRows: book %s file %s (+%d row(s) at the same path): file vanished before the probe; rows left unprobed",
				logger.SanitizeLogValue(first.row.BookID), logger.SanitizeLogValue(first.row.ID), len(group)-1)
		} else if r.warns.allow() {
			durLog.Warn("duration-backfill unknownRows: book %s file %s (+%d row(s) at the same path): probe could not run (%s): %s; rows left unprobed",
				logger.SanitizeLogValue(first.row.BookID), logger.SanitizeLogValue(first.row.ID), len(group)-1, kind, logger.SanitizeLogValue(msg))
		}
		return nil
	}
	for _, w := range group {
		if err := ctx.Err(); err != nil {
			return err
		}
		r.writeRow(w, &r.ctr.probeFailed, false, func(cur *database.BookFile) error {
			cur.RecordDurationProbeFailure(msg)
			return nil
		})
	}
	return nil
}

func finishUnknownRowsDryRun(reporter sdk.Reporter, setResult func(UnknownRowsResult) error, res UnknownRowsResult, pass1, pass2 []unknownRowWork,
	perBook map[string]*UnknownRowsBookCounts) error {
	for _, w := range pass1 {
		if w.src == srcBorrow {
			res.Borrowed++
		} else {
			res.PromotedFromFingerprint++
		}
	}
	res.WouldProbe = len(pass2)

	books := make([]UnknownRowsBookCounts, 0, len(perBook))
	for _, c := range perBook {
		books = append(books, *c)
	}
	sort.Slice(books, func(i, j int) bool {
		if books[i].Rows != books[j].Rows {
			return books[i].Rows > books[j].Rows
		}
		return books[i].BookID < books[j].BookID
	})
	if len(books) > unknownRowsBookReportCap {
		res.BooksOmitted = len(books) - unknownRowsBookReportCap
		books = books[:unknownRowsBookReportCap]
	}
	res.Books = books

	summary := unknownRowsSummary(res)
	_ = reporter.Log(slog.LevelInfo, summary)
	_ = reporter.UpdateProgress(res.Scanned, max(res.Scanned, 1), summary)
	if err := setResult(res); err != nil {
		return fmt.Errorf("unknownRows: persist result: %w", err)
	}
	return nil
}

func unknownRowsSummary(r UnknownRowsResult) string {
	if r.DryRun {
		return fmt.Sprintf("DRY RUN unknownRows: scanned=%d would-borrow=%d would-promote-from-fingerprint=%d would-probe=%d skipped-unreadable=%d skipped-no-path=%d skipped-user-excluded=%d skipped-bad-path=%d skipped-not-audio=%d skipped-missing=%d not-found=%d (ffprobe is not run in a dry run)",
			r.Scanned, r.Borrowed, r.PromotedFromFingerprint, r.WouldProbe, r.SkippedUnreadable, r.SkippedNoPath, r.SkippedUserExcluded, r.SkippedBadPath, r.SkippedNotAudio, r.SkippedMissing, r.NotFound)
	}
	return fmt.Sprintf("unknownRows: scanned=%d borrowed=%d promoted_from_fingerprint=%d probed_known=%d probe_failed=%d environment_skipped=%d skipped_changed=%d skipped_unreadable=%d skipped_no_path=%d skipped_user_excluded=%d skipped_bad_path=%d skipped_not_audio=%d skipped_not_regular=%d skipped_missing=%d not_found=%d write_errors=%d books_recomputed=%d",
		r.Scanned, r.Borrowed, r.PromotedFromFingerprint, r.ProbedKnown, r.ProbeFailed, r.EnvironmentSkipped, r.SkippedChanged,
		r.SkippedUnreadable, r.SkippedNoPath, r.SkippedUserExcluded, r.SkippedBadPath, r.SkippedNotAudio, r.SkippedNotRegular, r.SkippedMissing, r.NotFound, r.WriteErrors, r.BooksRecomputed)
}

// heldUnknownRowsWriter writes each row with its book held (internal/booklock)
// for the write alone, so the scan and other writers of the book wait only for
// that write. Rows of one book are written one at a time; rows of different
// books are not held up. A lock that cannot be taken (the run ended) is the
// write's error.
type heldUnknownRowsWriter struct {
	ctx context.Context
	w   unknownRowsWriter
}

func (h heldUnknownRowsWriter) ModifyBookFileDeferAggregates(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	release, err := booklock.Hold(ctxOrBackground(h.ctx), bookID)
	if err != nil {
		return nil, fmt.Errorf("lock the row's book: %w", err)
	}
	defer release()
	return h.w.ModifyBookFileDeferAggregates(bookID, fileID, fn)
}

func (h heldUnknownRowsWriter) ModifyBookFileReportingRecompute(bookID, fileID string, fn func(*database.BookFile) error) (*database.BookFile, error) {
	release, err := booklock.Hold(ctxOrBackground(h.ctx), bookID)
	if err != nil {
		return nil, fmt.Errorf("lock the row's book: %w", err)
	}
	defer release()
	return h.w.ModifyBookFileReportingRecompute(bookID, fileID, fn)
}

// ctxOrBackground is ctx, or context.Background when ctx is nil.
func ctxOrBackground(ctx context.Context) context.Context {
	if ctx == nil {
		return context.Background()
	}
	return ctx
}

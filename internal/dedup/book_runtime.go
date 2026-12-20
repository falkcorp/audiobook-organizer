// file: internal/dedup/book_runtime.go
// guid: 1c5335bc-2f9e-4f1a-829a-f8ed1a96ebc5

package dedup

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// bookRuntimeMemo caches canonical runtimes for ONE call (a candidate
// upsert's two gates, one checkDurationMatch). GetBookFiles is a Pebble range
// scan plus a JSON decode per row, and within one call several gates want
// the same book's runtime. It is never shared across calls or installed on
// the engine: nothing cheap tells a cache that a book's rows changed —
// RecomputeBookAggregates moves UpdatedAt only when the sum or size changes,
// so flipping a missing flag or adding a row with no duration leaves it
// still. Only the small BookRuntime and the row count are kept.
type bookRuntimeMemo struct {
	mu    sync.Mutex
	byID  map[string]memoEntry
	reads atomic.Int64 // GetBookFiles calls made through the memo (for tests/logs)
}

type memoEntry struct {
	updatedAt time.Time
	rt        database.BookRuntime
	rows      int
	hashes    map[string]struct{}
	err       error
}

func newBookRuntimeMemo() *bookRuntimeMemo {
	return &bookRuntimeMemo{byID: make(map[string]memoEntry)}
}

// runtimeAndRows is the canonical runtime of book and its file-row count.
// ok is false when the rows could not be read (the runtime is then unknown).
func runtimeAndRows(store database.BookFilesGetter, memo *bookRuntimeMemo, book *database.Book) (database.BookRuntime, int, bool) {
	var stamp time.Time
	if book.UpdatedAt != nil {
		stamp = *book.UpdatedAt
	}
	if memo != nil {
		memo.mu.Lock()
		e, hit := memo.byID[book.ID]
		memo.mu.Unlock()
		if hit && e.updatedAt.Equal(stamp) {
			return e.rt, e.rows, e.err == nil
		}
	}
	var (
		files []database.BookFile
		err   error
	)
	if store == nil {
		err = errNoRuntimeStore
	} else {
		files, err = store.GetBookFiles(book.ID)
		if memo != nil {
			memo.reads.Add(1)
		}
	}
	rt, rows, _ := runtimeFromFiles(book, files, err)
	if memo != nil {
		var hashes map[string]struct{}
		if err == nil {
			hashes = bookContentHashes(book, files)
		}
		memo.mu.Lock()
		memo.byID[book.ID] = memoEntry{updatedAt: stamp, rt: rt, rows: rows, hashes: hashes, err: err}
		memo.mu.Unlock()
	}
	return rt, rows, err == nil
}

var errNoRuntimeStore = errors.New("no book file store")

// contentHashesMemo is book's content-hash set (bookContentHashes) from the
// rows runtimeAndRows read into memo, reading them now if it has not. nil
// when the rows could not be read or there is no memo.
func contentHashesMemo(store database.BookFilesGetter, memo *bookRuntimeMemo, book *database.Book) map[string]struct{} {
	if memo == nil {
		return nil
	}
	runtimeAndRows(store, memo, book)
	memo.mu.Lock()
	defer memo.mu.Unlock()
	return memo.byID[book.ID].hashes
}

// runtimeFromFiles is the compute half of runtimeAndRows, for a caller that
// already holds the book's file rows (and the error reading them) because it
// needs the rows for something else too — DrainStaleCandidates reads them once
// for both the runtime gates and the content-evidence check.
//
// Only the rows the book counts take part (database.OwnFolderFiles): a copy
// of a counted row — a `_copyN` twin, the same content in another folder, or
// one whole-book file kept twice under two names — is the same audio, and
// summing it made a 7h 32m book read 15h 4m (2026-12-20). The row count is
// of counted rows too, so the part-vs-whole gate sees one file, not two.
func runtimeFromFiles(book *database.Book, files []database.BookFile, err error) (database.BookRuntime, int, bool) {
	if err == nil && len(files) > 1 {
		files = database.OwnFolderFiles(book, files)
	}
	rt := database.ComputeBookRuntime(book, files)
	if err != nil {
		logger.WarnCtx(context.Background(), "dedup: book files unreadable; runtime treated as unknown",
			"book_id", book.ID, "err", err)
		rt = database.BookRuntime{Source: database.RuntimeSourceNone, BookAggregateSec: rt.BookAggregateSec}
	}
	return rt, len(files), err == nil
}

// knownRuntimeSec is the book's canonical runtime in seconds, and whether it
// is COMPLETE. The duration collectors compare only complete runtimes:
// Book.Duration is a partial sum for a multi-file book whose chapters were
// not all probed (or are missing from disk), and comparing a 40-minute lower
// bound of a 10 h book against a 40-minute book is a false duplicate, while
// comparing it against the book's own 10 h copy misses the real one.
func knownRuntimeSec(store database.BookFilesGetter, memo *bookRuntimeMemo, book *database.Book) (float64, bool) {
	rt, _, _ := runtimeAndRows(store, memo, book)
	sec, ok := rt.KnownSeconds()
	return float64(sec), ok
}

// shortRuntime reports whether a canonical runtime is COMPLETE and strictly
// under minFingerprintMatchSeconds. Unknown and partial runtimes are never
// short: a partial runtime is a lower bound, and a book with one probed
// 45-second intro and its chapters unprobed or missing is not a 45-second
// book.
func shortRuntime(rt database.BookRuntime) bool {
	sec, known := rt.KnownSeconds()
	return known && sec < minFingerprintMatchSeconds
}

// partVsWholeRuntime reports whether one side is a single-file PART of the
// other side's multi-file WHOLE by runtime: the part (exactly one row) has a
// COMPLETE runtime under partVsWholeDurationRatioMax of the whole's (at least
// two rows). The whole may be partial — its Seconds is the sum of its known
// counted rows, a lower bound whenever its unmatched missing rows are real
// chapters — so the test fires no more often than an exact measurement would.
func partVsWholeRuntime(rtA database.BookRuntime, rowsA int, rtB database.BookRuntime, rowsB int) bool {
	var part, whole database.BookRuntime
	switch {
	case rowsA == 1 && rowsB >= 2:
		part, whole = rtA, rtB
	case rowsB == 1 && rowsA >= 2:
		part, whole = rtB, rtA
	default:
		return false
	}
	partSec, partKnown := part.KnownSeconds()
	if !partKnown || whole.Source != database.RuntimeSourceFiles || whole.Seconds <= 0 {
		return false
	}
	return float64(partSec) < partVsWholeDurationRatioMax*float64(whole.Seconds)
}

// durationPct is the symmetric fractional difference of two runtimes.
func durationPct(a, b float64) float64 {
	diff := a - b
	if diff < 0 {
		diff = -diff
	}
	base := a
	if b > base {
		base = b
	}
	return diff / base
}

// prefilterOtherDuration is the cheap in-memory screen the duration
// collectors run over an author's whole catalogue before paying a file read:
// the other book's stored aggregate against this book's canonical runtime.
// It can only DROP pairs. A book whose aggregate is a partial sum screens out
// as "too different", which loses a possible signal but can never create a
// false one, because every survivor is re-measured on its canonical runtime.
func prefilterOtherDuration(bookDur float64, other *database.Book, threshold float64) bool {
	if other.Duration == nil || *other.Duration <= 0 {
		return false
	}
	return durationPct(bookDur, float64(*other.Duration)) < threshold
}

// exactRuntimeGapMax is the largest symmetric runtime gap an identity-only
// exact rule (same author and title, shared ISBN/ASIN, same metadata source
// record) may pair across. Those rules match what the books SAY they are,
// never the audio, so a 7 h book and a 15 h book with one title used to land
// in the review queue as "exact" (2026-12-20, "The Long Way Home"). Past 20%
// two recordings are not the same content even as abridged editions — the
// same bound checkDurationMatch uses for "completely unrelated durations".
const exactRuntimeGapMax = durationAbridgedThreshold

// runtimeMultipleTolerance and maxRuntimeMultiple describe the one gap that
// is NOT a different recording: one runtime a whole multiple of the other,
// which is a book whose file rows count the same audio more than once (two
// copies of one mp3 in the book's folder, or a stale row beside a moved
// file). Measured 2026-12-07: 7 of 24 sampled exact pairs with that shape
// were real duplicates. They stay in the queue, with the gap named.
const (
	runtimeMultipleTolerance = 0.02
	maxRuntimeMultiple       = 4
)

// runtimeGapRule reports whether an exact rule is checked against the
// runtime gap. Identical file content (file_hash) and an organize
// destination collision are about the files themselves; any runtime
// disagreement there is a stored-duration error, not a different book.
func runtimeGapRule(rule string) bool {
	switch rule {
	case ExactRuleTitleAuthor, ExactRuleISBNASIN, ExactRuleMetadataHash:
		return true
	}
	return false
}

// runtimeMultiple returns k (2..maxRuntimeMultiple) when the longer runtime
// is k times the shorter within runtimeMultipleTolerance, else 0.
func runtimeMultiple(a, b int) int {
	lo, hi := a, b
	if lo > hi {
		lo, hi = hi, lo
	}
	if lo <= 0 {
		return 0
	}
	for k := 2; k <= maxRuntimeMultiple; k++ {
		if durationPct(float64(k*lo), float64(hi)) <= runtimeMultipleTolerance {
			return k
		}
	}
	return 0
}

// runtimeGap judges two canonical runtimes for an identity-only exact pair.
// refuse is true when both runtimes are complete and more than
// exactRuntimeGapMax apart without being a whole multiple: different
// recordings that only share a name or an identifier. note is set for the
// multiple shape, for the pair's evidence text. An unknown or partial runtime
// on either side judges nothing.
func runtimeGap(rtA, rtB database.BookRuntime) (refuse bool, note string) {
	sa, okA := rtA.KnownSeconds()
	sb, okB := rtB.KnownSeconds()
	if !okA || !okB || sa <= 0 || sb <= 0 {
		return false, ""
	}
	if durationPct(float64(sa), float64(sb)) <= exactRuntimeGapMax {
		return false, ""
	}
	if k := runtimeMultiple(sa, sb); k > 0 {
		return false, fmt.Sprintf("; runtimes differ (%s vs %s): one is %dx the other, so one book's files likely count the same audio %d times",
			formatRuntime(sa), formatRuntime(sb), k, k)
	}
	return true, ""
}

// formatRuntime renders seconds as "7h 32m" for evidence text.
func formatRuntime(sec int) string {
	h, m := sec/3600, (sec%3600)/60
	if h == 0 {
		return fmt.Sprintf("%dm", m)
	}
	return fmt.Sprintf("%dh %dm", h, m)
}

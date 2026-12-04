// file: internal/organizer/audio_gate_retry.go
// version: 1.0.0
// guid: 7d41c9e2-6b08-4f35-a1c7-e290b53f8d16
// last-edited: 2026-12-03

package organizer

import (
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// audioGateWorkers is how many books the audio gate looks at at once. Its work
// is a store read per book and, for the few rows it re-measures, a bounded
// ffprobe subprocess: I/O and process bound, not CPU bound, so a small fixed
// number rather than runtime.NumCPU(). The probe budget (maxAudioGateProbesPerRun)
// is what bounds the total work; this only bounds how much of it is in flight.
const audioGateWorkers = 4

// audioRetryMinInterval is the least time between two gate re-measurements of
// the same book_file row. A failed probe is an attempt on the row and the
// ceiling (database.DeepScanMaxAttempts) is three of them, so without a gap a
// burst of scans (the folder watcher fires one per dropped folder) would walk a
// row to "unreadable", permanently, within minutes of a single transient fault.
// A variable so tests can move it.
var audioRetryMinInterval = 30 * time.Minute

// audioRetryNow is the clock the retry gap is measured with.
var audioRetryNow = time.Now

// audioRetryLedger remembers when the gate last re-measured a row that already
// had a failure on record. It is in memory: a restart empties it, and the first
// run after one then retries every such row once. That costs one attempt per
// failed row per restart, and the attempt ceiling still ends it, so persisting
// a timestamp on the row (a scan-state schema change) was not worth it.
type audioRetryLedger struct {
	mu   sync.Mutex
	last map[string]time.Time // book_file ID -> when it was last re-measured
}

// due reports whether the row may be re-measured now: it has not been within
// audioRetryMinInterval.
func (l *audioRetryLedger) due(rowID string) bool {
	now := audioRetryNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	at, ok := l.last[rowID]
	return !ok || now.Sub(at) >= audioRetryMinInterval
}

// mark records that the row was re-measured now. It is separate from due so a
// retry that never ran (the run's probe budget was spent) does not use up the
// row's gap. A row belongs to one book and a book to one worker
// (audioGate.evaluate), so due and mark for one row are never interleaved with
// another worker's.
func (l *audioRetryLedger) mark(rowID string) {
	now := audioRetryNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	if l.last == nil {
		l.last = make(map[string]time.Time)
	}
	// Entries older than the gap no longer refuse anything: drop them so the
	// map holds only recent re-measurements, not every row that ever failed.
	for id, at := range l.last {
		if now.Sub(at) >= audioRetryMinInterval {
			delete(l.last, id)
		}
	}
	l.last[rowID] = now
}

// takeProbe spends one unit of the run's probe budget, or reports that none is
// left. The gate runs on several workers, so the budget is guarded.
func (g *audioGate) takeProbe() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.probesLeft <= 0 {
		return false
	}
	g.probesLeft--
	return true
}

// refundProbe gives back a unit takeProbe spent on a probe that did not run.
func (g *audioGate) refundProbe() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.probesLeft++
}

// needsRetry reports whether a row in this state with this recorded error is one
// the gate measures again instead of holding on the record alone: a probe
// failure with attempts left, and a ceiling reached through timeouts (a slow or
// stalled disk is not a bad file). A ceiling reached any other way is settled,
// exactly as the scanner and the duration backfill settle it; only an explicit
// ResetDuration reopens that.
func needsRetry(state database.BookFileDurationState, lastError string) bool {
	switch state {
	case database.DurationProbeFailed:
		return true
	case database.DurationUnreadable:
		return database.IsDurationTimeoutError(lastError)
	}
	return false
}

// evaluate runs heldReason over books on a bounded pool and returns the
// verdicts index-aligned with books: "" for a book that may be organized, the
// reason otherwise.
//
// Parallel by book, which is also the partition that makes it safe: a book_file
// row belongs to exactly one book, so no two workers can read, probe or write
// the same row, and the only shared state is the probe budget and the retry
// ledger, each behind its own lock. Verdicts are returned, not acted on, so the
// caller applies them in book order and the organize order does not depend on
// which worker finished first.
func (g *audioGate) evaluate(books []database.Book, log logger.Logger) []string {
	reasons := make([]string, len(books))
	var eg errgroup.Group
	eg.SetLimit(audioGateWorkers)
	for i := range books {
		eg.Go(func() error {
			reasons[i] = g.heldReason(&books[i], log)
			return nil
		})
	}
	_ = eg.Wait() // workers never return an error: a verdict is a string
	return reasons
}

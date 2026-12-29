// file: internal/organizer/audio_gate_retry.go
// guid: 7d41c9e2-6b08-4f35-a1c7-e290b53f8d16

package organizer

import (
	"context"
	"encoding/json"
	"log/slog"
	"sync"
	"time"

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

// audioRetryLedger remembers when the gate last claimed a row that already had a
// failure on record for re-measurement (claim). memos keeps it across a restart;
// without one, or when it cannot be read, the first run after a start retries
// every such row once, which the attempt ceiling still ends.
type audioRetryLedger struct {
	memos  database.ImportMemoStore
	mu     sync.Mutex
	loaded bool
	last   map[string]time.Time // book_file ID -> when it was last re-measured
}

// audioRetryMemo names the ledger's stored copy.
const audioRetryMemo = "audio_check_retries"

// load reads the stored copy once. The caller holds mu.
func (l *audioRetryLedger) load() {
	if l.loaded {
		return
	}
	l.loaded = true
	if l.last == nil {
		l.last = make(map[string]time.Time)
	}
	if l.memos == nil {
		return
	}
	raw, err := l.memos.GetImportMemo(context.Background(), audioRetryMemo)
	if err == nil && raw != nil {
		err = json.Unmarshal(raw, &l.last)
	}
	if err != nil {
		slog.Warn("organize: when the audio check last measured files again cannot be read; they are measured once more", "error", err)
	}
	if l.last == nil {
		l.last = make(map[string]time.Time)
	}
}

// save writes the stored copy. The caller holds mu.
func (l *audioRetryLedger) save() {
	if l.memos == nil {
		return
	}
	raw, err := json.Marshal(l.last)
	if err == nil {
		err = l.memos.PutImportMemo(context.Background(), audioRetryMemo, raw)
	}
	if err != nil {
		slog.Warn("organize: when the audio check last measured files again is not kept for the next start", "error", err)
	}
}

// claim reserves the row's re-measurement: it reports true, and records now as
// the row's last re-measurement, only when the row has not been re-measured
// within audioRetryMinInterval. Check and record are one critical section.
//
// They have to be. The post-scan hook's organize runs under library.scan's
// ConcurrencyKey and the scheduled library.organize under its own, so the two
// can be inside the gate at once over the same book. With a separate check and
// record, both read "due" and both probed the row: duplicate probes of one file, and
// two stores of the same row of which the last one won, so a result was lost. The
// attempt count is not what goes wrong (both runs started from the same stored
// count), and the gap exists to keep a burst of scans from walking a row to the
// ceiling (database.DeepScanMaxAttempts is three). A row belongs to one book and a book to
// one worker within a run (audioGate.evaluate), but nothing partitions rows
// between runs, so the claim is what keeps two runs off one row.
//
// A claim that is not followed by a real attempt on the file (the run's probe
// budget was spent, or the probe could not run) is given back with release, so
// that it does not use up the row's gap.
func (l *audioRetryLedger) claim(rowID string) bool {
	now := audioRetryNow()
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	if at, ok := l.last[rowID]; ok && now.Sub(at) < audioRetryMinInterval {
		return false
	}
	// Entries older than the gap no longer refuse anything: drop them so the
	// map holds only recent re-measurements, not every row that ever failed.
	for id, at := range l.last {
		if now.Sub(at) >= audioRetryMinInterval {
			delete(l.last, id)
		}
	}
	l.last[rowID] = now
	l.save()
	return true
}

// release gives back a claim that was not followed by an attempt on the file. A
// claim is only granted for a row that had no entry inside the gap, so removing
// the entry restores exactly the state claim found.
func (l *audioRetryLedger) release(rowID string) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.load()
	delete(l.last, rowID)
	l.save()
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

// evaluate runs judge over books on a bounded pool and returns the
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
	// A verdict is a string, never an error, so a WaitGroup and a semaphore
	// bound the pool without an error channel to discard.
	var wg sync.WaitGroup
	sem := make(chan struct{}, audioGateWorkers)
	for i := range books {
		sem <- struct{}{}
		wg.Go(func() {
			defer func() { <-sem }()
			reasons[i] = g.judge(&books[i], log)
		})
	}
	wg.Wait()
	return reasons
}

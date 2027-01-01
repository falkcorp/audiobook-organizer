// file: internal/organizer/require_readable_audio_test.go
// guid: b81e4c70-5d29-4a63-9f0b-3a7d62e1c845

package organizer

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
)

// audioGateBook adds one organizable book OUTSIDE RootDir (a download waiting to
// be copied in, which is what the audio gate is for): a resolvable author, one
// book_file row, and the state the gate looks at. See audioGateBookAt.
func audioGateBook(t *testing.T, store *database.PebbleStore, id string, bookDuration *int, rowDuration, failedProbes int) *database.Book {
	t.Helper()
	return audioGateBookAt(t, store, filepath.Join(t.TempDir(), "incoming", id+".mp3"), id, bookDuration, rowDuration, failedProbes)
}

// audioGateBookInLibrary is audioGateBook for a book already under root (the
// library root setupInPlace configured), in a folder that does not match its
// metadata, so the filter would rename it in place.
func audioGateBookInLibrary(t *testing.T, store *database.PebbleStore, root, id string, bookDuration *int, rowDuration, failedProbes int) *database.Book {
	t.Helper()
	return audioGateBookAt(t, store, filepath.Join(root, "misfiled", id+".mp3"), id, bookDuration, rowDuration, failedProbes)
}

// audioGateBookAt adds one organizable book at path and sets what the audio gate
// looks at: the book's duration (nil for "never measured"), the row's measured
// duration (0 for none) and how many failed duration probes the row has on
// record.
func audioGateBookAt(t *testing.T, store *database.PebbleStore, path, id string, bookDuration *int, rowDuration, failedProbes int) *database.Book {
	t.Helper()
	b := addInPlaceBook(t, store, id, "Batman Year One", path, filled(100, 3), nil, 0)
	// A stored author, not just addInPlaceBook's in-memory one: a run loads its
	// books from the store, and the filter defers a book with no resolvable
	// author before the audio gate is ever reached.
	author, err := store.CreateAuthor("Some Author " + id)
	if err != nil {
		t.Fatalf("create author: %v", err)
	}
	b.AuthorID = &author.ID
	b.Duration = bookDuration
	if _, err := store.UpdateBook(b.ID, b); err != nil {
		t.Fatalf("set duration: %v", err)
	}
	files, err := store.GetBookFiles(b.ID)
	if err != nil || len(files) != 1 {
		t.Fatalf("book files: %v %d", err, len(files))
	}
	f := files[0]
	if rowDuration > 0 {
		if err := f.SetMeasuredDuration(rowDuration); err != nil {
			t.Fatal(err)
		}
	}
	for range failedProbes {
		f.RecordDurationProbeFailure("probe returned 0s")
	}
	if err := store.UpdateBookFile(f.ID, &f); err != nil {
		t.Fatalf("set row state: %v", err)
	}
	return b
}

func secs(n int) *int { return &n }

// fakeProbe installs a probe for one test and counts its calls.
func fakeProbe(t *testing.T, fn func(string) (*mediainfo.MediaInfo, error)) *atomic.Int32 {
	t.Helper()
	var calls atomic.Int32
	restore := bookfileaudio.SetProbeForTesting(func(p string) (*mediainfo.MediaInfo, error) {
		calls.Add(1)
		return fn(p)
	})
	t.Cleanup(restore)
	return &calls
}

func realProbe(sec int) func(string) (*mediainfo.MediaInfo, error) {
	return func(string) (*mediainfo.MediaInfo, error) {
		return &mediainfo.MediaInfo{Duration: sec, Codec: "MP3"}, nil
	}
}

func rowOf(t *testing.T, store *database.PebbleStore, bookID string) database.BookFile {
	t.Helper()
	files, err := store.GetBookFiles(bookID)
	if err != nil || len(files) != 1 {
		t.Fatalf("book files: %v %d", err, len(files))
	}
	return files[0]
}

// The gate decides from the present rows' recorded duration state, probing a row
// that was never probed once (and a row with a failure on record again, see
// TestAudioGate_RetriesATransientProbeFailure) and storing what it finds. Each row of this table
// kills a different mistake: deciding from Book.Duration alone (cases 1, 2 and
// 6), trusting an estimate (3), treating "could not probe" as a fault (5) or as
// proof of a duration (6), and not holding a recorded fault (7, 8).
func TestFilter_RequireReadableAudio(t *testing.T) {
	cases := []struct {
		name         string
		bookDuration *int
		rowDuration  int
		failed       int
		probe        func(string) (*mediainfo.MediaInfo, error)
		held         bool
		probed       bool // the gate ran the probe
		wantRowState database.BookFileDurationState
	}{
		{"row measured, book duration never set (the over-hold)", nil, 3600, 0, nil, false, false, database.DurationKnown},
		{"row measured, book duration 0", secs(0), 3600, 0, nil, false, false, database.DurationKnown},
		{"never probed, probe measures it: released and stored", nil, 0, 0, realProbe(3600), false, true, database.DurationKnown},
		{"never probed, probe finds only an estimate: held, one attempt stored", secs(3600), 0, 0,
			func(string) (*mediainfo.MediaInfo, error) {
				return &mediainfo.MediaInfo{Duration: 3600, DurationEstimated: true}, nil
			}, true, true, database.DurationProbeFailed},
		{"never probed, probe reports 0s: held", secs(3600), 0, 0,
			func(string) (*mediainfo.MediaInfo, error) { return &mediainfo.MediaInfo{}, nil }, true, true, database.DurationProbeFailed},
		{"never probed, probe cannot run, book has a duration: unknown, not a fault", secs(3600), 0, 0,
			func(string) (*mediainfo.MediaInfo, error) { return nil, exec.ErrNotFound }, false, true, database.DurationUnprobed},
		{"never probed, probe cannot run, no duration anywhere: held", nil, 0, 0,
			func(string) (*mediainfo.MediaInfo, error) { return nil, exec.ErrNotFound }, true, true, database.DurationUnprobed},
		{"one recorded failed probe, measured again and still failing: held, one more attempt stored", secs(3600), 0, 1,
			func(string) (*mediainfo.MediaInfo, error) { return &mediainfo.MediaInfo{}, nil }, true, true, database.DurationProbeFailed},
		{"one recorded failed probe, measured again and now readable: released (a transient fault)", secs(3600), 0, 1,
			realProbe(3600), false, true, database.DurationKnown},
		{"file at the probe-failure ceiling: settled, held without a probe", secs(3600), 0, database.DeepScanMaxAttempts, nil, true, false, database.DurationUnreadable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, _ := setupInPlace(t)
			probe := tc.probe
			if probe == nil {
				probe = func(string) (*mediainfo.MediaInfo, error) {
					t.Error("the gate probed a row that needed no probe")
					return nil, errors.New("unexpected")
				}
			}
			calls := fakeProbe(t, probe)
			b := audioGateBook(t, store, "gate", tc.bookDuration, tc.rowDuration, tc.failed)

			toOrganize, _, heldBack := svc.filterBooksNeedingOrganization(
				[]database.Book{*b}, &noopLogger{}, filterOptions{requireReadableAudio: true})
			if tc.held {
				if len(toOrganize) != 0 || heldBack.unreadableAudio != 1 {
					t.Fatalf("want the book held back and counted, got organize=%d heldBack=%+v", len(toOrganize), heldBack)
				}
			} else if len(toOrganize) != 1 || heldBack.unreadableAudio != 0 {
				t.Fatalf("want the book organized, got organize=%d heldBack=%+v", len(toOrganize), heldBack)
			}
			if (calls.Load() == 1) != tc.probed || calls.Load() > 1 {
				t.Fatalf("probe calls = %d, want probed=%v", calls.Load(), tc.probed)
			}
			// The result is stored, not just used: the next run sees it.
			if got := rowOf(t, store, b.ID).DurationState(); got != tc.wantRowState {
				t.Fatalf("stored row state = %s, want %s", got, tc.wantRowState)
			}
		})
	}
}

// A measured duration from the gate's probe is what is stored, and the estimate
// is never written as a duration.
func TestAudioGate_StoresTheMeasuredDurationAndNeverTheEstimate(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	fakeProbe(t, realProbe(1234))
	b := audioGateBook(t, store, "store", nil, 0, 0)
	g := &audioGate{svc: svc, probesLeft: 5}
	if why := g.heldReason(b, &noopLogger{}); why != "" {
		t.Fatalf("held: %s", why)
	}
	if sec, ok := rowOf(t, store, b.ID).DurationSec(); !ok || sec != 1234 {
		t.Fatalf("stored duration = %d known=%v, want 1234", sec, ok)
	}

	fakeProbe(t, func(string) (*mediainfo.MediaInfo, error) {
		return &mediainfo.MediaInfo{Duration: 9999, DurationEstimated: true}, nil
	})
	b2 := audioGateBook(t, store, "estimate", nil, 0, 0)
	if why := g.heldReason(b2, &noopLogger{}); why == "" {
		t.Fatal("an estimated duration must not release a book")
	}
	if _, ok := rowOf(t, store, b2.ID).DurationSec(); ok {
		t.Fatal("an estimate was stored as a duration")
	}
}

// The probe work inside the gate is bounded per run: past the budget the book is
// held (and probed on the next run) rather than probed without limit.
func TestAudioGate_ProbeBudgetBoundsTheRun(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	calls := fakeProbe(t, realProbe(60))
	a := audioGateBook(t, store, "budget-a", nil, 0, 0)
	b := audioGateBook(t, store, "budget-b", nil, 0, 0)
	g := &audioGate{svc: svc, probesLeft: 1}
	if why := g.heldReason(a, &noopLogger{}); why != "" {
		t.Fatalf("first book within budget was held: %s", why)
	}
	if why := g.heldReason(b, &noopLogger{}); why == "" || !strings.Contains(why, "budget") {
		t.Fatalf("second book must be held on the spent budget, got %q", why)
	}
	if calls.Load() != 1 {
		t.Fatalf("probe calls = %d, want exactly the budgeted 1", calls.Load())
	}
	// A fresh run's budget finishes the job.
	g = &audioGate{svc: svc, probesLeft: 1}
	if why := g.heldReason(b, &noopLogger{}); why != "" {
		t.Fatalf("next run: %s", why)
	}
}

// The gate is flag-scoped to auto-organize. A manual organize, whose caller chose
// the book, keeps organizing a book with no duration and never probes.
func TestFilter_AudioGateIsOffByDefault(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	calls := fakeProbe(t, realProbe(60))
	noDuration := audioGateBook(t, store, "manual-a", nil, 0, 0)
	unreadable := audioGateBook(t, store, "manual-b", secs(3600), 0, database.DeepScanMaxAttempts)

	toOrganize, _, heldBack := svc.filterBooksNeedingOrganization(
		[]database.Book{*noDuration, *unreadable}, &noopLogger{}, filterOptions{})
	if len(toOrganize) != 2 || heldBack.unreadableAudio != 0 {
		t.Fatalf("without the flag both books organize, got organize=%d heldBack=%+v", len(toOrganize), heldBack)
	}
	if calls.Load() != 0 {
		t.Fatalf("the gate probed %d time(s) with the flag off", calls.Load())
	}
}

// A missing file row is a stale pointer, not unreadable audio: only PRESENT
// files can make a book unreadable.
func TestFilter_AudioGateIgnoresMissingFileRows(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	b := audioGateBook(t, store, "gone", secs(3600), 0, database.DeepScanMaxAttempts)
	files, err := store.GetBookFiles(b.ID)
	if err != nil || len(files) != 1 {
		t.Fatalf("book files: %v %d", err, len(files))
	}
	f := files[0]
	f.Missing = true
	if err := store.UpdateBookFile(f.ID, &f); err != nil {
		t.Fatal(err)
	}

	toOrganize, _, heldBack := svc.filterBooksNeedingOrganization(
		[]database.Book{*b}, &noopLogger{}, filterOptions{requireReadableAudio: true})
	if heldBack.unreadableAudio != 0 {
		t.Fatalf("a missing file row must not hold a book back as unreadable, got %+v (organize=%d)", heldBack, len(toOrganize))
	}
}

// A transient store error reading the file rows is not held against the book:
// the duration alone decides, and the filter's own book_file read already has
// its own handling. The gate must not add a second reason to refuse.
type failingBookFilesStore struct {
	*database.PebbleStore
	err error
}

func (s *failingBookFilesStore) GetBookFiles(id string) ([]database.BookFile, error) {
	if s.err != nil {
		return nil, s.err
	}
	return s.PebbleStore.GetBookFiles(id)
}

func TestAudioNotKnownReadable_StoreErrorIsNotHeldAgainstTheBook(t *testing.T) {
	_, store, _ := setupInPlace(t)
	b := audioGateBook(t, store, "flaky", secs(3600), 0, 0)
	svc := NewService(&failingBookFilesStore{PebbleStore: store, err: errors.New("injected: book_file read failed")})
	g := &audioGate{svc: svc, probesLeft: 5}
	if why := g.heldReason(b, &noopLogger{}); why != "" {
		t.Fatalf("a file-row read error must not refuse a book with a measured duration, got %q", why)
	}
	b.Duration = nil
	if why := g.heldReason(b, &noopLogger{}); why == "" {
		t.Fatal("no duration is still refused, whatever the file rows say")
	}
}

// The held-back books reach the run summary as their own outcome, so an operator
// reading the scan result sees them instead of a silently shorter organize.
func TestFilter_UnreadableAudioReachesTheSummaryTally(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	b := audioGateBook(t, store, "tally", nil, 0, 0)
	_, _, heldBack := svc.filterBooksNeedingOrganization(
		[]database.Book{*b}, &noopLogger{}, filterOptions{requireReadableAudio: true})

	var stats Stats
	stats.addCollision(OutcomeUnreadableAudio, heldBack.unreadableAudio)
	if got := formatCollisionTally(stats.Collisions); !strings.Contains(got, OutcomeUnreadableAudio+"=1") {
		t.Fatalf("summary tally must report the held-back book, got %q", got)
	}
}

// Through the real run: with the flag set, PerformOrganizeStats holds back the
// book with no duration, organizes the one with a duration, and reports the
// held-back one in Stats.Collisions, which is how the scan op's result shows it,
// and in Stats.Held, which is how the organize op's result and its
// organize_summary row show it.
func TestPerformOrganizeStats_RequireReadableAudioReportsHeldBackBooks(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	// A book outside RootDir is copied in, which is what the gate guards.
	config.SetForTest(func(c *config.Config) { c.OrganizationStrategy = "copy" })
	// Set by the server package in production; nil would panic inside
	// CreateOrganizedVersion.
	svc.ApplyOrganizedFileMetadata = func(*database.Book, string) {}
	fakeProbe(t, func(string) (*mediainfo.MediaInfo, error) { return nil, exec.ErrNotFound })
	good := audioGateBook(t, store, "run-good", secs(3600), 3600, 0)
	partial := audioGateBook(t, store, "run-partial", nil, 0, 0)

	stats, err := svc.PerformOrganizeStats(context.Background(),
		&Request{BookIDs: []string{good.ID, partial.ID}, RequireReadableAudio: true, OperationID: "op-held"}, &noopLogger{})
	if err != nil {
		t.Fatalf("PerformOrganizeStats: %v", err)
	}
	if got := stats.Collisions[OutcomeUnreadableAudio]; got != 1 {
		t.Fatalf("Collisions[%s] = %d, want 1 (all: %v)", OutcomeUnreadableAudio, got, stats.Collisions)
	}
	if got := stats.Held[OutcomeUnreadableAudio]; got != 1 || len(stats.Held) != 1 {
		t.Fatalf("Held = %v, want exactly {%s: 1}", stats.Held, OutcomeUnreadableAudio)
	}
	if stats.Total != 1 || stats.Organized != 1 {
		t.Fatalf("only the book with a duration is attempted and organized, got Total=%d Organized=%d", stats.Total, stats.Organized)
	}

	// The summary line and the organize_summary row say how many were held back
	// and why: a run that held every book must not read as one with nothing to do.
	if line := formatOrganizeSummary(stats); !strings.Contains(line, "1 HELD BACK ("+OutcomeUnreadableAudio+"=1)") {
		t.Fatalf("summary line %q does not report the held book", line)
	}
	changes, err := store.GetOperationChanges("op-held")
	if err != nil {
		t.Fatal(err)
	}
	var summary string
	for _, c := range changes {
		if c.ChangeType == "organize_summary" {
			summary = c.NewValue
		}
	}
	for _, want := range []string{"organized:1", "failed:0", "held:1", "held_" + OutcomeUnreadableAudio + ":1"} {
		if !strings.Contains(summary, want) {
			t.Fatalf("organize_summary row %q lacks %q", summary, want)
		}
	}

	// Without the flag the same two books are both attempted and nothing is held.
	stats, err = svc.PerformOrganizeStats(context.Background(),
		&Request{BookIDs: []string{good.ID, partial.ID}}, &noopLogger{})
	if err != nil {
		t.Fatalf("PerformOrganizeStats without the flag: %v", err)
	}
	if got := stats.Collisions[OutcomeUnreadableAudio]; got != 0 || stats.Held != nil {
		t.Fatalf("flag off must hold nothing back, got collisions=%d held=%v", got, stats.Held)
	}
}

// freezeRetryClock pins the gate's retry clock for one test and returns a func
// that moves it forward. Tests that move it must not run in parallel: the clock
// and the probe are package state.
func freezeRetryClock(t *testing.T) (advance func(time.Duration)) {
	t.Helper()
	prev := audioRetryNow
	now := time.Date(2026, 12, 3, 3, 0, 0, 0, time.UTC)
	audioRetryNow = func() time.Time { return now }
	t.Cleanup(func() { audioRetryNow = prev })
	return func(d time.Duration) { now = now.Add(d) }
}

// A probe that failed once on a good file (an ffprobe hiccup while the scan read
// it) is on record as ProbeFailed, and nothing else ever looks at that row again:
// the scan skips an unchanged file and the backfill is manual. The gate measures
// it again on a later run, releases the book when it reads, and counts a failure
// that repeats toward the ceiling, at most once per audioRetryMinInterval.
func TestAudioGate_RetriesATransientProbeFailure(t *testing.T) {
	advance := freezeRetryClock(t)
	svc, store, _ := setupInPlace(t)
	healthy := false
	calls := fakeProbe(t, func(string) (*mediainfo.MediaInfo, error) {
		if healthy {
			return &mediainfo.MediaInfo{Duration: 3600, Codec: "MP3"}, nil
		}
		return &mediainfo.MediaInfo{}, nil // ffprobe ran and reported 0 s
	})
	b := audioGateBook(t, store, "transient", secs(3600), 0, 1)
	run := func() string { return (&audioGate{svc: svc, probesLeft: 10}).heldReason(b, &noopLogger{}) }

	// Run 1: due, measured again, fails again: held, attempt 2 stored.
	if why := run(); why == "" {
		t.Fatal("a file that still fails must stay held")
	}
	if got := rowOf(t, store, b.ID).Scan.DurationOK.Attempts; got != 2 || calls.Load() != 1 {
		t.Fatalf("attempts=%d probes=%d, want 2 attempts from 1 probe", got, calls.Load())
	}

	// Run 2 inside the gap: held on the record, NOT probed, so a burst of scans
	// cannot walk the row to the ceiling in minutes.
	advance(audioRetryMinInterval - time.Minute)
	if why := run(); why == "" || calls.Load() != 1 {
		t.Fatalf("inside the gap the gate must hold without probing, why=%q probes=%d", why, calls.Load())
	}

	// Run 3 past the gap, ffprobe is healthy again: released and stored.
	advance(2 * time.Minute)
	healthy = true
	if why := run(); why != "" {
		t.Fatalf("a row that reads on the retry must release the book, held: %s", why)
	}
	row := rowOf(t, store, b.ID)
	if sec, ok := row.DurationSec(); !ok || sec != 3600 || row.DurationState() != database.DurationKnown {
		t.Fatalf("stored row = %d known=%v state=%s, want 3600 known", sec, ok, row.DurationState())
	}
}

// The retries are bounded two ways. A failure that keeps repeating reaches the
// ceiling and is then settled (never probed again, whatever the gap), and the
// retry spends the same per-run budget as a first probe.
func TestAudioGate_RetriesStopAtTheCeilingAndShareTheBudget(t *testing.T) {
	advance := freezeRetryClock(t)
	svc, store, _ := setupInPlace(t)
	calls := fakeProbe(t, func(string) (*mediainfo.MediaInfo, error) { return &mediainfo.MediaInfo{}, nil })
	b := audioGateBook(t, store, "ceiling", secs(3600), 0, 1)
	g := func(budget int) *audioGate { return &audioGate{svc: svc, probesLeft: budget} }

	for range database.DeepScanMaxAttempts - 1 { // attempts 2 and 3
		if why := g(5).heldReason(b, &noopLogger{}); why == "" {
			t.Fatal("held until the ceiling")
		}
		advance(audioRetryMinInterval + time.Minute)
	}
	if got := rowOf(t, store, b.ID).DurationState(); got != database.DurationUnreadable {
		t.Fatalf("state after the failing retries = %s, want unreadable", got)
	}
	n := calls.Load()
	if why := g(5).heldReason(b, &noopLogger{}); why == "" || calls.Load() != n {
		t.Fatalf("a settled row must be held without a probe, why=%q probes %d->%d", why, n, calls.Load())
	}

	// The budget: a row due for a retry but past the run's budget is held with a
	// reason that says the retry waits, and its gap is NOT used up.
	c := audioGateBook(t, store, "budget-retry", secs(3600), 0, 1)
	before := calls.Load()
	if why := g(0).heldReason(c, &noopLogger{}); !strings.Contains(why, "budget") || calls.Load() != before {
		t.Fatalf("with no budget left the retry must wait, why=%q probes %d->%d", why, before, calls.Load())
	}
	if why := g(1).heldReason(c, &noopLogger{}); why == "" || calls.Load() != before+1 {
		t.Fatalf("the next run's budget must run the retry, why=%q probes=%d", why, calls.Load())
	}
}

// A ceiling reached through TIMEOUTS is not a bad file (a stalled mount times
// every probe out), so the gate measures it again, the same rule the scanner and
// the duration backfill apply. One reached through real failures is settled.
func TestAudioGate_TimeoutCeilingIsRetriedOtherCeilingIsNot(t *testing.T) {
	freezeRetryClock(t)
	svc, store, _ := setupInPlace(t)
	calls := fakeProbe(t, realProbe(1800))

	timedOut := audioGateBook(t, store, "timed-out", secs(3600), 0, 0)
	f := rowOf(t, store, timedOut.ID)
	for range database.DeepScanMaxAttempts {
		f.RecordDurationProbeFailure(database.DurationProbeTimeoutPrefix + "media probe timed out")
	}
	if err := store.UpdateBookFile(f.ID, &f); err != nil {
		t.Fatal(err)
	}
	if got := rowOf(t, store, timedOut.ID).DurationState(); got != database.DurationUnreadable {
		t.Fatalf("setup: state = %s, want unreadable", got)
	}
	if why := (&audioGate{svc: svc, probesLeft: 5}).heldReason(timedOut, &noopLogger{}); why != "" || calls.Load() != 1 {
		t.Fatalf("a timeout ceiling must be measured again and released, why=%q probes=%d", why, calls.Load())
	}

	bad := audioGateBook(t, store, "really-bad", secs(3600), 0, database.DeepScanMaxAttempts)
	if why := (&audioGate{svc: svc, probesLeft: 5}).heldReason(bad, &noopLogger{}); why == "" || calls.Load() != 1 {
		t.Fatalf("a real-failure ceiling is settled: held without a probe, why=%q probes=%d", why, calls.Load())
	}
}

// The gate runs over a whole folder's books on a pool. The verdicts must come
// back aligned with the books and the budget must hold across workers: with a
// budget of 3 and 12 never-probed books, exactly 3 are measured (and released)
// and the rest are held on the spent budget.
func TestAudioGate_EvaluateIsAlignedAndBoundedAcrossWorkers(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	calls := fakeProbe(t, realProbe(600))
	var books []database.Book
	for i := range 12 {
		books = append(books, *audioGateBook(t, store, fmt.Sprintf("pool-%02d", i), nil, 0, 0))
	}
	reasons := (&audioGate{svc: svc, probesLeft: 3}).evaluate(books, &noopLogger{})
	if len(reasons) != len(books) {
		t.Fatalf("got %d verdicts for %d books", len(reasons), len(books))
	}
	released := 0
	for i, why := range reasons {
		_, known := rowOf(t, store, books[i].ID).DurationSec()
		if (why == "") != known {
			t.Fatalf("verdict %d (%q) does not match its own book's stored row (known=%v): verdicts are misaligned", i, why, known)
		}
		if why == "" {
			released++
		}
	}
	if released != 3 || calls.Load() != 3 {
		t.Fatalf("released=%d probes=%d, want the budget of 3 exactly", released, calls.Load())
	}
}

// A probe that cannot run (no mediainfo, no ffprobe) measures nothing and
// records no attempt, so it must not use up the run's probe budget. The books
// reach the gate in the same order on every run, so before this the first
// maxAudioGateProbesPerRun unprobeable rows spent the whole budget on every
// run and a probeable row behind them was held for ever on "budget spent".
func TestAudioGate_ProbesThatCannotRunDoNotSpendTheBudget(t *testing.T) {
	svc, store, _ := setupInPlace(t)
	const unprobeable = maxAudioGateProbesPerRun + 20
	var books []database.Book
	for i := range unprobeable {
		books = append(books, *audioGateBook(t, store, fmt.Sprintf("noprobe-%03d", i), nil, 0, 0))
	}
	last := audioGateBook(t, store, "probeable", nil, 0, 0)
	books = append(books, *last)

	calls := fakeProbe(t, func(p string) (*mediainfo.MediaInfo, error) {
		if strings.HasSuffix(p, "probeable.mp3") {
			return realProbe(600)(p)
		}
		return nil, fmt.Errorf("probe: %w", exec.ErrNotFound)
	})
	reasons := (&audioGate{svc: svc, probesLeft: maxAudioGateProbesPerRun}).evaluate(books, &noopLogger{})

	if why := reasons[len(reasons)-1]; why != "" {
		t.Fatalf("the probeable row behind %d unprobeable ones was held (%q): unprobeable rows are starving it of the budget", unprobeable, why)
	}
	if _, known := rowOf(t, store, last.ID).DurationSec(); !known {
		t.Fatal("the probeable row was released but its measured duration was not stored")
	}
	for i := range unprobeable {
		why := reasons[i]
		if why == "" {
			t.Fatalf("unprobeable book %d was released: nothing measured it", i)
		}
		if strings.Contains(why, "budget") {
			t.Fatalf("unprobeable book %d was held on the budget (%q), not on the missing duration", i, why)
		}
		if st := rowOf(t, store, books[i].ID).DurationState(); st != database.DurationUnprobed {
			t.Fatalf("unprobeable book %d row is %s, want it left unprobed with no attempt recorded", i, st)
		}
	}
	if got := calls.Load(); got != int32(unprobeable+1) {
		t.Fatalf("probes = %d, want one per row (%d)", got, unprobeable+1)
	}
}

// The same refund for a row retried after a recorded failure: when the retry
// cannot run, the budget is given back AND the row's retry gap is left unspent,
// so the retry happens as soon as the probe can run again, not half an hour
// later.
func TestAudioGate_ARetryThatCannotRunKeepsItsGapAndBudget(t *testing.T) {
	freezeRetryClock(t)
	svc, store, _ := setupInPlace(t)
	b := audioGateBook(t, store, "retry-env", nil, 0, 1)

	broken := true
	calls := fakeProbe(t, func(p string) (*mediainfo.MediaInfo, error) {
		if broken {
			return nil, fmt.Errorf("probe: %w", exec.ErrNotFound)
		}
		return realProbe(600)(p)
	})
	g := &audioGate{svc: svc, probesLeft: 1}
	if why := g.heldReason(b, &noopLogger{}); why == "" {
		t.Fatal("a row with a failure on record was released although the retry could not run")
	}
	if g.probesLeft != 1 {
		t.Fatalf("probesLeft = %d after a probe that could not run, want it refunded to 1", g.probesLeft)
	}
	broken = false
	if why := (&audioGate{svc: svc, probesLeft: 1}).heldReason(b, &noopLogger{}); why != "" {
		t.Fatalf("the retry that could run was held (%q): the failed attempt spent the row's gap", why)
	}
	if calls.Load() != 2 {
		t.Fatalf("probes = %d, want 2 (one that could not run, one that did)", calls.Load())
	}
}

// The gate exists to stop a partial download being copied INTO the library. A
// book already under RootDir that needs a rename moves no new bytes in, so a
// recorded probe fault on it must not hold the rename, and the gate must not
// spend probe budget or run a probe on it. The twin outside RootDir with the
// same fault is held, so the in-library book passing is not a gate that is off.
func TestFilter_AudioGateAppliesOnlyToBooksOutsideRootDir(t *testing.T) {
	svc, store, root := setupInPlace(t)
	var probed []string
	fakeProbe(t, func(p string) (*mediainfo.MediaInfo, error) {
		probed = append(probed, filepath.Base(p))
		return &mediainfo.MediaInfo{}, nil // ffprobe ran and reported 0 s
	})
	// All three are mid-fault in the ways the gate holds a book for: a settled
	// ceiling, a failure on record with attempts left (retried), and a row never
	// probed with no duration anywhere.
	libSettled := audioGateBookInLibrary(t, store, root, "lib-settled", secs(3600), 0, database.DeepScanMaxAttempts)
	libRetry := audioGateBookInLibrary(t, store, root, "lib-retry", secs(3600), 0, 1)
	libUnprobed := audioGateBookInLibrary(t, store, root, "lib-unprobed", nil, 0, 0)
	outside := audioGateBook(t, store, "out-settled", secs(3600), 0, database.DeepScanMaxAttempts)
	outsideGood := audioGateBook(t, store, "out-good", secs(3600), 3600, 0)

	// Order is the order the books are organized in: the books the gate skips
	// stay where they were found among the ones it passes.
	in := []database.Book{*libSettled, *outside, *libRetry, *outsideGood, *libUnprobed}
	toOrganize, alreadyCorrect, heldBack := svc.filterBooksNeedingOrganization(in, &noopLogger{}, filterOptions{requireReadableAudio: true})

	var got []string
	for _, b := range toOrganize {
		got = append(got, b.ID)
	}
	want := []string{"lib-settled", "lib-retry", "out-good", "lib-unprobed"}
	if !slices.Equal(got, want) {
		t.Fatalf("organize = %v (already correct %d), want %v: books under RootDir are renamed whatever their audio, the outside book with a settled fault is held", got, len(alreadyCorrect), want)
	}
	if heldBack.unreadableAudio != 1 {
		t.Fatalf("held = %+v, want exactly the one outside book", heldBack)
	}
	if len(probed) != 0 {
		t.Fatalf("the gate probed %v: it must not measure a book it does not gate", probed)
	}
}

// The twin of the test above for a run through PerformOrganizeStats: nothing of
// the in-library book is reported as held.
func TestPerformOrganizeStats_InLibraryBookWithAnAudioFaultIsRenamedNotHeld(t *testing.T) {
	svc, store, root := setupInPlace(t)
	fakeProbe(t, func(string) (*mediainfo.MediaInfo, error) { return nil, exec.ErrNotFound })
	b := audioGateBookInLibrary(t, store, root, "lib-fault", secs(3600), 0, database.DeepScanMaxAttempts)

	stats, err := svc.PerformOrganizeStats(context.Background(),
		&Request{BookIDs: []string{b.ID}, RequireReadableAudio: true}, &noopLogger{})
	if err != nil {
		t.Fatalf("PerformOrganizeStats: %v", err)
	}
	if stats.Held != nil || stats.Collisions[OutcomeUnreadableAudio] != 0 {
		t.Fatalf("an in-library book was held: held=%v collisions=%v", stats.Held, stats.Collisions)
	}
	if stats.Total != 1 {
		t.Fatalf("Total = %d, want the in-library book attempted", stats.Total)
	}
}

// countAudioUnder counts the .mp3 files under dir.
func countAudioUnder(t *testing.T, dir string) int {
	t.Helper()
	n := 0
	err := filepath.WalkDir(dir, func(p string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() && filepath.Ext(p) == ".mp3" {
			n++
		}
		return err
	})
	if err != nil {
		t.Fatalf("walk %s: %v", dir, err)
	}
	return n
}

// The filter gates only books outside RootDir, but a run with the gate on re-reads
// each book under its scan lock just before organizing it. A book the filter saw
// INSIDE the library and a scan has since pointed outside would be copied in
// unchecked: the audio gate has to be applied to the row as it is now. The
// control with a healthy file proves the same path organizes a book the gate
// passes, so the hold is the gate speaking and not the move failing.
func TestOrganizeBooks_BookMovedOutOfTheLibraryMidRunIsGated(t *testing.T) {
	for _, tc := range []struct {
		name         string
		failedProbes int
		wantHeld     bool
	}{
		{"settled fault on record is held and not copied in", database.DeepScanMaxAttempts, true},
		{"healthy file is organized", 0, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, root := setupInPlace(t)
			// A book copied in from outside RootDir needs a strategy to copy by.
			config.Mutate(func(c *config.Config) { c.OrganizationStrategy = "copy" })
			fakeProbe(t, func(string) (*mediainfo.MediaInfo, error) { return &mediainfo.MediaInfo{}, nil })
			// The stored row: outside the library, as the scan left it.
			b := audioGateBook(t, store, "moved-out", secs(3600), 3600*boolToInt(!tc.wantHeld), tc.failedProbes)
			// The listing the filter judged: the same book, then inside the library.
			listed := *b
			listed.FilePath = filepath.Join(root, "misfiled", "moved-out.mp3")
			if !bookIsInLibrary(&listed, root) || bookIsInLibrary(b, root) {
				t.Fatalf("fixture: listed in library = %v, stored in library = %v", bookIsInLibrary(&listed, root), bookIsInLibrary(b, root))
			}

			log := &failureRecordingLogger{}
			stats := svc.organizeBooksHeld(context.Background(), []database.Book{listed}, nil, log, "", true, nil, nil, &runRecheck{rootDir: root, audio: true})

			if tc.wantHeld {
				if stats.Skipped != 1 || stats.Collisions[OutcomeUnreadableAudio] != 1 || stats.Organized+stats.ReOrganized != 0 || stats.Failed != 0 {
					t.Fatalf("want the moved book skipped as unreadable_audio, got %+v", stats)
				}
				if n := countAudioUnder(t, root); n != 0 {
					t.Fatalf("%d audio file(s) were copied into the library for a book the gate holds", n)
				}
				return
			}
			if stats.Skipped != 0 || stats.Organized+stats.ReOrganized != 1 {
				t.Fatalf("want the healthy moved book organized, got %+v (failures %v)", stats, log.failures)
			}
			if n := countAudioUnder(t, root); n == 0 {
				t.Fatal("the healthy book was not copied into the library")
			}
		})
	}
}

func boolToInt(b bool) int {
	if b {
		return 1
	}
	return 0
}

// claim is check-and-record in one step: of any number of callers racing for one
// row inside the gap, exactly one is granted it, and release gives it back.
//
// The overlap is forced, not hoped for. claim reads the clock before it takes
// the ledger's lock, so a clock that parks every caller until all of them have
// read it puts every caller between "decided it is due" and "records it" at the
// same moment. A check that is separate from the record would then grant every
// one of them; the atomic claim grants exactly one, whatever the scheduler does.
func TestAudioRetryLedger_ClaimIsAtomic(t *testing.T) {
	advance := freezeRetryClock(t)
	frozen := audioRetryNow
	var l audioRetryLedger

	const racers = 64
	var arrived atomic.Int32
	allArrived := make(chan struct{})
	audioRetryNow = func() time.Time {
		if arrived.Add(1) == racers {
			close(allArrived)
		}
		<-allArrived
		return frozen()
	}
	var granted atomic.Int32
	var wg sync.WaitGroup
	for range racers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			if l.claim("row") {
				granted.Add(1)
			}
		}()
	}
	wg.Wait()
	audioRetryNow = frozen
	if granted.Load() != 1 {
		t.Fatalf("%d of %d racing claims were granted, want exactly 1", granted.Load(), racers)
	}
	if !l.claim("other-row") {
		t.Fatal("a claim on one row must not refuse another row")
	}

	// Inside the gap the row stays refused; released, it is claimable again;
	// and past the gap an unreleased claim has expired by itself.
	advance(audioRetryMinInterval - time.Minute)
	if l.claim("row") {
		t.Fatal("claimed again inside the gap")
	}
	l.release("row")
	if !l.claim("row") {
		t.Fatal("a released claim must be claimable again")
	}
	advance(audioRetryMinInterval + time.Minute)
	if !l.claim("row") {
		t.Fatal("a claim past the gap must be granted")
	}
}

// Two runs inside the gate at once (the post-scan hook under library.scan's
// ConcurrencyKey, the scheduled organize under its own) over a book whose row has
// a failure on record: the row is measured once. With a separate check and
// record, every run that read "due" before the first finished probed the row, so
// the same file was probed once per run. Each of those runs then stored its own
// copy of the row, so the last store won and the others' results were lost; the
// attempt count the rows end on does not tell the two behaviours apart (every
// run starts from the same stored count), which is why only the probe count is
// asserted.
func TestAudioGate_ConcurrentRunsMeasureAFailedRowOnce(t *testing.T) {
	freezeRetryClock(t)
	svc, store, _ := setupInPlace(t)
	// Slow, so every run is past its due check while the first is still probing.
	calls := fakeProbe(t, func(string) (*mediainfo.MediaInfo, error) {
		time.Sleep(100 * time.Millisecond)
		return &mediainfo.MediaInfo{}, nil // ffprobe ran and reported 0 s
	})
	b := audioGateBook(t, store, "burst", secs(3600), 0, 1)

	const runs = 8
	reasons := make([]string, runs)
	start := make(chan struct{})
	var wg sync.WaitGroup
	for i := range runs {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			// A fresh gate per run, as every organize run has, over one Service.
			reasons[i] = (&audioGate{svc: svc, probesLeft: 10}).heldReason(b, &noopLogger{})
		}()
	}
	close(start)
	wg.Wait()

	if calls.Load() != 1 {
		t.Fatalf("%d concurrent runs probed the row %d times, want 1", runs, calls.Load())
	}
	for i, why := range reasons {
		if why == "" {
			t.Fatalf("run %d released a book whose file still fails", i)
		}
	}
}

// A file with part of its audio missing has a good duration (the header and the
// size say so), so only the missing audio itself can keep it out. The automatic
// runs hold it back, and no copy into the library is made of it on any path,
// the metadata apply's included.
func TestOrganize_MissingAudioIsNotCopiedIntoTheLibrary(t *testing.T) {
	svc, store, root := setupInPlace(t)
	b := audioGateBook(t, store, "gap", secs(3600), 3600, 0)
	fi, err := os.Stat(b.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(b.FilePath, fi.Size()+4<<20); err != nil {
		t.Fatal(err)
	}
	if err := fileops.CheckNoGap(b.FilePath); !errors.Is(err, fileops.ErrAudioGap) {
		t.Skipf("the test folder's file system does not report holes: %v", err)
	}

	g := &audioGate{svc: svc, probesLeft: 5}
	if why := g.heldReason(b, &noopLogger{}); !strings.Contains(why, "missing") {
		t.Errorf("held = %q, want the missing audio named", why)
	}
	if _, err := svc.OrganizeOneBook(svc.newOrganizer(), b, &noopLogger{}); !errors.Is(err, fileops.ErrAudioGap) {
		t.Errorf("organize err = %v, want ErrAudioGap", err)
	}
	err = filepath.WalkDir(root, func(path string, d os.DirEntry, err error) error {
		if err == nil && !d.IsDir() {
			t.Errorf("%s was written into the library", path)
		}
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
}

// A book already in the library is still renamed: no bytes move in.
func TestOrganize_MissingAudioDoesNotStopARenameInTheLibrary(t *testing.T) {
	svc, store, root := setupInPlace(t)
	b := audioGateBookInLibrary(t, store, root, "gap-in", secs(3600), 3600, 0)
	fi, err := os.Stat(b.FilePath)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(b.FilePath, fi.Size()+4<<20); err != nil {
		t.Fatal(err)
	}
	landing, err := svc.OrganizeOneBook(svc.newOrganizer(), b, &noopLogger{})
	if err != nil || !landing.InPlace {
		t.Fatalf("landing = %+v, err = %v", landing, err)
	}
}

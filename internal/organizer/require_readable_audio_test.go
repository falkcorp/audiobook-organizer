// file: internal/organizer/require_readable_audio_test.go
// version: 1.0.0
// guid: b81e4c70-5d29-4a63-9f0b-3a7d62e1c845
// last-edited: 2026-12-02

package organizer

import (
	"context"
	"errors"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
)

// audioGateBook adds one organizable book (resolvable author, one book_file
// row) and sets what the audio gate looks at: the book's duration (nil for
// "never measured"), the row's measured duration (0 for none) and how many
// failed duration probes the row has on record.
func audioGateBook(t *testing.T, store *database.PebbleStore, root, id string, bookDuration *int, rowDuration, failedProbes int) *database.Book {
	t.Helper()
	path := filepath.Join(root, "in", id+".mp3")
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
// that was never probed once and storing what it finds. Each row of this table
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
		{"one recorded failed probe: a file fault on record, held even with a book duration", secs(3600), 0, 1, nil, true, false, database.DurationProbeFailed},
		{"file at the probe-failure ceiling: held", secs(3600), 0, database.DeepScanMaxAttempts, nil, true, false, database.DurationUnreadable},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, root := setupInPlace(t)
			probe := tc.probe
			if probe == nil {
				probe = func(string) (*mediainfo.MediaInfo, error) {
					t.Error("the gate probed a row that needed no probe")
					return nil, errors.New("unexpected")
				}
			}
			calls := fakeProbe(t, probe)
			b := audioGateBook(t, store, root, "gate", tc.bookDuration, tc.rowDuration, tc.failed)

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
	svc, store, root := setupInPlace(t)
	fakeProbe(t, realProbe(1234))
	b := audioGateBook(t, store, root, "store", nil, 0, 0)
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
	b2 := audioGateBook(t, store, root, "estimate", nil, 0, 0)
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
	svc, store, root := setupInPlace(t)
	calls := fakeProbe(t, realProbe(60))
	a := audioGateBook(t, store, root, "budget-a", nil, 0, 0)
	b := audioGateBook(t, store, root, "budget-b", nil, 0, 0)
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
	svc, store, root := setupInPlace(t)
	calls := fakeProbe(t, realProbe(60))
	noDuration := audioGateBook(t, store, root, "manual-a", nil, 0, 0)
	unreadable := audioGateBook(t, store, root, "manual-b", secs(3600), 0, database.DeepScanMaxAttempts)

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
	svc, store, root := setupInPlace(t)
	b := audioGateBook(t, store, root, "gone", secs(3600), 0, database.DeepScanMaxAttempts)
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
	_, store, root := setupInPlace(t)
	b := audioGateBook(t, store, root, "flaky", secs(3600), 0, 0)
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
	svc, store, root := setupInPlace(t)
	b := audioGateBook(t, store, root, "tally", nil, 0, 0)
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
// held-back one in Stats.Collisions, which is how the scan op's result shows it.
func TestPerformOrganizeStats_RequireReadableAudioReportsHeldBackBooks(t *testing.T) {
	svc, store, root := setupInPlace(t)
	fakeProbe(t, func(string) (*mediainfo.MediaInfo, error) { return nil, exec.ErrNotFound })
	good := audioGateBook(t, store, root, "run-good", secs(3600), 3600, 0)
	partial := audioGateBook(t, store, root, "run-partial", nil, 0, 0)

	stats, err := svc.PerformOrganizeStats(context.Background(),
		&Request{BookIDs: []string{good.ID, partial.ID}, RequireReadableAudio: true}, &noopLogger{})
	if err != nil {
		t.Fatalf("PerformOrganizeStats: %v", err)
	}
	if got := stats.Collisions[OutcomeUnreadableAudio]; got != 1 {
		t.Fatalf("Collisions[%s] = %d, want 1 (all: %v)", OutcomeUnreadableAudio, got, stats.Collisions)
	}
	if stats.Total != 1 {
		t.Fatalf("only the book with a duration is attempted, got Total=%d", stats.Total)
	}

	// Without the flag the same two books are both attempted and nothing is held.
	stats, err = svc.PerformOrganizeStats(context.Background(),
		&Request{BookIDs: []string{good.ID, partial.ID}}, &noopLogger{})
	if err != nil {
		t.Fatalf("PerformOrganizeStats without the flag: %v", err)
	}
	if got := stats.Collisions[OutcomeUnreadableAudio]; got != 0 {
		t.Fatalf("flag off must hold nothing back, got %d", got)
	}
}

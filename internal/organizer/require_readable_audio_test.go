// file: internal/organizer/require_readable_audio_test.go
// version: 1.0.0
// guid: b81e4c70-5d29-4a63-9f0b-3a7d62e1c845
// last-edited: 2026-12-02

package organizer

import (
	"context"
	"errors"
	"path/filepath"
	"strings"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// audioGateBook adds one organizable book (resolvable author, one book_file
// row) and sets what the audio gate looks at: the book's duration (nil for
// "never measured") and how many failed duration probes its file has.
func audioGateBook(t *testing.T, store *database.PebbleStore, root, id string, duration *int, failedProbes int) *database.Book {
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
	b.Duration = duration
	if _, err := store.UpdateBook(b.ID, b); err != nil {
		t.Fatalf("set duration: %v", err)
	}
	if failedProbes > 0 {
		files, err := store.GetBookFiles(b.ID)
		if err != nil || len(files) != 1 {
			t.Fatalf("book files: %v %d", err, len(files))
		}
		f := files[0]
		for range failedProbes {
			f.RecordDurationProbeFailure("probe returned 0s")
		}
		if err := store.UpdateBookFile(f.ID, &f); err != nil {
			t.Fatalf("record probe failures: %v", err)
		}
	}
	return b
}

func secs(n int) *int { return &n }

func TestFilter_RequireReadableAudio(t *testing.T) {
	cases := []struct {
		name     string
		duration *int
		failed   int
		held     bool
	}{
		{"measured duration, never probed", secs(3600), 0, false},
		{"no duration at all", nil, 0, true},
		{"duration 0", secs(0), 0, true},
		{"measured duration, one failed probe", secs(3600), 1, false},
		{"measured duration, file at the probe-failure ceiling", secs(3600), database.DeepScanMaxAttempts, true},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			svc, store, root := setupInPlace(t)
			b := audioGateBook(t, store, root, "gate", tc.duration, tc.failed)

			toOrganize, _, heldBack := svc.filterBooksNeedingOrganization(
				[]database.Book{*b}, &noopLogger{}, filterOptions{requireReadableAudio: true})
			if tc.held {
				if len(toOrganize) != 0 || heldBack.unreadableAudio != 1 {
					t.Fatalf("want the book held back and counted, got organize=%d heldBack=%+v", len(toOrganize), heldBack)
				}
			} else if len(toOrganize) != 1 || heldBack.unreadableAudio != 0 {
				t.Fatalf("want the book organized, got organize=%d heldBack=%+v", len(toOrganize), heldBack)
			}
		})
	}
}

// The gate is flag-scoped to auto-organize. A manual organize, whose caller chose
// the book, keeps organizing a book with no duration.
func TestFilter_AudioGateIsOffByDefault(t *testing.T) {
	svc, store, root := setupInPlace(t)
	noDuration := audioGateBook(t, store, root, "manual-a", nil, 0)
	unreadable := audioGateBook(t, store, root, "manual-b", secs(3600), database.DeepScanMaxAttempts)

	toOrganize, _, heldBack := svc.filterBooksNeedingOrganization(
		[]database.Book{*noDuration, *unreadable}, &noopLogger{}, filterOptions{})
	if len(toOrganize) != 2 || heldBack.unreadableAudio != 0 {
		t.Fatalf("without the flag both books organize, got organize=%d heldBack=%+v", len(toOrganize), heldBack)
	}
}

// A missing file row is a stale pointer, not unreadable audio: only PRESENT
// files can make a book unreadable.
func TestFilter_AudioGateIgnoresMissingFileRows(t *testing.T) {
	svc, store, root := setupInPlace(t)
	b := audioGateBook(t, store, root, "gone", secs(3600), database.DeepScanMaxAttempts)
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
	b := audioGateBook(t, store, root, "flaky", secs(3600), 0)
	svc := NewService(&failingBookFilesStore{PebbleStore: store, err: errors.New("injected: book_file read failed")})
	if why := svc.audioNotKnownReadable(b, &noopLogger{}); why != "" {
		t.Fatalf("a file-row read error must not refuse a book with a measured duration, got %q", why)
	}
	b.Duration = nil
	if why := svc.audioNotKnownReadable(b, &noopLogger{}); why == "" {
		t.Fatal("no duration is still refused, whatever the file rows say")
	}
}

// The held-back books reach the run summary as their own outcome, so an operator
// reading the scan result sees them instead of a silently shorter organize.
func TestFilter_UnreadableAudioReachesTheSummaryTally(t *testing.T) {
	svc, store, root := setupInPlace(t)
	b := audioGateBook(t, store, root, "tally", nil, 0)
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
	good := audioGateBook(t, store, root, "run-good", secs(3600), 0)
	partial := audioGateBook(t, store, root, "run-partial", nil, 0)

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

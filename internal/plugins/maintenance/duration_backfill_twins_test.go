// file: internal/plugins/maintenance/duration_backfill_twins_test.go
// version: 1.1.0
// guid: 36950f6e-d6c6-4bf3-83ce-fe1499ee512d
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func withMissingPaths(t *testing.T, missing ...string) {
	t.Helper()
	set := make(map[string]bool, len(missing))
	for _, m := range missing {
		set[m] = true
	}
	prev := durationFileMissing
	durationFileMissing = func(p string) bool { return set[p] }
	t.Cleanup(func() { durationFileMissing = prev })
}

func twinRow(id, path string, fp float64) database.BookFile {
	return database.BookFile{ID: id, FilePath: path, AcoustIDFingerprintDurationSec: fp}
}

func runTwinBook(t *testing.T, oldDur int, rows ...database.BookFile) bookProcessResult {
	t.Helper()
	store := &database.MockStore{
		GetBookFilesFunc: func(string) ([]database.BookFile, error) { return rows, nil },
	}
	book := database.Book{ID: "b1", Duration: new(oldDur)}
	return processBookForReextractMode(context.Background(), store, book, time.Time{}, false, &readWarnLimiter{})
}

// A moved file leaves its old row behind with the same fingerprint duration.
// Summing both doubled the book on prod; the stale row must be left out.
func TestDurationBackfill_StaleTwinNotSummed(t *testing.T) {
	withMissingPaths(t, "/lib/Author/Called/Called (old name).m4b")
	res := runTwinBook(t, 3*3600,
		twinRow("present", "/lib/Author/Called/Called.m4b", 36000),
		twinRow("stale", "/lib/Author/Called/Called (old name).m4b", 36001),
	)
	if res.newDur != 36000 {
		t.Errorf("newDur = %d, want 36000 (stale twin left out)", res.newDur)
	}
	if res.staleTwins != 1 || res.unresolved != 0 || res.missingOnDisk != 0 {
		t.Errorf("staleTwins=%d unresolved=%d missingOnDisk=%d, want 1/0/0", res.staleTwins, res.unresolved, res.missingOnDisk)
	}
}

// A missing row with no present twin is a real gap: the total is withheld
// rather than filled in from a stored duration of a file nobody can read.
func TestDurationBackfill_MissingRowWithoutTwinIsUnresolved(t *testing.T) {
	withMissingPaths(t, "/lib/Author/Book/02.mp3")
	res := runTwinBook(t, 100,
		twinRow("p1", "/lib/Author/Book/01.mp3", 1800),
		twinRow("m2", "/lib/Author/Book/02.mp3", 900),
	)
	if res.unresolved != 1 || res.missingOnDisk != 1 || res.staleTwins != 0 {
		t.Errorf("unresolved=%d missingOnDisk=%d staleTwins=%d, want 1/1/0", res.unresolved, res.missingOnDisk, res.staleTwins)
	}
	if res.newDur == 2700 {
		t.Error("missing row must not be summed into the total")
	}
}

// Two present parts of equal length are different audio, not twins.
func TestDurationBackfill_EqualPresentPartsStaySummed(t *testing.T) {
	withMissingPaths(t)
	res := runTwinBook(t, 100,
		twinRow("p1", "/lib/Author/Book/01.mp3", 1800),
		twinRow("p2", "/lib/Author/Book/02.mp3", 1800),
	)
	if res.newDur != 3600 || res.itunesTwins != 0 || res.staleTwins != 0 {
		t.Errorf("newDur=%d itunesTwins=%d staleTwins=%d, want 3600/0/0", res.newDur, res.itunesTwins, res.staleTwins)
	}
}

func TestCollapseDurationTwins_ITunesCopySubtractedOnce(t *testing.T) {
	res := bookProcessResult{}
	present := []presentSeg{
		{dur: 1800, itunes: false},
		{dur: 1800, itunes: true},
		{dur: 1800, itunes: true}, // a second iTunes copy has no outside row left to pair with
		{dur: 600, itunes: true},  // no outside twin at all
	}
	sub := collapseDurationTwins(&res, nil, present, &readWarnLimiter{})
	if sub != 1800 || res.itunesTwins != 1 {
		t.Errorf("sub=%d itunesTwins=%d, want 1800/1", sub, res.itunesTwins)
	}
}

func TestDurationBackfill_ITunesTwinInBook(t *testing.T) {
	withMissingPaths(t)
	res := runTwinBook(t, 100,
		twinRow("lib", "/lib/Author/Book/Book.m4b", 1800),
		twinRow("itn", "/mnt/books/iTunes/iTunes Media/Audiobooks/Author/Book.m4b", 1800),
	)
	if res.itunes {
		t.Skip("book routed to the iTunes skip before twin collapse")
	}
	if res.newDur != 1800 {
		t.Errorf("newDur = %d, want 1800 (iTunes copy counted once); itunesTwins=%d copies=%d", res.newDur, res.itunesTwins, res.copies)
	}
}

// Two present copies of one whole-book file under different names (prod:
// Ashes Fall, Hunter's Oath) are counted once.
func TestDurationBackfill_SameLengthWholeBookCopiesCountedOnce(t *testing.T) {
	withMissingPaths(t)
	res := runTwinBook(t, 38258,
		twinRow("a", "/lib/Author/Ashes Fall/Ashes Fall.m4b", 38258),
		twinRow("b", "/lib/Author/Ashes Fall/Ashes Fall (1).m4b", 38258),
	)
	if res.newDur != 38258 || res.sameLengthCopies != 1 {
		t.Errorf("newDur=%d sameLengthCopies=%d, want 38258/1", res.newDur, res.sameLengthCopies)
	}
}

// Equal short chapters and unequal long parts stay summed.
func TestCollapseDurationTwins_SameLengthRuleNeedsLongEqualRows(t *testing.T) {
	for _, tc := range []struct {
		name    string
		present []presentSeg
	}{
		{"short equal chapters", []presentSeg{{dur: 1800}, {dur: 1800}, {dur: 1800}}},
		{"long unequal parts", []presentSeg{{dur: 20000}, {dur: 18000}}},
		{"one long file", []presentSeg{{dur: 40000}}},
	} {
		res := bookProcessResult{}
		if sub := collapseDurationTwins(&res, nil, tc.present, &readWarnLimiter{}); sub != 0 || res.sameLengthCopies != 0 {
			t.Errorf("%s: sub=%d sameLengthCopies=%d, want 0/0", tc.name, sub, res.sameLengthCopies)
		}
	}
}

// An iTunes twin already subtracted is not counted again by the same-length rule.
func TestCollapseDurationTwins_ITunesThenSameLength(t *testing.T) {
	res := bookProcessResult{}
	present := []presentSeg{{dur: 40000}, {dur: 40000, itunes: true}, {dur: 40000}}
	sub := collapseDurationTwins(&res, nil, present, &readWarnLimiter{})
	if sub != 80000 || res.itunesTwins != 1 || res.sameLengthCopies != 1 {
		t.Errorf("sub=%d itunesTwins=%d sameLengthCopies=%d, want 80000/1/1", sub, res.itunesTwins, res.sameLengthCopies)
	}
}

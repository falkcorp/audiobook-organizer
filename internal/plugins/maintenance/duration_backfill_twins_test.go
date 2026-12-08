// file: internal/plugins/maintenance/duration_backfill_twins_test.go
// version: 1.2.0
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

func TestSizeTwins(t *testing.T) {
	for _, tc := range []struct {
		name string
		a, b presentSeg
		want bool
	}{
		{"identical size and duration", presentSeg{dur: 2663, size: 86981412}, presentSeg{dur: 2663, size: 86981412}, true},
		{"128 bytes apart", presentSeg{dur: 3084, size: 100000000}, presentSeg{dur: 3085, size: 100000128}, true},
		{"same size, durations 2% apart", presentSeg{dur: 76316, size: 1212042367}, presentSeg{dur: 77871, size: 1212042367}, true},
		{"same size, durations 10% apart", presentSeg{dur: 40000, size: 5000000}, presentSeg{dur: 44000, size: 5000000}, false},
		{"sizes 1% apart", presentSeg{dur: 3000, size: 50000000}, presentSeg{dur: 3000, size: 50500000}, false},
		{"unknown size", presentSeg{dur: 3000}, presentSeg{dur: 3000}, false},
	} {
		if got := sizeTwins(tc.a, tc.b); got != tc.want {
			t.Errorf("%s: sizeTwins = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// A short book kept twice at one size is counted once, the iTunes copy is
// the one dropped, and many equal chapters are never judged on size.
func TestCollapseDurationTwins_SizeRule(t *testing.T) {
	res := bookProcessResult{}
	sub := collapseDurationTwins(&res, nil, []presentSeg{{dur: 2663, size: 86981412}, {dur: 2663, size: 86981412}}, &readWarnLimiter{})
	if sub != 2663 || res.sizeTwins != 1 {
		t.Errorf("two copies: sub=%d sizeTwins=%d, want 2663/1", sub, res.sizeTwins)
	}

	res = bookProcessResult{}
	sub = collapseDurationTwins(&res, nil, []presentSeg{{dur: 77871, size: 1261518827, itunes: true}, {dur: 79434, size: 1261518827}}, &readWarnLimiter{})
	if sub != 77871 || res.sizeTwins != 1 || res.itunesTwins != 0 {
		t.Errorf("iTunes copy: sub=%d sizeTwins=%d itunesTwins=%d, want 77871/1/0", sub, res.sizeTwins, res.itunesTwins)
	}

	res = bookProcessResult{}
	chapters := []presentSeg{{dur: 1800, size: 28800000}, {dur: 1800, size: 28800000}, {dur: 1800, size: 28800000}, {dur: 1800, size: 28800000}}
	if sub := collapseDurationTwins(&res, nil, chapters, &readWarnLimiter{}); sub != 0 {
		t.Errorf("4 equal chapters: sub=%d, want 0", sub)
	}
}

func TestPartNumbered(t *testing.T) {
	for _, tc := range []struct {
		a, b string
		want bool
	}{
		{"Book - 01.mp3", "Book - 02.mp3", true},
		{"Part 1.m4b", "Part 2.m4b", true},
		{"Book.m4b", "Book (1).m4b", false},
		{"Book.m4b", "Book_copy2.m4b", false},
		{"01 Titan.mp3", "UnderVerse Titan.m4b", false},
	} {
		if got := partNumbered(tc.a, tc.b); got != tc.want {
			t.Errorf("partNumbered(%q, %q) = %v, want %v", tc.a, tc.b, got, tc.want)
		}
	}
	// Equal-size halves of a split book are not size twins.
	if sizeTwins(presentSeg{dur: 20000, size: 3e8, name: "Book Part 1.mp3"}, presentSeg{dur: 20000, size: 3e8, name: "Book Part 2.mp3"}) {
		t.Error("split halves must not be size twins")
	}
}

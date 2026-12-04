// file: internal/chapterverify/detect_test.go
// version: 1.0.0
// guid: d4b7f1a9-6e30-4c85-b2d7-0a8c5e3f9162
// last-edited: 2026-12-03

package chapterverify

import (
	"reflect"
	"testing"
)

func detect(t *testing.T, gaps []Gap, says []announce) Detection {
	t.Helper()
	wins, err := PlanGapWindows(gaps, 5000, DefaultPlanConfig())
	if err != nil {
		t.Fatal(err)
	}
	det, err := DetectChapters(gaps, render(wins, says), 5000, DefaultDetectConfig())
	if err != nil {
		t.Fatal(err)
	}
	return det
}

func TestDetectChapters(t *testing.T) {
	gaps := []Gap{
		{95, 98},     // chapter one, spoken title in the same segment
		{400, 402.5}, // chapter two, title in the next segment
		{700, 703},   // prologue-style heading with no number
		{1000, 1002}, // a pause inside a chapter
		{1500, 1503}, // a pause where the narrator says a sentence
		{2000, 2003}, // chapter announced by number only
	}
	says := []announce{
		{at: 98.3, text: "Chapter One. The Long Halloween."},
		{at: 402.8, dur: 1.5, text: "Chapter Two."},
		{at: 404.6, dur: 3, text: "The Dark Knight Returns."},
		{at: 703.2, text: "Epilogue."},
		narration(1002.5),
		narration(1503.5),
		{at: 2003.4, text: "Chapter twenty-one"},
	}
	det := detect(t, gaps, says)

	var got []Chapter
	for _, c := range det.Chapters {
		got = append(got, c.Chapter)
	}
	want := []Chapter{
		{StartSec: 98, Title: "Chapter 1: The Long Halloween"},
		{StartSec: 402.5, Title: "Chapter 2: The Dark Knight Returns"},
		{StartSec: 703, Title: "Epilogue"},
		{StartSec: 2003, Title: "Chapter 21"},
	}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("chapters = %+v\nwant     %+v", got, want)
	}
	for i, wantGap := range []int{0, 1, 2, 5} {
		if det.Chapters[i].GapIndex != wantGap {
			t.Errorf("chapter %d from gap %d, want %d", i, det.Chapters[i].GapIndex, wantGap)
		}
	}
	if len(det.Gaps) != len(gaps) {
		t.Fatalf("want a result for every gap, got %d", len(det.Gaps))
	}
	for _, i := range []int{3, 4} {
		if det.Gaps[i].Accepted || det.Gaps[i].Reason != ReasonNoAnnouncement {
			t.Errorf("gap %d = %+v, want rejected no_announcement", i, det.Gaps[i])
		}
	}
}

func TestDetectChaptersUnsortedGapsAreOrdered(t *testing.T) {
	gaps := []Gap{{400, 402}, {95, 98}}
	det := detect(t, gaps, []announce{
		{at: 98.2, text: "Chapter One."},
		{at: 402.2, text: "Chapter Two."},
	})
	if len(det.Chapters) != 2 || det.Chapters[0].StartSec != 98 || det.Chapters[1].StartSec != 402 {
		t.Fatalf("chapters = %+v", det.Chapters)
	}
	// GapIndex is the position in the slice that was passed in, as the planner's.
	if det.Chapters[0].GapIndex != 1 || det.Chapters[1].GapIndex != 0 {
		t.Fatalf("gap indexes = %d, %d; want 1, 0", det.Chapters[0].GapIndex, det.Chapters[1].GapIndex)
	}
	if det.Gaps[0].GapIndex != 1 || det.Gaps[1].GapIndex != 0 {
		t.Fatalf("gap results are in time order carrying input indexes: %+v", det.Gaps)
	}
}

// An announcement before the end of a gap belongs to the gap before it: the
// narrator said "Chapter seven" and then paused, and the chapter starts at the
// silence before the words, not after them.
func TestDetectChaptersAnnouncementBeforeGapIsRefused(t *testing.T) {
	gaps := []Gap{{690, 693}, {697, 700}}
	det := detect(t, gaps, []announce{{at: 693.4, dur: 2, text: "Chapter Seven."}})
	if len(det.Chapters) != 1 || det.Chapters[0].StartSec != 693 {
		t.Fatalf("chapters = %+v gaps = %+v", det.Chapters, det.Gaps)
	}
	if det.Gaps[1].Accepted {
		t.Fatalf("the second gap came after the announcement: %+v", det.Gaps[1])
	}
}

// Two gaps that both reach one spoken announcement keep the nearer one.
func TestDetectChaptersDuplicateAnnouncement(t *testing.T) {
	gaps := []Gap{{698, 701}, {702, 704}}
	det := detect(t, gaps, []announce{{at: 704.2, text: "Chapter Nine."}})
	if len(det.Chapters) != 1 || det.Chapters[0].StartSec != 704 {
		t.Fatalf("chapters = %+v", det.Chapters)
	}
	if det.Gaps[0].Accepted || det.Gaps[0].Reason != ReasonDuplicate {
		t.Fatalf("gap 0 = %+v", det.Gaps[0])
	}
}

func TestDetectChaptersTooClose(t *testing.T) {
	gaps := []Gap{{899, 900}, {900.2, 900.5}}
	det := detect(t, gaps, []announce{
		{at: 900.05, dur: 0.3, text: "Chapter Five."},
		{at: 900.6, dur: 0.3, text: "Chapter Six."},
	})
	if len(det.Chapters) != 1 || det.Chapters[0].Title != "Chapter 5" {
		t.Fatalf("chapters = %+v gaps = %+v", det.Chapters, det.Gaps)
	}
	if det.Gaps[1].Reason != ReasonTooClose {
		t.Fatalf("gap 1 = %+v", det.Gaps[1])
	}
}

func TestDetectChaptersIgnoresProviderStyleTitles(t *testing.T) {
	// With no provider title, a bare sentence is never a chapter.
	det := detect(t, []Gap{{95, 98}}, []announce{{at: 98.3, text: "The Long Halloween."}})
	if len(det.Chapters) != 0 {
		t.Fatalf("chapters = %+v", det.Chapters)
	}
}

func TestDetectChaptersInputErrors(t *testing.T) {
	cfg := DefaultDetectConfig()
	for name, gaps := range map[string][]Gap{
		"backwards": {{10, 5}},
		"empty":     {{10, 10}},
		"negative":  {{-1, 5}},
		"past end":  {{4990, 5001}},
		"overlap":   {{10, 20}, {15, 25}},
	} {
		if _, err := DetectChapters(gaps, nil, 5000, cfg); err == nil {
			t.Errorf("%s: want an error", name)
		}
	}
	if _, err := DetectChapters(nil, nil, 0, cfg); err == nil {
		t.Error("zero total: want an error")
	}
	bad := cfg
	bad.MinChapterSec = -1
	if _, err := DetectChapters(nil, nil, 5000, bad); err == nil {
		t.Error("negative MinChapterSec: want an error")
	}
	det, err := DetectChapters(nil, nil, 5000, cfg)
	if err != nil || len(det.Chapters) != 0 {
		t.Errorf("no gaps: %+v %v", det, err)
	}
}

func TestPlanGapWindows(t *testing.T) {
	gaps := []Gap{{95, 98}, {100, 103}, {400, 402}}
	wins, err := PlanGapWindows(gaps, 1000, DefaultPlanConfig())
	if err != nil {
		t.Fatal(err)
	}
	// The first window is the implicit boundary at the start of the book.
	want := []Window{{0, 15, []int{StartOfBook}}, {93, 118, []int{0, 1}}, {397, 417, []int{2}}}
	if !reflect.DeepEqual(wins, want) {
		t.Fatalf("windows = %+v, want %+v", wins, want)
	}
}

// The next segment is read as a chapter's title only when it follows at once
// and is entirely a title.
func TestDetectChaptersTitleInNextSegment(t *testing.T) {
	tests := []struct {
		name string
		next announce
		want string
	}{
		{"title follows at once", announce{at: 404.6, dur: 2, text: "The Dark Knight Returns."}, "Chapter 2: The Dark Knight Returns"},
		{"title follows after a long pause", announce{at: 409, dur: 2, text: "The Dark Knight Returns."}, "Chapter 2"},
		{"narration follows", announce{at: 404.6, dur: 4, text: "Bruce Wayne watched the city from the rooftop."}, "Chapter 2"},
		{"short capitalised narration is not a title unless it is the whole segment",
			announce{at: 404.6, dur: 4, text: "Bruce stared at the ceiling."}, "Chapter 2"},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			det := detect(t, []Gap{{400, 402.5}}, []announce{{at: 402.8, dur: 1.5, text: "Chapter Two."}, tc.next})
			if len(det.Chapters) != 1 || det.Chapters[0].Title != tc.want {
				t.Fatalf("chapters = %+v, want title %q", det.Chapters, tc.want)
			}
		})
	}
}

// A gap that runs to the end of the book has no chapter after it. The planner
// used to fail on it ("boundary 1 at 3600 s is outside the book") while the
// detector took it; now both drop it, and the detector says why.
func TestTrailingGapIsDroppedByPlannerAndDetector(t *testing.T) {
	gaps := []Gap{{1795, 1800}, {3590, 3600}}
	wins, err := PlanGapWindows(gaps, 3600, DefaultPlanConfig())
	if err != nil {
		t.Fatal(err)
	}
	want := []Window{{0, 15, []int{StartOfBook}}, {1795, 1815, []int{0}}}
	if !reflect.DeepEqual(wins, want) {
		t.Fatalf("windows = %+v, want %+v", wins, want)
	}
	det, err := DetectChapters(gaps, render(wins, []announce{{at: 1800.3, text: "Chapter One."}}), 3600, DefaultDetectConfig())
	if err != nil {
		t.Fatal(err)
	}
	if len(det.Gaps) != 2 || det.Gaps[1].Accepted || det.Gaps[1].Reason != ReasonTrailingGap || det.Gaps[1].GapIndex != 1 {
		t.Fatalf("gaps = %+v", det.Gaps)
	}
	if len(det.Chapters) != 1 || det.Chapters[0].StartSec != 1800 {
		t.Fatalf("chapters = %+v", det.Chapters)
	}
	// A gap past the end is still an error in both.
	if _, err := PlanGapWindows([]Gap{{3590, 3601}}, 3600, DefaultPlanConfig()); err == nil {
		t.Error("PlanGapWindows: a gap past the end must be an error")
	}
	// And the planner now judges overlap and bad gaps as the detector does.
	if _, err := PlanGapWindows([]Gap{{10, 20}, {15, 25}}, 3600, DefaultPlanConfig()); err == nil {
		t.Error("PlanGapWindows: overlapping gaps must be an error")
	}
	if _, err := PlanGapWindows([]Gap{{10, 5}}, 3600, DefaultPlanConfig()); err == nil {
		t.Error("PlanGapWindows: a backwards gap must be an error")
	}
}

// The start of the book is a boundary. These are the reviewer's inputs.
func TestDetectChaptersStartOfBook(t *testing.T) {
	t.Run("first chapter with no silence before it", func(t *testing.T) {
		det := detect(t, []Gap{{1795, 1800}}, []announce{
			{at: 0.5, dur: 2, text: "Chapter One."},
			{at: 1800.3, text: "Chapter Two."},
		})
		if len(det.Chapters) != 2 {
			t.Fatalf("chapters = %+v start = %+v", det.Chapters, det.Start)
		}
		first := det.Chapters[0]
		if first.StartSec != 0 || first.Title != "Chapter 1" || first.GapIndex != StartOfBook {
			t.Fatalf("first = %+v", first)
		}
		if det.Start == nil || !det.Start.Accepted || det.Chapters[1].StartSec != 1800 || det.Chapters[1].GapIndex != 0 {
			t.Fatalf("start = %+v second = %+v", det.Start, det.Chapters[1])
		}
		if len(det.Gaps) != 1 {
			t.Fatalf("Gaps is one entry per input gap, got %d", len(det.Gaps))
		}
	})
	t.Run("leading silence belongs to the first chapter", func(t *testing.T) {
		det := detect(t, []Gap{{0, 1.5}}, []announce{{at: 1.8, dur: 2, text: "Chapter One."}})
		if len(det.Chapters) != 1 || det.Chapters[0].StartSec != 0 || det.Chapters[0].GapIndex != 0 {
			t.Fatalf("chapters = %+v", det.Chapters)
		}
		if det.Start != nil {
			t.Fatalf("a gap at 0 s is the start of the book already: %+v", det.Start)
		}
	})
	t.Run("a long leading silence is still matched at its end", func(t *testing.T) {
		// Eight seconds of silence is past the 6 s tolerance of a match at 0 s.
		det := detect(t, []Gap{{0, 8}}, []announce{{at: 8.3, dur: 2, text: "Chapter One."}})
		if len(det.Chapters) != 1 || det.Chapters[0].StartSec != 0 || det.Chapters[0].Evidence.OffsetSec < 0.2 {
			t.Fatalf("chapters = %+v", det.Chapters)
		}
	})
	t.Run("credits then silence then chapter: nothing is invented at 0", func(t *testing.T) {
		det := detect(t, []Gap{{95, 98}}, []announce{{at: 98.3, text: "Chapter One."}})
		if len(det.Chapters) != 1 || det.Chapters[0].StartSec != 98 {
			t.Fatalf("chapters = %+v", det.Chapters)
		}
		if det.Start == nil || det.Start.Accepted || det.Start.GapIndex != StartOfBook {
			t.Fatalf("start = %+v", det.Start)
		}
	})
	t.Run("a gap just inside the start takes the announcement it is nearest to", func(t *testing.T) {
		det := detect(t, []Gap{{0.2, 0.5}}, []announce{{at: 0.3, dur: 0.4, text: "Chapter One."}})
		if len(det.Chapters) != 1 || det.Chapters[0].GapIndex != 0 || det.Start == nil || det.Start.Accepted {
			t.Fatalf("chapters = %+v start = %+v", det.Chapters, det.Start)
		}
	})
	t.Run("a chapter closer than the minimum to the start is too close", func(t *testing.T) {
		det := detect(t, []Gap{{0.2, 0.8}}, []announce{
			{at: 0.1, dur: 0.3, text: "Chapter One."},
			{at: 0.9, dur: 0.3, text: "Chapter Two."},
		})
		if len(det.Chapters) != 1 || det.Chapters[0].GapIndex != StartOfBook || det.Gaps[0].Reason != ReasonTooClose {
			t.Fatalf("chapters = %+v gaps = %+v", det.Chapters, det.Gaps)
		}
	})
	t.Run("planner windows for the start merge with a near gap", func(t *testing.T) {
		wins, err := PlanGapWindows([]Gap{{8, 10}}, 3600, DefaultPlanConfig())
		if err != nil {
			t.Fatal(err)
		}
		want := []Window{{0, 25, []int{StartOfBook, 0}}}
		if !reflect.DeepEqual(wins, want) {
			t.Fatalf("windows = %+v, want %+v", wins, want)
		}
	})
}

// Detecting and matching share one claiming step, so a set of gaps and the same
// set as chapters must agree on which boundaries an announcement confirms.
func TestDetectChaptersClaimsLikeMatchChapters(t *testing.T) {
	gaps := []Gap{{698, 700}, {703, 706}}
	says := []announce{{at: 704.5, dur: 2, text: "Chapter Nine."}}
	det := detect(t, gaps, says)

	chapters := []Chapter{{StartSec: 700}, {StartSec: 706}}
	wins, err := PlanWindows(chapters, 5000, DefaultPlanConfig())
	if err != nil {
		t.Fatal(err)
	}
	rs, err := MatchChapters(chapters, render(wins, says), MatchConfig{EarlySec: 1, LateSec: 6})
	if err != nil {
		t.Fatal(err)
	}
	for i := range rs {
		if rs[i].Confirmed != det.Gaps[i].Accepted || rs[i].Reason != det.Gaps[i].Reason {
			t.Errorf("boundary %d: match says %v/%s, detect says %v/%s", i, rs[i].Confirmed, rs[i].Reason, det.Gaps[i].Accepted, det.Gaps[i].Reason)
		}
	}
	if confirmedCount(rs) != 1 {
		t.Fatalf("one announcement, one boundary: %+v", rs)
	}
}

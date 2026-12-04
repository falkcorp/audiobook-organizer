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
	want := []Window{{93, 118, []int{0, 1}}, {397, 417, []int{2}}}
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

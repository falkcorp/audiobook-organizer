// file: internal/chapterverify/match_test.go
// version: 1.0.0
// guid: 3e9a7d54-c0b2-4a18-9f6e-b5d8c1e2a407
// last-edited: 2026-12-03

package chapterverify

import (
	"fmt"
	"math"
	"strings"
	"testing"
)

// matchSingle matches one chapter against transcripts. The matcher only takes a
// whole set, because claiming an announcement needs to see every boundary.
func matchSingle(ch Chapter, trs []Transcript, cfg MatchConfig) (BoundaryResult, error) {
	rs, err := MatchChapters([]Chapter{ch}, trs, cfg)
	if err != nil {
		return BoundaryResult{}, err
	}
	return rs[0], nil
}

// matchOne runs the matcher on a single boundary at 100 s whose window is
// [95, 115]. The segments' times are relative to the clip, so a heading said
// at 100.0 s has Start 5.
func matchOne(t *testing.T, title string, segs ...Segment) BoundaryResult {
	t.Helper()
	tr := []Transcript{{Window: Window{StartSec: 95, EndSec: 115, Boundaries: []int{0}}, Segments: segs}}
	r, err := matchSingle(Chapter{StartSec: 100, Title: title}, tr, DefaultMatchConfig())
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func seg(start, end float64, text string) Segment { return Segment{Start: start, End: end, Text: text} }

func TestMatchBoundaryAnnouncements(t *testing.T) {
	tests := []struct {
		name        string
		title       string
		text        string
		wantOK      bool
		wantKeyword string
		wantNumber  int
		wantTitle   string
	}{
		{name: "chapter word", text: "Chapter One. The Long Halloween.", wantOK: true, wantKeyword: "chapter", wantNumber: 1, wantTitle: "The Long Halloween"},
		{name: "chapter digits", text: "Chapter 7.", wantOK: true, wantKeyword: "chapter", wantNumber: 7},
		{name: "chapter hyphenated number", text: "Chapter twenty-one.", wantOK: true, wantKeyword: "chapter", wantNumber: 21},
		{name: "chapter number with title", text: "Chapter 12: Hush", wantOK: true, wantKeyword: "chapter", wantNumber: 12, wantTitle: "Hush"},
		{name: "lowercase from the recogniser", text: "chapter seven.", wantOK: true, wantKeyword: "chapter", wantNumber: 7},
		{name: "roman part", text: "Part II.", wantOK: true, wantKeyword: "part", wantNumber: 2},
		{name: "roman book with title", text: "Book IV. Knightfall", wantOK: true, wantKeyword: "book", wantNumber: 4, wantTitle: "Knightfall"},
		{name: "roman chapter", text: "Chapter XXI.", wantOK: true, wantKeyword: "chapter", wantNumber: 21},
		{name: "part word", text: "Part Two. Year Two.", wantOK: true, wantKeyword: "part", wantNumber: 2, wantTitle: "Year Two"},
		{name: "prologue", text: "Prologue.", wantOK: true, wantKeyword: "prologue"},
		{name: "epilogue", text: "Epilogue.", wantOK: true, wantKeyword: "epilogue"},
		{name: "interlude", text: "Interlude.", wantOK: true, wantKeyword: "interlude"},
		{name: "afterword", text: "Afterword.", wantOK: true, wantKeyword: "afterword"},
		{name: "heading after a sentence in the same segment", text: "And so it ended. Chapter Three. The Cult.", wantOK: true, wantKeyword: "chapter", wantNumber: 3, wantTitle: "The Cult"},
		{name: "mid-sentence chapter reference", text: "In this chapter of my life, Bruce said nothing."},
		{name: "mid-sentence numbered reference", text: "Bruce read chapter seven of the manual twice."},
		{name: "sentence-initial heading word starting narration", text: "Chapter seven of the manual described the cowl."},
		{name: "heading word with no number", text: "Part of me wondered about Gotham."},
		{name: "book as a verb", text: "Book him, Gordon said."},
		{name: "pronoun that looks like a numeral", text: "Book I wanted to read was gone."},
		{name: "track marker is not narration", text: "Track 7."},
		{name: "disc marker is not narration", text: "Disc 2."},
		{name: "bare numbered heading is not spoken", text: "12. The Cowl"},
		{name: "plain narration", text: "Bruce Wayne watched the city from the rooftop."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := matchOne(t, tc.title, seg(5, 8, tc.text))
			if r.Confirmed != tc.wantOK {
				t.Fatalf("Confirmed = %v (reason %s, evidence %+v), want %v", r.Confirmed, r.Reason, r.Evidence, tc.wantOK)
			}
			if !tc.wantOK {
				if r.Reason != ReasonNoAnnouncement {
					t.Fatalf("reason = %s, want %s", r.Reason, ReasonNoAnnouncement)
				}
				return
			}
			ev := r.Evidence
			if ev == nil || ev.Kind != EvidenceMarker || ev.Keyword != tc.wantKeyword || ev.Number != tc.wantNumber || ev.SpokenTitle != tc.wantTitle {
				t.Fatalf("evidence = %+v, want marker %s %d %q", ev, tc.wantKeyword, tc.wantNumber, tc.wantTitle)
			}
		})
	}
}

// The number grammar must read every number the plan names, spelled in both
// separators, as the number. The expectations come from the test's own
// spelling table, not from the grammar.
func TestMatchBoundaryNumbersOneToOneHundred(t *testing.T) {
	for n := 1; n <= 100; n++ {
		forms := map[string]bool{
			fmt.Sprintf("Chapter %s.", spelled(n, "-")): true,
			fmt.Sprintf("Chapter %s.", spelled(n, " ")): true,
			fmt.Sprintf("Chapter %d.", n):               true,
			fmt.Sprintf("chapter %s", spelled(n, "-")):  true,
		}
		for text := range forms {
			r := matchOne(t, "", seg(5, 8, text+" The Cowl."))
			if !r.Confirmed || r.Evidence.Number != n || r.Evidence.Keyword != "chapter" {
				t.Errorf("%q: got confirmed=%v evidence=%+v, want chapter %d", text, r.Confirmed, r.Evidence, n)
			}
		}
	}
}

func TestMatchBoundaryOffsets(t *testing.T) {
	tests := []struct {
		name       string
		segs       []Segment
		wantOK     bool
		wantOffset float64
		wantReason Reason
	}{
		// Boundary 100 s, window start 95 s, so clip time 5 is offset 0.
		{name: "right at the boundary", segs: []Segment{seg(5, 8, "Chapter One.")}, wantOK: true, wantOffset: 0},
		{name: "narrator pauses first", segs: []Segment{seg(6.5, 9, "Chapter One.")}, wantOK: true, wantOffset: 1.5},
		{name: "provider boundary late", segs: []Segment{seg(2, 5, "Chapter One.")}, wantOK: true, wantOffset: -3},
		{name: "late edge", segs: []Segment{seg(15, 17, "Chapter One.")}, wantOK: true, wantOffset: 10},
		{name: "just past tolerance", segs: []Segment{seg(15.5, 17, "Chapter One.")}, wantReason: ReasonNoSpeech},
		{name: "just past tolerance with narration inside it", segs: []Segment{seg(5, 8, "Bruce Wayne watched the city."), seg(15.5, 17, "Chapter One.")}, wantReason: ReasonNoAnnouncement},
		{name: "early edge", segs: []Segment{seg(0, 2, "Chapter One.")}, wantOK: true, wantOffset: -5},
		{name: "second sentence of a long segment is interpolated",
			segs: []Segment{seg(5, 15, "Gotham was quiet that night. Chapter One.")}, wantOK: true, wantOffset: 7.07},
		{name: "nearest of two headings wins", segs: []Segment{seg(5, 6, "Chapter One."), seg(11, 12, "Chapter Two.")}, wantOK: true, wantOffset: 0},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := matchOne(t, "", tc.segs...)
			if r.Confirmed != tc.wantOK {
				t.Fatalf("Confirmed = %v, reason %s, evidence %+v", r.Confirmed, r.Reason, r.Evidence)
			}
			if !tc.wantOK {
				if r.Reason != tc.wantReason {
					t.Fatalf("reason = %s, want %s", r.Reason, tc.wantReason)
				}
				return
			}
			if math.Abs(r.Evidence.OffsetSec-tc.wantOffset) > 0.1 {
				t.Fatalf("offset = %v, want %v", r.Evidence.OffsetSec, tc.wantOffset)
			}
			if r.Evidence.AtSec != 100+r.Evidence.OffsetSec {
				t.Fatalf("AtSec %v is not boundary + offset %v", r.Evidence.AtSec, r.Evidence.OffsetSec)
			}
		})
	}
}

// A real chapter announcement far from the boundary is evidence about another
// boundary, not this one.
func TestMatchBoundaryFarAnnouncementIsNotAMatch(t *testing.T) {
	tr := []Transcript{{
		Window: Window{StartSec: 95, EndSec: 155},
		Segments: []Segment{
			seg(5, 8, "Bruce Wayne watched the city."),
			seg(45, 48, "Chapter Seven. The Cult."), // 40 s after the boundary
		},
	}}
	r, err := matchSingle(Chapter{StartSec: 100}, tr, DefaultMatchConfig())
	if err != nil {
		t.Fatal(err)
	}
	if r.Confirmed || r.Reason != ReasonNoAnnouncement {
		t.Fatalf("got confirmed=%v reason=%s", r.Confirmed, r.Reason)
	}
}

func TestMatchBoundaryProviderTitles(t *testing.T) {
	tests := []struct {
		name       string
		title      string
		text       string
		wantOK     bool
		wantKind   EvidenceKind
		wantReason Reason

		wantMismatch bool
	}{
		{name: "title read as a heading", title: "The Killing Joke", text: "The Killing Joke.", wantOK: true, wantKind: EvidenceTitle},
		{name: "title inside provider's chapter prefix", title: "Chapter 7: The Killing Joke", text: "The Killing Joke.", wantOK: true, wantKind: EvidenceTitle},
		{name: "one misheard word in a three word title", title: "The Long Halloween", text: "The Long Hallowean.", wantOK: true, wantKind: EvidenceTitle},
		{name: "recogniser punctuation and case", title: "The Court of Owls", text: "the court of owls", wantOK: true, wantKind: EvidenceTitle},
		{name: "long title starting a sentence", title: "A Death in the Family", text: "A death in the family Jason Todd stared at the crowbar.", wantOK: true, wantKind: EvidenceTitle},
		{name: "short title starting narration is not a heading", title: "The Cult", text: "The Cult leader raised both hands."},
		{name: "one word title as narration", title: "Knightfall", text: "Knightfall gripped Gotham."},
		{name: "one word title as a heading", title: "Hush", text: "Hush.", wantOK: true, wantKind: EvidenceTitle},
		{name: "different title", title: "Year One", text: "Dark Victory.", wantReason: ReasonNoAnnouncement},
		{name: "marker beats title when both present", title: "Hush", text: "Chapter Nine. Hush.", wantOK: true, wantKind: EvidenceMarker},
		{name: "provider and narrator agree on a number word", title: "Chapter 7", text: "Chapter seven.", wantOK: true, wantKind: EvidenceMarker},
		{name: "provider and narrator agree on the number, roman", title: "Part 2", text: "Part II.", wantOK: true, wantKind: EvidenceMarker},
		{name: "narrator announces a different chapter number", title: "Chapter 8", text: "Chapter seven.", wantOK: true, wantKind: EvidenceMarker, wantMismatch: true},
		{name: "title read under a conflicting heading number", title: "Chapter 7: The Killing Joke", text: "Chapter 8. The Killing Joke.", wantOK: true, wantKind: EvidenceMarker, wantMismatch: true},
		{name: "different keyword is not a number mismatch", title: "Chapter 8", text: "Part seven.", wantOK: true, wantKind: EvidenceMarker},
		{name: "provider title with only a generic word", title: "Opening Credits", text: "Bruce Wayne watched the city.", wantReason: ReasonNoAnnouncement},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := matchOne(t, tc.title, seg(5, 8, tc.text))
			if r.Confirmed != tc.wantOK {
				t.Fatalf("Confirmed = %v (reason %s, evidence %+v), want %v", r.Confirmed, r.Reason, r.Evidence, tc.wantOK)
			}
			if tc.wantOK {
				if r.Evidence.Kind != tc.wantKind {
					t.Fatalf("kind = %s, want %s", r.Evidence.Kind, tc.wantKind)
				}
				if r.Evidence.NumberMismatch != tc.wantMismatch {
					t.Fatalf("NumberMismatch = %v, want %v (expected %d, heard %d)", r.Evidence.NumberMismatch, tc.wantMismatch, r.Evidence.ExpectedNumber, r.Evidence.Number)
				}
				return
			}
			want := tc.wantReason
			if want == "" {
				want = ReasonNoAnnouncement
			}
			if r.Reason != want {
				t.Fatalf("reason = %s, want %s", r.Reason, want)
			}
		})
	}
}

func TestMatchBoundaryReasons(t *testing.T) {
	win := Window{StartSec: 95, EndSec: 115}
	cfg := DefaultMatchConfig()
	chapter := Chapter{StartSec: 100}

	t.Run("no window covers the boundary", func(t *testing.T) {
		r, _ := matchSingle(chapter, []Transcript{{Window: Window{StartSec: 300, EndSec: 320}, Segments: []Segment{seg(0, 2, "Chapter One.")}}}, cfg)
		if r.Confirmed || r.Reason != ReasonNoTranscript {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("no transcripts at all", func(t *testing.T) {
		r, _ := matchSingle(chapter, nil, cfg)
		if r.Reason != ReasonNoTranscript {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("window covers but nothing was recognised", func(t *testing.T) {
		r, _ := matchSingle(chapter, []Transcript{{Window: win}}, cfg)
		if r.Reason != ReasonNoSpeech {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("blank segments are no speech", func(t *testing.T) {
		r, _ := matchSingle(chapter, []Transcript{{Window: win, Segments: []Segment{seg(5, 8, "   ")}}}, cfg)
		if r.Reason != ReasonNoSpeech {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("speech outside tolerance only", func(t *testing.T) {
		w := Window{StartSec: 95, EndSec: 200}
		r, _ := matchSingle(chapter, []Transcript{{Window: w, Segments: []Segment{seg(80, 85, "Bruce Wayne watched.")}}}, cfg)
		if r.Reason != ReasonNoSpeech {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("invalid config is an error", func(t *testing.T) {
		if _, err := matchSingle(chapter, nil, MatchConfig{EarlySec: -1}); err == nil {
			t.Fatal("want an error")
		}
	})
	t.Run("non finite start is an error", func(t *testing.T) {
		if _, err := MatchChapters([]Chapter{{StartSec: math.NaN()}}, nil, cfg); err == nil {
			t.Fatal("want an error")
		}
	})
}

func TestSplitSentences(t *testing.T) {
	tests := []struct {
		text string
		want []string
	}{
		{"Chapter One. The Long Halloween.", []string{"Chapter One.", "The Long Halloween."}},
		{"One sentence", []string{"One sentence"}},
		{"Costs 7.5 dollars. Next one!", []string{"Costs 7.5 dollars.", "Next one!"}},
		{"Quote said \"stop.\" Then silence.", []string{"Quote said \"stop.\"", "Then silence."}},
		{"  leading space. Trailing  ", []string{"leading space.", "Trailing  "}},
		{"Wait… Chapter Two.", []string{"Wait…", "Chapter Two."}},
		{"", nil},
	}
	for _, tc := range tests {
		var got []string
		for _, s := range splitSentences(tc.text) {
			got = append(got, tc.text[s.start:s.end])
		}
		if strings.Join(got, "|") != strings.Join(tc.want, "|") {
			t.Errorf("%q: got %q, want %q", tc.text, got, tc.want)
		}
	}
}

// matchSet matches several chapters against one transcript whose window starts
// at winStart and runs for winLen seconds. Segment times are clip-relative.
func matchSet(t *testing.T, chapters []Chapter, winStart, winLen float64, segs ...Segment) []BoundaryResult {
	t.Helper()
	tr := []Transcript{{Window: Window{StartSec: winStart, EndSec: winStart + winLen}, Segments: segs}}
	rs, err := MatchChapters(chapters, tr, DefaultMatchConfig())
	if err != nil {
		t.Fatal(err)
	}
	return rs
}

func confirmedCount(rs []BoundaryResult) int {
	n := 0
	for _, r := range rs {
		if r.Confirmed {
			n++
		}
	}
	return n
}

// One spoken announcement is evidence for ONE boundary. These are the
// reviewer's probes: before, each confirmed both boundaries.
func TestMatchChaptersOneAnnouncementConfirmsOneBoundary(t *testing.T) {
	t.Run("chapter one said between chapters at 100 s and 106 s", func(t *testing.T) {
		rs := matchSet(t, []Chapter{{StartSec: 100}, {StartSec: 106}}, 95, 31, seg(9, 11.5, "Chapter One."))
		if confirmedCount(rs) != 1 {
			t.Fatalf("confirmed %d, want exactly 1: %+v", confirmedCount(rs), rs)
		}
		// 104 s is 2 s before 106 s and 4 s after 100 s.
		if !rs[1].Confirmed || rs[0].Confirmed || rs[0].Reason != ReasonDuplicate {
			t.Fatalf("the nearer boundary keeps it and the other is a duplicate: %+v", rs)
		}
	})
	t.Run("dedication at 100 s and prologue at 108 s with prologue said at 109 s", func(t *testing.T) {
		rs := matchSet(t, []Chapter{{StartSec: 100, Title: "Dedication"}, {StartSec: 108, Title: "Prologue"}}, 95, 31, seg(14, 15.5, "Prologue."))
		if confirmedCount(rs) != 1 || !rs[1].Confirmed || rs[0].Reason != ReasonDuplicate {
			t.Fatalf("got %+v", rs)
		}
	})
	t.Run("both announced is both confirmed", func(t *testing.T) {
		rs := matchSet(t, []Chapter{{StartSec: 100}, {StartSec: 106}}, 95, 31,
			seg(5.5, 7, "Chapter One."), seg(11.5, 13, "Chapter Two."))
		if confirmedCount(rs) != 2 || rs[0].Evidence.Number != 1 || rs[1].Evidence.Number != 2 {
			t.Fatalf("got %+v", rs)
		}
	})
	t.Run("equidistant goes to the earlier boundary", func(t *testing.T) {
		rs := matchSet(t, []Chapter{{StartSec: 100}, {StartSec: 108}}, 95, 31, seg(9, 11, "Chapter One."))
		if !rs[0].Confirmed || rs[1].Confirmed {
			t.Fatalf("got %+v", rs)
		}
	})
	t.Run("input order does not matter", func(t *testing.T) {
		rs := matchSet(t, []Chapter{{StartSec: 106}, {StartSec: 100}}, 95, 31, seg(9, 11.5, "Chapter One."))
		if confirmedCount(rs) != 1 || !rs[0].Confirmed || rs[1].Reason != ReasonDuplicate {
			t.Fatalf("got %+v", rs)
		}
	})
	t.Run("a boundary that loses one announcement still has its other evidence", func(t *testing.T) {
		chapters := []Chapter{{StartSec: 100, Title: "The Killing Joke"}, {StartSec: 106, Title: "Hush"}}
		rs := matchSet(t, chapters, 95, 31, seg(6, 8, "The Killing Joke."), seg(9.5, 12, "Chapter Three."))
		if confirmedCount(rs) != 2 || rs[0].Evidence.Kind != EvidenceTitle || rs[1].Evidence.Kind != EvidenceMarker {
			t.Fatalf("got %+v", rs)
		}
	})
	t.Run("a title only the farther boundary has is not claimable by the nearer one", func(t *testing.T) {
		chapters := []Chapter{{StartSec: 100, Title: "The Killing Joke"}, {StartSec: 106, Title: "Hush"}}
		rs := matchSet(t, chapters, 95, 31, seg(9.5, 12, "The Killing Joke."))
		// 104.5 s is nearer to 106 s, but it is not Hush's title and was never a
		// candidate for it, so the Killing Joke boundary keeps it.
		if !rs[0].Confirmed || rs[1].Confirmed || rs[1].Reason != ReasonNoAnnouncement {
			t.Fatalf("got %+v", rs)
		}
	})
}

func TestMatchBoundaryBareNumber(t *testing.T) {
	tests := []struct {
		name       string
		title      string
		text       string
		wantOK     bool
		wantKind   EvidenceKind
		wantNumber int
	}{
		{name: "number word", title: "Chapter 7", text: "Seven.", wantOK: true, wantKind: EvidenceNumber, wantNumber: 7},
		{name: "digit", title: "Chapter 7", text: "7.", wantOK: true, wantKind: EvidenceNumber, wantNumber: 7},
		{name: "lowercase without punctuation", title: "Chapter 7", text: "seven", wantOK: true, wantKind: EvidenceNumber, wantNumber: 7},
		{name: "compound number", title: "Chapter 21", text: "Twenty-one.", wantOK: true, wantKind: EvidenceNumber, wantNumber: 21},
		{name: "provider title 1, spoken word", title: "1", text: "One.", wantOK: true, wantKind: EvidenceNumber, wantNumber: 1},
		{name: "provider title 01, spoken word", title: "01", text: "One.", wantOK: true, wantKind: EvidenceNumber, wantNumber: 1},
		{name: "provider title 1, spoken digit", title: "1", text: "1.", wantOK: true, wantKind: EvidenceNumber, wantNumber: 1},
		{name: "provider title 01, spoken digit", title: "01", text: "1.", wantOK: true, wantKind: EvidenceNumber, wantNumber: 1},
		{name: "provider title 007 is chapter 7", title: "007", text: "Seven.", wantOK: true, wantKind: EvidenceNumber, wantNumber: 7},
		{name: "provider number with a full stop", title: "7.", text: "Seven.", wantOK: true, wantKind: EvidenceNumber, wantNumber: 7},
		{name: "the heading still wins", title: "Chapter 7", text: "Chapter seven.", wantOK: true, wantKind: EvidenceMarker, wantNumber: 7},
		{name: "a different number", title: "Chapter 7", text: "Eight."},
		{name: "a different number for 01", title: "01", text: "Two."},
		{name: "two numbers", title: "Chapter 7", text: "Seven eleven."},
		{name: "not the whole sentence", title: "Chapter 7", text: "Seven men stood guard."},
		{name: "no provider number", title: "The Cowl", text: "Seven."},
		{name: "no provider title at all", title: "", text: "Seven."},
		{name: "a roman numeral is a pronoun", title: "Chapter 1", text: "I."},
		{name: "a provider part is not a chapter", title: "Part 7", text: "Seven."},
		{name: "a year is not a chapter number", title: "Chapter 7", text: "1939."},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			r := matchOne(t, tc.title, seg(5, 6.5, tc.text), seg(6.6, 9, "Bruce Wayne watched the city from the rooftop."))
			if r.Confirmed != tc.wantOK {
				t.Fatalf("Confirmed = %v (reason %s, evidence %+v), want %v", r.Confirmed, r.Reason, r.Evidence, tc.wantOK)
			}
			if !tc.wantOK {
				return
			}
			ev := r.Evidence
			if ev.Kind != tc.wantKind || ev.Number != tc.wantNumber || ev.NumberMismatch {
				t.Fatalf("evidence = %+v, want %s %d", ev, tc.wantKind, tc.wantNumber)
			}
		})
	}
}

// Only a full stop or a title may end a heading. A comma that starts more
// narration does not: these are the reviewer's inputs.
func TestMatchBoundaryHeadingMustEndTheSentenceOrBeATitle(t *testing.T) {
	refused := []string{
		"Part Two, Bruce knew, was harder.",
		"Section 3, paragraph 2 states the rule.",
		"Introduction, please, Alfred said.",
		"Chapter Seven Bruce stared at the ceiling.",
		// Accepted before the tightening (the intro classifier's rule), now narration.
		"Prologue Bruce Wayne stood on the ledge.",
		"Chapter seven of the manual described the cowl.",
	}
	for _, text := range refused {
		t.Run("refused "+text, func(t *testing.T) {
			if r := matchOne(t, "", seg(5, 8, text)); r.Confirmed {
				t.Fatalf("%q confirmed: %+v", text, r.Evidence)
			}
		})
	}
	accepted := []struct {
		text      string
		wantTitle string
	}{
		{"Chapter seven,", ""},
		{"Chapter seven:", ""},
		{"Chapter Seven.", ""},
		{"Chapter 5, The Joker's Gambit.", "The Joker's Gambit"},
		{"Chapter Seven - The Long Halloween", "The Long Halloween"},
		{"Chapter 12: Hush", "Hush"},
		{"Chapter Seven The Long Halloween", "The Long Halloween"},
		{"Prologue. Bruce Wayne stood on the ledge.", ""},
		{"Prologue", ""},
		{"Part Two, Year Two.", "Year Two"},
	}
	for _, tc := range accepted {
		t.Run("accepted "+tc.text, func(t *testing.T) {
			r := matchOne(t, "", seg(5, 8, tc.text))
			if !r.Confirmed || r.Evidence.Kind != EvidenceMarker || r.Evidence.SpokenTitle != tc.wantTitle {
				t.Fatalf("%q: confirmed=%v evidence=%+v, want title %q", tc.text, r.Confirmed, r.Evidence, tc.wantTitle)
			}
		})
	}
}

// How whisper writes a heading down: split across segments, led by glued
// punctuation, or run on from the sentence before it.
func TestMatchBoundaryWhisperFormatting(t *testing.T) {
	t.Run("heading split across segments", func(t *testing.T) {
		r := matchOne(t, "", seg(5, 5.8, "Chapter"), seg(6.2, 7.5, "seven."))
		if !r.Confirmed || r.Evidence.Keyword != "chapter" || r.Evidence.Number != 7 || r.Evidence.Heard != "Chapter seven" {
			t.Fatalf("got %v %+v", r.Confirmed, r.Evidence)
		}
		if math.Abs(r.Evidence.OffsetSec) > 0.1 {
			t.Fatalf("a split heading is placed where it starts: offset %v", r.Evidence.OffsetSec)
		}
	})
	t.Run("split heading then its title", func(t *testing.T) {
		r := matchOne(t, "", seg(5, 5.8, "Chapter"), seg(6.2, 7.5, "seven."), seg(8, 10, "The Long Halloween."))
		if !r.Confirmed || r.Evidence.SpokenTitle != "The Long Halloween" {
			t.Fatalf("got %v %+v", r.Confirmed, r.Evidence)
		}
	})
	t.Run("split heading with the title in the number's segment", func(t *testing.T) {
		r := matchOne(t, "", seg(5, 5.8, "Chapter"), seg(6.2, 9, "seven. The Long Halloween."))
		if !r.Confirmed || r.Evidence.Number != 7 || r.Evidence.SpokenTitle != "The Long Halloween" {
			t.Fatalf("got %v %+v", r.Confirmed, r.Evidence)
		}
	})
	t.Run("keyword and number too far apart are not one heading", func(t *testing.T) {
		if r := matchOne(t, "", seg(5, 5.8, "Chapter"), seg(9, 10, "seven.")); r.Confirmed {
			t.Fatalf("got %+v", r.Evidence)
		}
	})
	t.Run("the number's segment is not read again as a bare number", func(t *testing.T) {
		r := matchOne(t, "Chapter 7", seg(5, 5.8, "Chapter"), seg(6.2, 7.5, "seven."))
		if !r.Confirmed || r.Evidence.Kind != EvidenceMarker {
			t.Fatalf("got %v %+v", r.Confirmed, r.Evidence)
		}
		p, err := newPool([]Transcript{{Window: Window{StartSec: 95, EndSec: 115}, Segments: []Segment{seg(5, 5.8, "Chapter"), seg(6.2, 7.5, "seven.")}}})
		if err != nil {
			t.Fatal(err)
		}
		if p.continued[0] || !p.continued[1] {
			t.Fatalf("continued = %v, want [false true]", p.continued)
		}
	})
	t.Run("a lone keyword with no number after it", func(t *testing.T) {
		if r := matchOne(t, "", seg(5, 5.8, "Chapter"), seg(6.2, 8, "Bruce Wayne watched the city.")); r.Confirmed {
			t.Fatalf("got %+v", r.Evidence)
		}
	})

	for _, text := range []string{"...Chapter One.", "…Chapter One.", "- Chapter One.", "“Chapter One.”", "— Chapter One."} {
		t.Run("leading punctuation "+text, func(t *testing.T) {
			r := matchOne(t, "", seg(5, 8, text))
			if !r.Confirmed || r.Evidence.Keyword != "chapter" || r.Evidence.Number != 1 {
				t.Fatalf("%q: got %v %+v", text, r.Confirmed, r.Evidence)
			}
			if r.Evidence.OffsetSec < -0.1 || r.Evidence.OffsetSec > 1.5 {
				t.Fatalf("%q: offset %v is not where the heading starts", text, r.Evidence.OffsetSec)
			}
		})
	}

	runOn := []struct {
		name  string
		title string
		text  string
		want  bool
	}{
		{"run-on heading with a matching provider title", "The Long Halloween", "That was the end of it Chapter Seven The Long Halloween", true},
		{"run-on with the provider's numbered title", "Chapter 7: The Long Halloween", "That was the end of it Chapter Seven The Long Halloween", true},
		{"run-on heading with no title to match", "", "That was the end of it Chapter Seven The Long Halloween", false},
		{"run-on heading with a different provider title", "Year One", "That was the end of it Chapter Seven The Long Halloween", false},
		{"run-on heading ending the segment", "", "That was the end of it, Chapter Seven.", true},
		{"run-on heading ending the segment, no punctuation", "", "That was the end of it Chapter Seven", true},
		{"lowercase and unpunctuated stays refused", "", "that was the end of it chapter seven", false},
		{"lowercase unless a provider title matches", "The Long Halloween", "that was the end of it chapter seven the long halloween", true},
		{"a chapter mentioned and then more narration", "", "Bruce read Chapter Seven of the manual twice.", false},
		{"a lowercase chapter mentioned at the end", "", "Bruce read chapter seven.", false},
		{"ellipsis glued mid-segment", "", "He said nothing...Chapter One.", true},
		{"no number, no run-on heading", "", "That was the end of it, Chapter.", false},
	}
	for _, tc := range runOn {
		t.Run(tc.name, func(t *testing.T) {
			r := matchOne(t, tc.title, seg(5, 9, tc.text))
			if r.Confirmed != tc.want {
				t.Fatalf("%q: Confirmed = %v (evidence %+v), want %v", tc.text, r.Confirmed, r.Evidence, tc.want)
			}
		})
	}

	t.Run("a run-on heading is timed where it starts, not where its sentence starts", func(t *testing.T) {
		// 16 s of segment, heading in its last tenth: late in the window, still inside tolerance.
		r := matchOne(t, "", seg(0, 10, "Gotham was quiet that night and so it ended, Chapter One."))
		if !r.Confirmed {
			t.Fatalf("got %+v", r)
		}
		if r.Evidence.OffsetSec < 0 || r.Evidence.OffsetSec > 10 {
			t.Fatalf("offset %v", r.Evidence.OffsetSec)
		}
		start := 95 + 10*float64(len("Gotham was quiet that night and so it ended, "))/float64(len("Gotham was quiet that night and so it ended, Chapter One."))
		if math.Abs(r.Evidence.AtSec-start) > 0.01 {
			t.Fatalf("AtSec = %v, want %v (the heading's position)", r.Evidence.AtSec, start)
		}
	})
}

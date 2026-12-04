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

// matchOne runs the matcher on a single boundary at 100 s whose window is
// [95, 115]. The segments' times are relative to the clip, so a heading said
// at 100.0 s has Start 5.
func matchOne(t *testing.T, title string, segs ...Segment) BoundaryResult {
	t.Helper()
	tr := []Transcript{{Window: Window{StartSec: 95, EndSec: 115, Boundaries: []int{0}}, Segments: segs}}
	r, err := MatchBoundary(0, Chapter{StartSec: 100, Title: title}, tr, DefaultMatchConfig())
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
	r, err := MatchBoundary(0, Chapter{StartSec: 100}, tr, DefaultMatchConfig())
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
		r, _ := MatchBoundary(0, chapter, []Transcript{{Window: Window{StartSec: 300, EndSec: 320}, Segments: []Segment{seg(0, 2, "Chapter One.")}}}, cfg)
		if r.Confirmed || r.Reason != ReasonNoTranscript {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("no transcripts at all", func(t *testing.T) {
		r, _ := MatchBoundary(0, chapter, nil, cfg)
		if r.Reason != ReasonNoTranscript {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("window covers but nothing was recognised", func(t *testing.T) {
		r, _ := MatchBoundary(0, chapter, []Transcript{{Window: win}}, cfg)
		if r.Reason != ReasonNoSpeech {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("blank segments are no speech", func(t *testing.T) {
		r, _ := MatchBoundary(0, chapter, []Transcript{{Window: win, Segments: []Segment{seg(5, 8, "   ")}}}, cfg)
		if r.Reason != ReasonNoSpeech {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("speech outside tolerance only", func(t *testing.T) {
		w := Window{StartSec: 95, EndSec: 200}
		r, _ := MatchBoundary(0, chapter, []Transcript{{Window: w, Segments: []Segment{seg(80, 85, "Bruce Wayne watched.")}}}, cfg)
		if r.Reason != ReasonNoSpeech {
			t.Fatalf("got %+v", r)
		}
	})
	t.Run("invalid config is an error", func(t *testing.T) {
		if _, err := MatchBoundary(0, chapter, nil, MatchConfig{EarlySec: -1}); err == nil {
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

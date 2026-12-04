// file: internal/chaptersource/source_test.go
// version: 1.0.0
// guid: 0e47a9d3-5b18-4c62-9f31-a8c7d4e20b56
// last-edited: 2026-12-03

package chaptersource

import "testing"

func spans(titles ...string) []Span {
	out := make([]Span, len(titles))
	for i, t := range titles {
		out[i] = Span{StartSec: float64(i) * 600, EndSec: float64(i+1) * 600, Title: t}
	}
	return out
}

func TestClassifyEmbedded(t *testing.T) {
	tests := []struct {
		name   string
		spans  []Span
		real   bool
		reason string
	}{
		{"nil", nil, false, ReasonEmpty},
		{"one chapter", spans("The Long Halloween"), false, ReasonSingleChapter},
		{"track rip, zero padded", spans("Track 01", "Track 02", "Track 03", "Track 04"), false, ReasonPlaceholderTitles},
		{"track rip, no padding and mixed case", spans("track 1", "TRACK 2", "Track  3"), false, ReasonPlaceholderTitles},
		{"track of total", spans("Track 1 of 3", "Track 2/3", "Track 3 of 3"), false, ReasonPlaceholderTitles},
		{"audio track", spans("Audio Track 01", "Audio Track 02"), false, ReasonPlaceholderTitles},
		{"cd and disc counters", spans("CD 1 - Track 03", "Disc 2 Track 4", "CD2"), false, ReasonPlaceholderTitles},
		{"all blank", spans("", "  ", ""), false, ReasonPlaceholderTitles},
		{"real titles", spans("Opening Credits", "Year One", "Dark Victory", "Epilogue"), true, ""},
		{"numbered chapters are real", spans("Chapter 1", "Chapter 2", "Chapter 3"), true, ""},
		{"one real title among track markers", spans("Track 01", "Hush", "Track 03"), true, ""},
		{"track word inside a real title", spans("Tracking the Bat", "Track Record of a Hero"), true, ""},
		{"track without a number is a title", spans("Track", "Trackless"), true, ""},
		{"zero length chapter", []Span{{0, 0, "Gotham"}, {0, 100, "Arkham"}}, false, ReasonMalformedSpans},
		{"backwards chapter", []Span{{0, 100, "Gotham"}, {100, 90, "Arkham"}}, false, ReasonMalformedSpans},
		{"negative start", []Span{{-1, 100, "Gotham"}, {100, 200, "Arkham"}}, false, ReasonMalformedSpans},
		{"non increasing starts", []Span{{0, 100, "Gotham"}, {100, 200, "Arkham"}, {50, 300, "Blackgate"}}, false, ReasonMalformedSpans},
		{"junk whole-book plus zero length", []Span{{0, 0, "Year One"}, {0, 36000, "Year One"}}, false, ReasonMalformedSpans},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			got := ClassifyEmbedded(tc.spans)
			if got.Real != tc.real || got.Reason != tc.reason {
				t.Fatalf("ClassifyEmbedded = %+v, want real=%v reason=%q", got, tc.real, tc.reason)
			}
		})
	}
}

func TestIsPlaceholderTitle(t *testing.T) {
	for title, want := range map[string]bool{
		"":                  true,
		"   ":               true,
		"Track 7":           true,
		"track07":           true,
		"Track_7":           true,
		"Track-7":           true,
		"Disc 3":            true,
		"cd 12":             true,
		"Chapter 7":         false,
		"Part One":          false,
		"Prologue":          false,
		"7":                 false,
		"Track 7: The Joke": false,
		"Soundtrack 7":      false,
	} {
		if got := IsPlaceholderTitle(title); got != want {
			t.Errorf("IsPlaceholderTitle(%q) = %v, want %v", title, got, want)
		}
	}
}

func TestValidEffectiveAuthoritative(t *testing.T) {
	tests := []struct {
		src       string
		valid     bool
		effective string
		authority bool
	}{
		{Embedded, true, Embedded, true},
		{Detected, true, Detected, true},
		{Synthesized, true, Synthesized, false},
		{"provider:audnexus", true, "provider:audnexus", true},
		{"provider:", false, Unknown, false},
		{"provider:two words", false, Unknown, false},
		{"provider:a:b", false, Unknown, false},
		{"provider:Audnexus", false, Unknown, false}, // not normalised: Provider() does that
		{"", false, Unknown, false},
		{Unknown, false, Unknown, false},
		{"scanner", false, Unknown, false},
	}
	for _, tc := range tests {
		if got := Valid(tc.src); got != tc.valid {
			t.Errorf("Valid(%q) = %v, want %v", tc.src, got, tc.valid)
		}
		eff := Effective(tc.src)
		if eff != tc.effective {
			t.Errorf("Effective(%q) = %q, want %q", tc.src, eff, tc.effective)
		}
		if got := Authoritative(eff); got != tc.authority {
			t.Errorf("Authoritative(%q) = %v, want %v", eff, got, tc.authority)
		}
	}
}

func TestProvider(t *testing.T) {
	if got := Provider("  Audnexus "); got != "provider:audnexus" {
		t.Errorf("Provider normalises: got %q", got)
	}
	for _, bad := range []string{"", "  ", "a b", "a:b"} {
		if got := Provider(bad); got != "" {
			t.Errorf("Provider(%q) = %q, want empty", bad, got)
		}
	}
	if !IsProvider(Provider("audnexus")) || IsProvider("provider:Audnexus") {
		t.Errorf("IsProvider must accept only the normalised form")
	}
}

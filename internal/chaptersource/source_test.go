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

// irregular gives spans of uneven length so a placeholder set is not a grid.
func irregular(titles ...string) []Span {
	out := make([]Span, len(titles))
	start := 0.0
	for i, t := range titles {
		length := 500.0 + float64(i*i)*137 + float64(i)*61
		out[i] = Span{StartSec: start, EndSec: start + length, Title: t}
		start += length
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
		{"one chapter, placeholder title", spans("Track 01"), false, ReasonSingleChapter},
		{"track rip on a grid, zero padded", spans("Track 01", "Track 02", "Track 03", "Track 04"), false, ReasonFakeGrid},
		{"track rip on a grid, mixed case", spans("track 1", "TRACK 2", "Track  3"), false, ReasonFakeGrid},
		{"track of total on a grid", spans("Track 1 of 3", "Track 2/3", "Track 3 of 3"), false, ReasonFakeGrid},
		{"cd and disc counters on a grid", spans("CD 1 - Track 03", "Disc 2 Track 4", "CD2"), false, ReasonFakeGrid},
		{"all blank on a grid", spans("", "  ", ""), false, ReasonFakeGrid},
		{"grid with a short last span", []Span{{0, 600, "Track 1"}, {600, 1200, "Track 2"}, {1200, 1800, "Track 3"}, {1800, 1950, "Track 4"}}, false, ReasonFakeGrid},
		{"grid within one second of jitter", []Span{{0, 600, "Track 1"}, {600, 1200.8, "Track 2"}, {1200.8, 1800, "Track 3"}, {1800, 2400, "Track 4"}}, false, ReasonFakeGrid},
		// Real boundaries, placeholder titles: kept, needs retitle. Distinct from the grid.
		{"track markers at irregular boundaries", irregular("Track 01", "Track 02", "Track 03", "Track 04"), true, ReasonPlaceholderTitles},
		{"two track markers cannot be a grid", spans("Audio Track 01", "Audio Track 02"), true, ReasonPlaceholderTitles},
		{"one real title among track markers", spans("Track 01", "Hush", "Track 03"), true, ""},
		{"real titles", spans("Opening Credits", "Year One", "Dark Victory", "Epilogue"), true, ""},
		{"numbered chapters are real", spans("Chapter 1", "Chapter 2", "Chapter 3"), true, ""},
		{"track word inside a real title", spans("Tracking the Bat", "Track Record of a Hero"), true, ""},
		{"track without a number is a title", spans("Track", "Trackless"), true, ""},
		{"year titles are real titles", spans("1939", "1974", "Gotham - 1986"), true, ""},
		{"a grid titled one year on every chapter", spans("Gotham - 2019", "Gotham - 2019", "Gotham - 2019", "Gotham - 2019"), false, ReasonFakeGrid},
		{"a grid titled the book on every chapter, case and space aside", spans("Gotham Central", "gotham central ", " GOTHAM CENTRAL"), false, ReasonFakeGrid},
		{"identical titles on irregular boundaries are real", irregular("Gotham - 2019", "Gotham - 2019", "Gotham - 2019"), true, ""},
		{"a grid whose titles differ only in the year is real", spans("Gotham - 2019", "Gotham - 2020", "Gotham - 2021"), true, ""},
		{"zero padded counters are still placeholders", irregular("0001", "0002", "0003"), true, ReasonPlaceholderTitles},
		// Defects real files carry: tolerated, not rejected.
		{"one degenerate trailing span", []Span{{0, 100, "Gotham"}, {100, 200, "Arkham"}, {200, 200, "Blackgate"}}, true, ""},
		{"backwards trailing span", []Span{{0, 100, "Gotham"}, {100, 200, "Arkham"}, {200, 190, "Blackgate"}}, true, ""},
		{"equal starts after ms rounding", []Span{{0, 100, "Gotham"}, {100.0001, 200, "Arkham"}, {100.0004, 300, "Arkham"}}, true, ""},
		{"equal starts keep the longer span", []Span{{0, 0, "Year One"}, {0, 36000, "Year One"}}, false, ReasonSingleChapter},
		{"zero length first span shares a start", []Span{{0, 0, "Gotham"}, {0, 100, "Arkham"}}, false, ReasonSingleChapter},
		// What stays malformed.
		{"degenerate span in the middle", []Span{{0, 100, "Gotham"}, {100, 100, "Arkham"}, {150, 200, "Blackgate"}}, false, ReasonMalformedSpans},
		{"backwards span in the middle", []Span{{0, 100, "Gotham"}, {100, 90, "Arkham"}, {150, 200, "Blackgate"}}, false, ReasonMalformedSpans},
		{"two degenerate trailing spans", []Span{{0, 100, "Gotham"}, {100, 200, "Arkham"}, {200, 200, "Blackgate"}, {250, 250, "Narrows"}}, false, ReasonMalformedSpans},
		{"negative start", []Span{{-1, 100, "Gotham"}, {100, 200, "Arkham"}}, false, ReasonMalformedSpans},
		{"start goes backwards", []Span{{0, 100, "Gotham"}, {100, 200, "Arkham"}, {50, 300, "Blackgate"}}, false, ReasonMalformedSpans},
		{"single span that is degenerate", []Span{{5, 5, "Gotham"}}, false, ReasonMalformedSpans},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			in := append([]Span(nil), tc.spans...)
			got := ClassifyEmbedded(tc.spans)
			if got.Real != tc.real || got.Reason != tc.reason {
				t.Fatalf("ClassifyEmbedded = %+v, want real=%v reason=%q", got, tc.real, tc.reason)
			}
			for i := range in {
				if in[i] != tc.spans[i] {
					t.Fatalf("ClassifyEmbedded modified its input at %d: %+v -> %+v", i, in[i], tc.spans[i])
				}
			}
		})
	}
}

func TestIsPlaceholderTitle(t *testing.T) {
	for title, want := range map[string]bool{
		"":                       true,
		"   ":                    true,
		"Track 7":                true,
		"track07":                true,
		"Track_7":                true,
		"Track-7":                true,
		"Disc 3":                 true,
		"cd 12":                  true,
		"7":                      true, // a bare counter
		"01":                     true,
		"001":                    true,
		" 0007 ":                 true,
		"Year One - 01":          true, // file-name stem plus counter
		"The Long Halloween - 7": true,
		"01. Track 1":            true,
		"02 - Track 02":          true,
		"03_Audio Track 3":       true,
		"Part 3":                 true, // a digit part marker
		"part03":                 true,
		"Part_12":                true,
		"Chapter 7":              false,
		"Part One":               false, // spelled-out parts are real titles
		"Part 3: Blackgate":      false,
		"Prologue":               false,
		"Track 7: The Joke":      false,
		"Soundtrack 7":           false,
		"12345":                  false, // not a counter: five digits
		"1. The Beginning":       false,
		"Batman-2":               false, // the spaced dash is what makes a file-name stem
		"Year One - Hush":        false,
		"Year One - 01 Gotham":   false,
		// A year is a real title, not a counter.
		"1974":            false,
		"1900":            false,
		"2099":            false,
		"Gotham - 1939":   false,
		" Gotham - 1939 ": false,
		"Year One - 2019": false,
		// Counters that merely look close to a year stay placeholders.
		"1899":            true,
		"2100":            true,
		"0007":            true,
		"0199":            true,
		"Year One - 1899": true,
		"Year One - 0042": true,
		"Year One - 07":   true,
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

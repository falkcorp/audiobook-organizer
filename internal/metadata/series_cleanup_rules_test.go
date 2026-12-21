// file: internal/metadata/series_cleanup_rules_test.go
// guid: 4790c009-ff51-4102-bb73-2d6c7da6a284

package metadata

import "testing"

// The 2026-12-21 prod preview of the series cleanup cut real titles, misread
// ranges and counts as positions, and made series out of file tags. Each case
// below is a name from that preview (or its shape).
func TestStripSeriesContamination_PreviewFindings(t *testing.T) {
	cases := []struct {
		name, series string
		hints        SeriesHints
		wantName     string
		wantPos      string
		wantFlag     SeriesFlagReason
	}{
		// Titles keep their numbers.
		{"title with number", "Fahrenheit 451", SeriesHints{Titles: []string{"Fahrenheit 451"}}, "Fahrenheit 451", "", FlagNameEqualsTitle},
		{"title with number, punctuation differs", "Simulacron-3", SeriesHints{Titles: []string{"Simulacron 3"}}, "Simulacron-3", "", FlagNameEqualsTitle},
		{"title ending in a small number", "From a Buick 8", SeriesHints{Titles: []string{"From a Buick 8"}}, "From a Buick 8", "", FlagNameEqualsTitle},
		{"title ending in an ordinal word", "Ready Player One", SeriesHints{Titles: []string{"Ready Player One"}}, "Ready Player One", "", FlagNameEqualsTitle},
		// A real position still strips when the title is a different book.
		{"position with another title", "Discworld 05", SeriesHints{Titles: []string{"Sourcery"}}, "Discworld", "5", FlagNone},

		// Ranges and counts are refused, not guessed.
		{"range", "Heir of Novron 20-65", SeriesHints{}, "Heir of Novron 20-65", "", FlagNone},
		{"count", "Chapters 195 of 310", SeriesHints{}, "Chapters 195 of 310", "", FlagNone},
		{"bare N of M", "Wheel of Time 3 of 14", SeriesHints{}, "Wheel of Time 3 of 14", "", FlagNone},
		{"decimal", "Kingkiller 2.5", SeriesHints{}, "Kingkiller 2.5", "", FlagNone},
		{"plural range", "Books 1-3", SeriesHints{}, "Books 1-3", "", FlagNone},
		// A keyword N of M takes the first number.
		{"keyword N of M", "Riyria Revelations Book 2 of 6", SeriesHints{}, "Riyria Revelations", "2", FlagNone},
		{"hash N of M", "The Expanse #3 of 9", SeriesHints{}, "The Expanse", "3", FlagNone},
		// "The 100 Book 3" keeps working: the keyword vouches for the 3.
		{"number in name with keyword", "The 100 Book 3", SeriesHints{}, "The 100", "3", FlagNone},

		// Junk bases are left alone.
		{"audio tag", "Audio 3", SeriesHints{}, "Audio 3", "", FlagNone},
		{"chap tag", "chap 12", SeriesHints{}, "chap 12", "", FlagNone},
		{"short caps tag", "SAO 05", SeriesHints{}, "SAO 05", "", FlagNone},
		{"two letter tag", "FK 3", SeriesHints{}, "FK 3", "", FlagNone},
		{"author surname", "Pratchett 05", SeriesHints{Author: "Terry Pratchett"}, "Pratchett 05", "", FlagNone},
		{"ordinal on junk", "Part One", SeriesHints{}, "Part One", "", FlagNone},

		// An unabridged book's parts number the book, not a series volume.
		{"unabridged part", "Dune (Unabridged) Part 2", SeriesHints{}, "Dune (Unabridged) Part 2", "", FlagNone},
		{"unabridged alone", "Unabridged Part 4", SeriesHints{}, "Unabridged Part 4", "", FlagNone},
		{"part of one book", "Blood Trade Part 2", SeriesHints{}, "Blood Trade Part 2", "", FlagNone},
		{"glued part", "Kate in Waiting-Part02", SeriesHints{}, "Kate in Waiting-Part02", "", FlagNone},
		{"partie", "La Horde Partie 3", SeriesHints{}, "La Horde Partie 3", "", FlagNone},
		{"part of total", "Golden Son Part 1 of 2", SeriesHints{}, "Golden Son Part 1 of 2", "", FlagNone},
		{"box set books", "Star Force_ Origin Series Box Set, Books 21", SeriesHints{}, "Star Force_ Origin Series Box Set, Books 21", "", FlagNone},
		{"book keyword still strips", "Cradle Book 3", SeriesHints{}, "Cradle", "3", FlagNone},
		{"abbreviation keeps its period", "Paradox P.I. 3", SeriesHints{}, "Paradox P.I.", "3", FlagNone},
		{"season is not a series", "Season 2", SeriesHints{}, "Season 2", "", FlagNone},
		{"possessive cut short", "Kushiel's 06", SeriesHints{}, "Kushiel's 06", "", FlagNone},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			got := StripSeriesContaminationWith(tc.series, tc.hints)
			if got.Name != tc.wantName || got.Position != tc.wantPos || got.FlagReason != tc.wantFlag {
				t.Fatalf("StripSeriesContaminationWith(%q) = name %q pos %q flag %q; want %q %q %q",
					tc.series, got.Name, got.Position, got.FlagReason, tc.wantName, tc.wantPos, tc.wantFlag)
			}
		})
	}
}

// The old two-argument form passes its title as a hint.
func TestStripSeriesContamination_TitleArgumentIsAHint(t *testing.T) {
	got := StripSeriesContamination("Fahrenheit 451", "Fahrenheit 451")
	if got.Name != "Fahrenheit 451" || got.FlagReason != FlagNameEqualsTitle {
		t.Fatalf("got %+v; want the name kept and flagged name-equals-title", got)
	}
}

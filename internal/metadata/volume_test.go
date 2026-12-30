// file: internal/metadata/volume_test.go
// guid: 5c4d3e2f-1a0b-9c8d-7e6f-5a4b3c2d1e0f

package metadata

import "testing"

func TestDetectVolumeNumberRomanNumerals(t *testing.T) {
	if got := DetectVolumeNumber("Vol. IV"); got != 4 {
		t.Fatalf("expected 4, got %d", got)
	}
	if got := DetectVolumeNumber("Book xi"); got != 11 {
		t.Fatalf("expected 11, got %d", got)
	}
}

// A Roman numeral counts only as the whole word after its marker (issue 6066).
func TestDetectVolumeNumber_WordsAreNotNumerals(t *testing.T) {
	for text, want := range map[string]int{
		"Ferry Book Cedar":                  0,
		"Ferry Book Damson":                 0,
		"Ferry Book Larch":                  0,
		"Part Danger":                       0,
		"Book Lovers":                       0,
		"Volume Copy":                       0,
		"Volcano":                           0,
		"Bookmark":                          0,
		"Partial Recall":                    0,
		"I Partigiani, Parti":               0,
		"Book C":                            0,
		"Part D":                            0,
		"The Book CD":                       0,
		"Party Mix #mix":                    0,
		"Book Iv\u00e1n":                    0,
		"The Book I Wrote":                  0,
		"This is the book I've waited for":  0,
		"the first book I read":             0,
		"This book contains five stories":   0,
		"Part X-ray":                        0,
		"Two parties and a volcanic isle":   0,
		"Coup de Partie":                    0,
		"Genesis-Volume I-World Apocalypse": 1,
		"Le Trone, Partie 3":                3,
		"Le Trone - Partie II":              2,
		"The #1 New York Times bestselling story":  0,
		"The #1 bestseller":                        0,
		"Fire Base - Drop Trooper, Book 6":         6,
		"This book continues Drop Trooper, Book 6": 6,
		"Book Cedar, Book IV":                      4,
		"Book I":                                   1,
		"Dune, Book I: Arrakis":                    1,
		"Book I of the Saga":                       1,
		"Dune Book I The Machine":                  1,
		"Volume V":                                 5,
		"Vol.X":                                    10,
		"BookIV":                                   4,
		"book xlix":                                49,
		"Saga #iii":                                3,
		"#1 in the Saga":                           1,
		"The Primal Hunter: Book Seven":            7,
		"Dune Book One The Machine":                1,
		"Saga, part two of three":                  2,
		"Book One Hundred":                         0,
		"Book Twenty-One":                          0,
		"a book one reads twice":                   0,
		"Book Sevenfold":                           0,
	} {
		if got := DetectVolumeNumber(text); got != want {
			t.Errorf("DetectVolumeNumber(%q) = %d, want %d", text, got, want)
		}
	}
}

func TestExtractSeriesFromVolumeString(t *testing.T) {
	testCases := []struct {
		name        string
		input       string
		expSeries   string
		expPosition int
	}{
		{
			name:        "CommaVolSuffix",
			input:       "My Quiet Blacksmith Life in Another World, Vol. 01 (Audiobook)",
			expSeries:   "My Quiet Blacksmith Life in Another World",
			expPosition: 1,
		},
		{
			name:        "HyphenVolume",
			input:       "Reborn as a Space Mercenary - Volume 2",
			expSeries:   "Reborn as a Space Mercenary",
			expPosition: 2,
		},
		{
			name:        "HashNumber",
			input:       "Ascendance of a Bookworm #3",
			expSeries:   "Ascendance of a Bookworm",
			expPosition: 3,
		},
		{
			name:        "NoMatch",
			input:       "Standalone Novel",
			expSeries:   "",
			expPosition: 0,
		},
	}

	for _, tc := range testCases {
		t.Run(tc.name, func(t *testing.T) {
			series, idx := extractSeriesFromVolumeString(tc.input)
			if series != tc.expSeries {
				t.Fatalf("expected series %q, got %q", tc.expSeries, series)
			}
			if idx != tc.expPosition {
				t.Fatalf("expected index %d, got %d", tc.expPosition, idx)
			}
		})
	}
}

// "Book" and "Part" only end a series' name when a number follows them.
func TestExtractSeriesFromVolumeString_MarkerIsAWord(t *testing.T) {
	type got struct {
		series string
		number int
	}
	for text, want := range map[string]got{
		"The Jungle Book":                  {},
		"The Book Thief":                   {},
		"The Graveyard Book":               {},
		"A Part of Me":                     {},
		"The Second Part of King Henry IV": {},
		"The Black Book of Secrets":        {},
		"The Jungle Book, Book 2":          {"The Jungle Book", 2},
		"The Primal Hunter: Book Seven":    {"The Primal Hunter", 7},
		"Dune Book II":                     {"Dune", 2},
		"Saga, Volume 0":                   {"Saga", 0},
	} {
		series, number := extractSeriesFromVolumeString(text)
		if (got{series, number}) != want {
			t.Errorf("%q: got %q number %d, want %+v", text, series, number, want)
		}
	}
}

func TestProseVolumeNumber(t *testing.T) {
	for text, want := range map[string]int{
		"Book 3 of the Saga":                 3,
		"She had a big Part Two in the play": 0,
	} {
		if got := proseVolumeNumber(text); got != want {
			t.Errorf("proseVolumeNumber(%q) = %d, want %d", text, got, want)
		}
	}
}

func TestDetectVolumeNumberArabic(t *testing.T) {
	tests := []struct {
		name  string
		input string
		want  int
	}{
		{"VolWithLeadingZero", "Vol. 01", 1},
		{"VolumeNoDot", "Volume 2", 2},
		{"BookPrefix", "Book 3", 3},
		{"BkPrefix", "Bk. 4", 4},
		{"PartPrefix", "Part 5", 5},
		{"HashPrefix", "Series #6", 6},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := DetectVolumeNumber(tt.input); got != tt.want {
				t.Fatalf("expected %d, got %d", tt.want, got)
			}
		})
	}
}

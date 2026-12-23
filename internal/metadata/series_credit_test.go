// file: internal/metadata/series_credit_test.go
// guid: 518993d6-56c7-4131-8a7d-7bf3405a2085

package metadata

import (
	"testing"

	"github.com/stretchr/testify/assert"
)

func TestParseSeriesCredit(t *testing.T) {
	cases := []struct {
		name    string
		want    SeriesCredit
		certain bool
	}{
		{"read by narrator", SeriesCredit{}, true},
		{"Read by the author", SeriesCredit{}, true},
		{"read by Tim Gerard Reynolds", SeriesCredit{Narrator: "Tim Gerard Reynolds"}, true},
		{"read by Seth Ring (Tower)", SeriesCredit{Narrator: "Seth Ring", Bracket: "Tower"}, true},
		{"read by Cathfach (Erryn's World)_copy1", SeriesCredit{Narrator: "Cathfach", Bracket: "Erryn's World"}, false},
		{"read by Django Wexler (Burningblade &amp; Silvereye)", SeriesCredit{Narrator: "Django Wexler", Bracket: "Burningblade & Silvereye"}, true},
		{"read by Dirk Maggs_copy1", SeriesCredit{Narrator: "Dirk Maggs"}, true},
		{"A Shade Closer - Ellake - read by narrator", SeriesCredit{Before: "A Shade Closer - Ellake"}, true},
		{"Jane Killick - Edge of Catastrophe - Jane Killick - read by narrator_copy1", SeriesCredit{Before: "Jane Killick - Edge of Catastrophe - Jane Killick"}, true},
		{"Empire's Orders - Daniel Schinhofen - read by Daniel Schinhofen - Unknown Author - read by Daniel Schinhofen",
			SeriesCredit{Before: "Empire's Orders - Daniel Schinhofen", Narrator: "Daniel Schinhofen"}, true},
		{"BBC R4X - Charles Dickens - read by narrator - Unknown Author - read by narrator",
			SeriesCredit{Before: "BBC R4X - Charles Dickens"}, true},
		{"Ice & Blood_ A LitRPG Series - Blake Arthur Peel - read by narrator",
			SeriesCredit{Before: "Ice & Blood: A LitRPG Series - Blake Arthur Peel"}, true},
		{"'Salem's Lot (read by Richard Nazarewich)", SeriesCredit{Before: "'Salem's Lot", Narrator: "Richard Nazarewich"}, true},
		{"Harry Potter (Narrated by Stephen Fry)", SeriesCredit{Before: "Harry Potter", Narrator: "Stephen Fry"}, true},
		// No separator: the words may belong to the series' own name.
		{"Consider Phlebas Read by Peter Kenny", SeriesCredit{Before: "Consider Phlebas", Narrator: "Peter Kenny"}, false},
		{"Read by Moonlight", SeriesCredit{Narrator: "Moonlight"}, false},
		{"Read by the Stars", SeriesCredit{Narrator: "the Stars"}, false},
		{"Dark Library - Read by Candlelight", SeriesCredit{Before: "Dark Library", Narrator: "Candlelight"}, false},
	}
	for _, tc := range cases {
		got, ok := ParseSeriesCredit(tc.name)
		assert.True(t, ok, tc.name)
		assert.Equal(t, tc.certain, got.Certain(), tc.name)
		got.spaced = false
		assert.Equal(t, tc.want, got, tc.name)
	}
}

func TestParseSeriesCredit_NotACredit(t *testing.T) {
	for _, name := range []string{"", "Discworld", "The Spread by Night", "Bread by Hand", "Ready Player One",
		"Performed Bypass", "Already Read", "Harry Potter (Narrated by Stephen Fry) Collection"} {
		_, ok := ParseSeriesCredit(name)
		assert.False(t, ok, name)
	}
}

func TestSeriesCredit_SeriesHints(t *testing.T) {
	for before, want := range map[string][]string{
		"Rune Seeker 6 - J.M. Clarke - J. M. Clarke":               {"Rune Seeker"},
		"Essence of Ruin 2: A Progression Fantasy - Alec Lownes":   {"Essence of Ruin"},
		"The Chronicles of Prydain, Books 1 & 2 - Lloyd Alexander": {"The Chronicles of Prydain"},
		"Department of Dungeon Studies 3 - J Pal":                  {"Department of Dungeon Studies"},
		// The number can be behind the title, or behind another number.
		"The Ogre Apprentice - The Bowl of Souls 1-12":     {"The Bowl of Souls"},
		"Glynn Stewart - Vigilante 04 - Bound by Honor":    {"Vigilante"},
		"The_Halcyon_System_Book_01_001 - Jane Doe":        {"The Halcyon System Book 01", "The Halcyon System"},
		"Fatal Forty - Alison Brownstone By Judith Berens": {"Alison Brownstone"},
		"A Shade Closer - Ellake":                          nil,
		"Stand By Me - Ellake":                             nil,
		"":                                                 nil,
	} {
		assert.Equal(t, want, SeriesCredit{Before: before}.SeriesHints(), before)
	}
}

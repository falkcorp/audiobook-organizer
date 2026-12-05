// file: internal/metadata/chapter_position_test.go
// version: 1.1.0
// guid: 3f8b2d61-7c4e-4a19-9e05-b6d1c8a2f437
// last-edited: 2026-10-03

package metadata

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// TestChapterPosition reads the position from the stripped pieces, one case
// per ChapterKeyKind plus the shapes the trailing-number rule got wrong.
func TestChapterPosition(t *testing.T) {
	cases := []struct {
		stem string
		kind ChapterKeyKind
		want ChapterPos
		ok   bool
	}{
		{"01 - My Book", ChapterKeyLeading, ChapterPos{Parts: []int{1}}, true},
		{"98", ChapterKeyLeading, ChapterPos{Parts: []int{98}}, true},
		{"My Book - Chapter 12", ChapterKeyMarker, ChapterPos{Parts: []int{12}}, true},
		{"Chapter 3 - 1984", ChapterKeyMarker, ChapterPos{Parts: []int{3}}, true},
		{"My Book Disc 2", ChapterKeyMarker, ChapterPos{Disc: 2}, true},
		{"Disc 2 - My Story 07", ChapterKeyMarker, ChapterPos{Disc: 2, Parts: []int{7}}, true},
		{"My Book Part 3 of 12", ChapterKeyMarker, ChapterPos{Parts: []int{3}}, true},
		{"Book 3 of 12", ChapterKeyOfTotal, ChapterPos{Parts: []int{3}}, true},
		{"My Book (03 of 12)", ChapterKeyOfTotal, ChapterPos{Parts: []int{3}}, true},
		{"My Story 01", ChapterKeyTrailingNumber, ChapterPos{Parts: []int{1}}, true},
		{"01 Genesis 001", ChapterKeyLeading, ChapterPos{Parts: []int{1, 1}}, true},
		// Leading disc-track / book-chapter pairs (2026-10-03).
		{"8-02 Rubicon", ChapterKeyLeading, ChapterPos{Parts: []int{8, 2}, LeadPair: true}, true},
		{"01_07-Star Wars Darth Plagueis", ChapterKeyLeading, ChapterPos{Parts: []int{1, 7}, LeadPair: true}, true},
		{"02_001", ChapterKeyLeading, ChapterPos{Parts: []int{2, 1}, LeadPair: true}, true},
		// "_" around "of" is the of-total shape too.
		{"02_Eldest_002_of_349", ChapterKeyLeading, ChapterPos{Parts: []int{2, 2}}, true},
		// A leading number plus a trailing "(n of m)" is two Parts but no pair.
		{"001 - Arrival (1 of 8)", ChapterKeyLeading, ChapterPos{Parts: []int{1, 1}}, true},
		// A date is no chapter numbering at all.
		{"01-05-1945", ChapterKeyNone, ChapterPos{}, false},
		{"12_25_2019 Speech", ChapterKeyNone, ChapterPos{}, false},
		{"Eldest_002_of_349", ChapterKeyOfTotal, ChapterPos{Parts: []int{2}}, true},
		// A year is no pair: the first number of a pair has 1-2 digits.
		{"2016 - Reality Alternatives", ChapterKeyLeading, ChapterPos{Parts: []int{2016}}, true},
		{"My Book", ChapterKeyNone, ChapterPos{}, false},
		{"Mistborn Book 2", ChapterKeyNone, ChapterPos{}, false},
		// A bare "Disc 0" is a position (disc 0), as it was before the parse
		// was shared.
		{"Disc 0", ChapterKeyMarker, ChapterPos{}, true},
		// Nested trailing markers: the plain parse reads only the last one.
		{"Gotham Knights Part 2, Chapter 03", ChapterKeyMarker, ChapterPos{Parts: []int{3}}, true},
	}
	for _, tc := range cases {
		t.Run(tc.stem, func(t *testing.T) {
			_, kind := ChapterGroupKey(tc.stem)
			require.Equal(t, tc.kind, kind, "key kind")
			got, ok := ChapterPosition(tc.stem)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.want, got)
		})
	}
}

// TestChapterGroupKey_NestedMarkers: every part of one book keys alike when
// its stems carry "Part N, Chapter M". Only markers are stripped a second
// time: a number in the title stays in the key.
// TestChapterPositionNested: every marker is read, front to back, so Part
// 1's chapters sort before Part 2's.
func TestChapterPositionNested(t *testing.T) {
	cases := []struct {
		stem string
		want ChapterPos
	}{
		{"Gotham Knights Part 2, Chapter 03", ChapterPos{Parts: []int{2, 3}}},
		{"001 - Gotham Knights Part 1, Chapter 01", ChapterPos{Parts: []int{1, 1, 1}}},
		{"Gotham Knights Disc 2 Track 4", ChapterPos{Disc: 2, Parts: []int{4}}},
		{"01 - My Book", ChapterPos{Parts: []int{1}}},
		{"8-02 Rubicon", ChapterPos{Parts: []int{8, 2}, LeadPair: true}},
	}
	for _, tc := range cases {
		got, ok := ChapterPositionNested(tc.stem)
		require.True(t, ok, tc.stem)
		require.Equal(t, tc.want, got, tc.stem)
	}
	p1, _ := ChapterPositionNested("Gotham Knights Part 1, Chapter 09")
	p2, _ := ChapterPositionNested("Gotham Knights Part 2, Chapter 01")
	require.Equal(t, -1, p1.Compare(p2))
}

func TestChapterGroupKey_NestedMarkers(t *testing.T) {
	cases := []struct{ stem, want string }{
		{"001 - Gotham Knights (Unabridged) Part 1, Chapter 01", "gotham knights (unabridged)"},
		{"045 - Gotham Knights (Unabridged) Part 2, Chapter 07", "gotham knights (unabridged)"},
		{"Gotham Knights Part 2 - Chapter 3", "gotham knights"},
		{"Gotham Knights Disc 1 Track 04", "gotham knights"},
		{"Gotham 1989 Part 1", "gotham 1989"},
		{"Gotham 1989 - Chapter 2", "gotham 1989"},
	}
	for _, tc := range cases {
		key, kind := ChapterGroupKeyNested(tc.stem)
		require.Equal(t, ChapterKeyMarker, kind, tc.stem)
		require.Equal(t, tc.want, key, tc.stem)
	}

	// The plain key, which the fragment repair still uses, keeps the outer
	// part marker: the two parts key apart.
	k1, _ := ChapterGroupKey(cases[0].stem)
	k2, _ := ChapterGroupKey(cases[1].stem)
	require.NotEqual(t, k1, k2)

	// Mutant check: with nesting off the nested key splits the parts too,
	// which is the defect this rule fixes.
	restore := SetNestedChapterMarkersForTest(false)
	defer restore()
	k1, _ = ChapterGroupKeyNested(cases[0].stem)
	k2, _ = ChapterGroupKeyNested(cases[1].stem)
	require.NotEqual(t, k1, k2)
}

func TestChapterPartOrDiscNumber(t *testing.T) {
	cases := []struct {
		stem string
		n    int
		ok   bool
	}{
		{"Gotham Knights Part01", 1, true},
		{"Gotham Knights - Pt. 7", 7, true},
		{"Disc 2 - Gotham Knights", 2, true},
		{"Gotham Knights (CD 3)", 3, true},
		{"01 Gotham Knights Part 4", 4, true},
		{"Gotham Knights - Chapter 3", 0, false},
		{"Gotham Knights Track 3", 0, false},
		{"Gotham Knights Part 1, Chapter 01", 0, false},
		{"Gotham Knights 03", 0, false},
		{"Gotham Knights", 0, false},
	}
	for _, tc := range cases {
		n, ok := ChapterPartOrDiscNumber(tc.stem)
		require.Equal(t, tc.ok, ok, tc.stem)
		require.Equal(t, tc.n, n, tc.stem)
	}
}

// TestChapterPos_DiscIsTheMajorKey: disc 1's last track sorts before disc
// 2's first, however the track numbers compare.
func TestChapterPos_DiscIsTheMajorKey(t *testing.T) {
	d1t9, _ := ChapterPosition("Disc 1 - Story 09")
	d2t1, _ := ChapterPosition("Disc 2 - Story 01")
	require.Equal(t, -1, d1t9.Compare(d2t1))
	require.Equal(t, 1, d2t1.Compare(d1t9))
	require.Equal(t, 0, d1t9.Compare(d1t9))
	short := ChapterPos{Parts: []int{1}}
	long := ChapterPos{Parts: []int{1, 2}}
	require.Equal(t, -1, short.Compare(long))
}

func TestDiscFolder(t *testing.T) {
	cases := []struct {
		name, rest string
		disc       int
		ok         bool
	}{
		{"CD1", "", 1, true},
		{"Disc 2", "", 2, true},
		{"Disk_03", "", 3, true},
		{"My Book - Disc 3", "My Book", 3, true},
		{"My Book (CD 2)", "My Book", 2, true},
		{"Discworld", "", 0, false},
		{"My Book", "", 0, false},
		{"CD0", "", 0, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			rest, disc, ok := DiscFolder(tc.name)
			require.Equal(t, tc.ok, ok)
			require.Equal(t, tc.disc, disc)
			require.Equal(t, tc.rest, rest)
		})
	}
}

// TestChapterGroupKey_PairsAndUnderscoreOf: every file of a set numbered with
// a leading pair or "_of_" shares one key. Before 2026-10-03 the second
// number and "_002_of" stayed in the key, so all 349 Eldest chapters had 349
// different keys and none of them grouped.
func TestChapterGroupKey_PairsAndUnderscoreOf(t *testing.T) {
	for _, set := range [][]string{
		{"02_Eldest_002_of_349", "02_Eldest_003_of_349", "02_Eldest_349_of_349"},
		{"8-02 Rubicon (Amaranthe 08) — 02", "8-03 Rubicon (Amaranthe 08) — 03", "8-62 Rubicon (Amaranthe 08) — 62"},
		{"01_07-Star Wars Darth Plagueis", "01_12-Star Wars Darth Plagueis", "13_13-Star Wars Darth Plagueis"},
	} {
		first, _ := ChapterGroupKey(set[0])
		require.NotEmpty(t, first, set[0])
		for _, stem := range set[1:] {
			k, _ := ChapterGroupKey(stem)
			require.Equal(t, first, k, stem)
		}
	}
	k, _ := ChapterGroupKey("02_Eldest_002_of_349")
	require.Equal(t, "eldest|of 349", k)
}

// file: internal/books/store/search_punctuation_test.go
// guid: 941aed78-1ce8-4ce8-ba89-7b5afdc9bcf7

package store

import (
	"strings"
	"testing"
)

func TestSubstringSearchRankSetsPunctuationAside(t *testing.T) {
	for _, tc := range []struct {
		title, query string
		tier         int
		ok           bool
	}{
		{"Dune: Messiah", "Dune: Messiah", SearchTierExactTitle, true},
		{"Dune: Messiah", "dune messiah", SearchTierExactTitle, true},
		{"Dune Messiah", "Dune: Messiah", SearchTierExactTitle, true},
		{"Star Wars: Thrawn: Alliances", "star wars thrawn", SearchTierTitlePrefix, true},
		{"Star Wars: Thrawn: Alliances", "wars - thrawn", SearchTierTitleWord, true},
		{"Star Wars: Thrawn: Alliances", "wars thra", SearchTierTitleWord, true},
		{"Can't Hurt Me", "can’t hurt", SearchTierTitlePrefix, true},
		{"Can't Hurt Me", "cant hurt me", SearchTierExactTitle, true},
		{"Don’t Panic", "don't panic", SearchTierExactTitle, true},
		{"Catch-22", "catch 22", SearchTierExactTitle, true},
		{"Star Wars: Thrawn", "ars thrawn", 0, false},
		{"Dunes of Mars", "dune:", 0, false},
		{"Cat: A Story", "c++", 0, false},
		{"C++ Primer", "c++", SearchTierTitlePrefix, true},
		{"Punk Rock", "rock ", 0, false},
		{"Dune: Messiah", "?!", 0, false},
	} {
		got, ok := SubstringSearchRank("id", tc.title, nil, nil, nil, strings.ToLower(tc.query))
		if ok != tc.ok || (ok && got.Tier != tc.tier) {
			t.Errorf("%q in %q = tier %d ok %v, want tier %d ok %v", tc.query, tc.title, got.Tier, ok, tc.tier, tc.ok)
		}
	}

	author, narrator := 1, "Miles O’Brien"
	names := map[int]string{1: "j.r.r. tolkien"}
	if r, ok := SubstringSearchRank("id", "X", nil, &author, names, "j. r. r. tolkien"); !ok || r.Tier != SearchTierAuthor {
		t.Errorf("author = %+v %v", r, ok)
	}
	if r, ok := SubstringSearchRank("id", "X", &narrator, nil, nil, "o'brien"); !ok || r.Tier != SearchTierNarrator {
		t.Errorf("narrator = %+v %v", r, ok)
	}
}

func BenchmarkSubstringSearchRankPunctuatedMiss(b *testing.B) {
	for b.Loop() {
		SubstringSearchRank("id", "Star Wars: The High Republic: Light of the Jedi", nil, nil, nil, "dune messiah")
	}
}

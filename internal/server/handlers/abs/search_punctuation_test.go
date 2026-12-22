// file: internal/server/handlers/abs/search_punctuation_test.go
// guid: 30c12a35-22b2-4d2d-883b-e540171d9028

package abs

import (
	"slices"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestNameSearchSetsPunctuationAside(t *testing.T) {
	all := []database.Series{{ID: 1, Name: "Star Wars: Thrawn"}, {ID: 2, Name: "The Hitchhiker's Guide"}, {ID: 3, Name: "Dune"}}
	for query, want := range map[string][]int{
		"star wars thrawn":       {1},
		"star wars: thrawn":      {1},
		"the hitchhiker’s guide": {2},
		"hitchhikers guide":      {2},
	} {
		matched := matchSeriesNames(all, query)
		if got := idsOf(rankSeriesMatches(matched, query, nil, 25)); !slices.Equal(got, want) {
			t.Errorf("series %q = %v, want %v", query, got, want)
		}
	}
	if nameMatchTier("Miles O'Brien", "o’brien") < 0 {
		t.Error("a curly apostrophe did not find O'Brien")
	}
}

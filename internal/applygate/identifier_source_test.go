// file: internal/applygate/identifier_source_test.go
// version: 1.0.0
// guid: 4e8a1c63-2f7d-4b95-8d06-9a3c5e1b7f24
// last-edited: 2026-11-30

package applygate

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
)

// A candidate the search's identifier stage found (an ASIN or ISBN read out of
// the book's names, or the book's own ISBN) meets the same gate as any other:
// its source neither admits nor refuses it. An identifier from a file name is
// evidence, not proof.
func TestEvaluate_IdentifierSourceChangesNothing(t *testing.T) {
	book := &database.Book{Title: "Batman Year One", Duration: new(36000)}
	rt := database.ComputeBookRuntime(book, nil)
	agreeing := metafetch.MetadataCandidate{Title: "Batman Year One", Score: 0.95, DurationSec: 36000, ASIN: "B0GOTHAM99"}
	wrongWork := metafetch.MetadataCandidate{Title: "The Killing Joke", Score: 0.60, DurationSec: 18000, ASIN: "B0GOTHAM99"}
	lowScore := agreeing
	lowScore.Score = 0.70

	sources := []string{"", "title",
		metafetch.SearchQuerySourceISBN, metafetch.SearchQuerySourceISBNFileName, metafetch.SearchQuerySourceISBNFolderName,
		metafetch.SearchQuerySourceASINFileName, metafetch.SearchQuerySourceASINFolderName}
	for _, tc := range []struct {
		name  string
		cand  metafetch.MetadataCandidate
		allow bool
	}{
		{"agreeing", agreeing, true},
		{"another work", wrongWork, false},
		{"below the floor", lowScore, false},
	} {
		base := tc.cand
		want := Evaluate(book, snap(book), rt, &base, nil)
		if want.Allowed != tc.allow {
			t.Fatalf("%s fixture: allowed=%v reason=%q, want allowed=%v", tc.name, want.Allowed, want.Reason, tc.allow)
		}
		for _, src := range sources {
			c := tc.cand
			c.SearchQuerySource, c.SearchQuery = src, "B0GOTHAM99"
			got := Evaluate(book, snap(book), rt, &c, nil)
			if got.Allowed != want.Allowed || got.Reason != want.Reason || got.ScoreFloor != want.ScoreFloor {
				t.Errorf("%s via %q: allowed=%v reason=%q floor=%v, want allowed=%v reason=%q floor=%v",
					tc.name, src, got.Allowed, got.Reason, got.ScoreFloor, want.Allowed, want.Reason, want.ScoreFloor)
			}
		}
	}
}

// file: internal/search/bleve_translator_internal_test.go
// guid: 9c0a9d2c-2c16-4553-b6df-802b58e041d8

package search

import (
	"testing"

	"github.com/blevesearch/bleve/v2/search/query"
)

// The free-text translation's shape, which reads the unexported
// translateFreeText and textFieldBoosts (its answers on an index are in
// bleve_translator_test.go).

func TestTranslateFreeText_DefaultFansOutWithFieldBoosts(t *testing.T) {
	q := translateFreeText(&FreeTextNode{Value: "wizard"})
	dq, ok := q.(*query.DisjunctionQuery)
	if !ok {
		t.Fatalf("translateFreeText default = %T, want *query.DisjunctionQuery", q)
	}
	wantChildren := len(textFieldBoosts) + 1 // one boosted MatchQuery per field + one unfielded fallback
	if len(dq.Disjuncts) != wantChildren {
		t.Fatalf("children = %d, want %d", len(dq.Disjuncts), wantChildren)
	}

	var foundTitle bool
	var titleBoost float64
	var unfieldedCount int
	for _, child := range dq.Disjuncts {
		mq, ok := child.(*query.MatchQuery)
		if !ok {
			t.Fatalf("child = %T, want *query.MatchQuery", child)
		}
		if mq.Field() == "" {
			unfieldedCount++
			continue
		}
		if mq.Field() == "title" {
			foundTitle = true
			titleBoost = mq.Boost()
		}
	}
	if !foundTitle {
		t.Fatal("no title-field child found among disjuncts")
	}
	if titleBoost != 3.0 {
		t.Errorf("title child boost = %v, want 3.0", titleBoost)
	}
	if unfieldedCount != 1 {
		t.Errorf("unfielded children = %d, want 1 (recall fallback)", unfieldedCount)
	}
}

func TestTranslateFreeText_PrefixUnchanged(t *testing.T) {
	q := translateFreeText(&FreeTextNode{Value: "wiz", Prefix: true})
	if _, ok := q.(*query.PrefixQuery); !ok {
		t.Fatalf("prefix free text = %T, want *query.PrefixQuery", q)
	}
}

func TestTranslateFreeText_FuzzyUnchanged(t *testing.T) {
	q := translateFreeText(&FreeTextNode{Value: "wizrd", Fuzzy: true})
	if _, ok := q.(*query.FuzzyQuery); !ok {
		t.Fatalf("fuzzy free text = %T, want *query.FuzzyQuery", q)
	}
}

func TestTranslateFreeText_QuotedUnchanged(t *testing.T) {
	q := translateFreeText(&FreeTextNode{Value: "wise wizard", Quoted: true})
	if _, ok := q.(*query.MatchPhraseQuery); !ok {
		t.Fatalf("quoted free text = %T, want *query.MatchPhraseQuery", q)
	}
}

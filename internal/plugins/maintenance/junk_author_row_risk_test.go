// file: internal/plugins/maintenance/junk_author_row_risk_test.go
// guid: 5c6a9f9a-9504-45f3-a05c-412029933154

package maintenance

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// TestJunkAuthorRow_RiskFromApplyFindings: the 2026-12-21 prod apply of the
// low-risk rows found wrong targets from version-group siblings and targets
// that are the book's own title. Those rows are review risk now; a provider
// answer naming a real person stays low.
func TestJunkAuthorRow_RiskFromApplyFindings(t *testing.T) {
	strong := authorjunk.Verdict{Class: authorjunk.ClassGenre, Strength: authorjunk.Strong, Rule: authorjunk.RuleGenreLabel}
	dec := func(title, target, src string, corroborated bool) *junkAuthorBookDecision {
		return &junkAuthorBookDecision{
			Author: database.Author{ID: 9, Name: "A Slice-of-Life LitRPG Adventure"}, Verdict: strong,
			Book:     database.BookCore{ID: "b1", Title: title},
			Decision: junkAuthorDecRelink, Target: database.Author{ID: 5, Name: target},
			Source: src, Corroborated: corroborated,
		}
	}
	cases := []struct {
		name string
		d    *junkAuthorBookDecision
		want string
	}{
		{"provider names a person", dec("A Farm in the Afterlife", "Harmon Cooper", junkAuthorSrcProvider, false), repairs.RiskLow},
		{"version sibling alone", dec("Demon Wars 1", "Erik Larson", junkAuthorSrcVersion, false), repairs.RiskReview},
		{"version sibling with the path agreeing", dec("A Farm in the Afterlife", "Harmon Cooper", junkAuthorSrcVersion, true), repairs.RiskLow},
		{"target inside the title", dec("Jonathan Strange & Mr Norrell", "Jonathan Strange", junkAuthorSrcProvider, false), repairs.RiskReview},
		{"title inside the target", dec("Warbreaker", "Brandon Sanderson-Warbreaker", junkAuthorSrcProvider, false), repairs.RiskReview},
		{"target is junk itself", dec("Some Book", "A LitRPG Adventur", junkAuthorSrcProvider, false), repairs.RiskReview},
	}
	for _, c := range cases {
		if got := junkAuthorRow(c.d).Risk; got != c.want {
			t.Errorf("%s: risk %v, want %v", c.name, got, c.want)
		}
	}
}

// file: internal/plugins/maintenance/fixgroups_lint_test.go
// guid: 7dc237f7-2e05-4ac4-8aad-6e68a8aa7189

package maintenance

import (
	"sort"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/fixgroups"
	maintjobs "github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// fixFamilyKinds builds every kind of the three fix families the way the books
// module does (BooksTaskLists, BooksHeldTaskLists and the Repairs-lane
// registry), with zero deps: building a definition reads no dependency, so the
// list is the registered one without booting a store.
func fixFamilyKinds(t *testing.T) []string {
	t.Helper()
	p := &Plugin{}
	var defs []tasks.Definition
	jl, err := maintjobs.Kinds(maintjobs.KindDeps{}, nil)
	if err != nil {
		t.Fatalf("maintenance jobs: %v", err)
	}
	defs = append(defs, jl...)
	defs = append(defs, authorASINBackfillNative(nil, nil, nil))
	defs = append(defs, chaptersProviderNative(nil, t6g4Deps{}, nil))
	defs = append(defs, p.t6g1Kinds(t6g1Deps{}, nil)...)
	defs = append(defs, p.t6g2Kinds(t6g2Deps{}, nil)...)
	defs = append(defs, p.t6g3Kinds(t6g3Deps{}, nil)...)
	defs = append(defs, t6g4KindsUnchecked(t6g4Deps{}, nil)...)
	defs = append(defs, p.t6g5Kinds(t6g5Deps{}, nil)...)
	defs = append(defs, p.t6g6Kinds(t6g6Deps{}, nil)...)
	defs = append(defs, p.t6g7Kinds(t6g7Deps{}, nil)...)
	defs = append(defs, auxStoreCompactKindList(nil, nil)...)
	defs = append(defs, reviewHoldPayloadCheckKindList(nil, nil)...)
	var out []string
	for _, d := range defs {
		out = append(out, string(d.Kind()))
	}
	for _, f := range p.Repairs().List() {
		out = append(out, repairs.KindPrefix+f.ID())
	}
	sort.Strings(out)
	if len(out) < 100 {
		t.Fatalf("only %d fix-family kinds built; the enumeration is broken", len(out))
	}
	return out
}

const fixGroupsHelp = "Every fix must be in one group of internal/fixgroups (or in NotFixers with a reason). " +
	"Before adding a fixer, read that group's members and extend one that covers the same rows. " +
	"See docs/plans/2026-12-21-grouped-fix-operations.md and CLAUDE.md \"Adding a Fixer\"."

// fixGroupOf is the group a kind is a member of.
func fixGroupOf(kind string) (fixgroups.GroupID, bool) {
	for _, g := range fixgroups.Groups() {
		if _, ok := g.Member(kind); ok {
			return g.ID, true
		}
	}
	return "", false
}

// TestFixGroups_EveryKindIsListed: every registered kind of the fix families is
// a member of exactly one group or a NotFixers entry, and never both.
func TestFixGroups_EveryKindIsListed(t *testing.T) {
	for _, k := range fixFamilyKinds(t) {
		g, inGroup := fixGroupOf(k)
		why, notFix := fixgroups.NotFixers[k]
		switch {
		case !inGroup && !notFix:
			t.Errorf("%s is in no fix group. %s", k, fixGroupsHelp)
		case inGroup && notFix:
			t.Errorf("%s is in group %q and also in NotFixers (%s); pick one", k, g, why)
		}
	}
}

// TestFixGroups_EveryListedKindIsRegistered: the table names no kind that does
// not exist, so a rename or a removal updates the table in the same change.
func TestFixGroups_EveryListedKindIsRegistered(t *testing.T) {
	have := map[string]bool{}
	for _, k := range fixFamilyKinds(t) {
		have[k] = true
	}
	for _, g := range fixgroups.Groups() {
		for _, m := range g.Members {
			if !have[m.Kind] {
				t.Errorf("group %q lists %s, which is not a registered kind", g.ID, m.Kind)
			}
		}
	}
	for k := range fixgroups.NotFixers {
		if !have[k] {
			t.Errorf("NotFixers lists %s, which is not a registered kind", k)
		}
	}
}

// TestFixGroups_RepairsFixersAreKindsOfTheirPrefix pins the one string the
// table builds Repairs-lane kinds with to the repairs package's own prefix.
func TestFixGroups_RepairsFixersAreKindsOfTheirPrefix(t *testing.T) {
	for _, g := range fixgroups.Groups() {
		for _, m := range g.Members {
			if strings.HasPrefix(m.Kind, "books.repairs.") && !strings.HasPrefix(m.Kind, repairs.KindPrefix) {
				t.Errorf("%s: repairs.KindPrefix is %q", m.Kind, repairs.KindPrefix)
			}
		}
	}
}

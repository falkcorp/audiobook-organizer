// file: internal/repairs/library_guard_test.go
// version: 1.0.0
// guid: 9e4a7c13-6b20-4d85-8f31-c5a02e7d19b6
// last-edited: 2026-12-02

package repairs

import (
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/franchise"
)

// A Library franchise (the owner-manual libraries named by words alone) is
// skipped and counted by the framework guard every Repairs fixer runs under,
// whether the book names it in its title, its series row or its path. The
// list is injected with Batman stand-ins instead of the production names.
func TestRunPlan_LibraryFranchiseIsSkippedAndCounted(t *testing.T) {
	t.Cleanup(franchise.ReplaceLibraries([]franchise.Library{
		{Franchise: "gotham-knights", Terms: []string{"Court of Owls", "Knightfall"}},
	}))
	s := newMemStore()
	s.add("t1", " Batman: Knightfall ", "/lib/Author/One/one.m4b", nil)
	owls := 11
	s.add("s1", " Series Only ", "/lib/Author/Two/two.m4b", &owls)
	s.add("p1", " Path Only ", "/lib/Court of Owls/Three/three.m4b", nil)
	s.add("ok", " Batman: Hush ", "/lib/Author/Four/four.m4b", nil)
	f := &trimFixer{s: s}
	res, err := RunPlan(t.Context(), f, nil, PlanDeps{Guard: s, Concurrency: 3, Series: func(id int) string {
		if id == owls {
			return "The Court of Owls"
		}
		return ""
	}}, nopReporter{})
	require.NoError(t, err)
	byID := map[string]Row{}
	for _, r := range res.Rows {
		byID[r.RowID] = r
	}
	for _, id := range []string{"t1", "s1", "p1"} {
		require.Equal(t, SkipOwnerManual, byID[id].Skipped, "%s: %s", id, byID[id].SkipReason)
	}
	require.True(t, byID["ok"].Applicable(), "an unrelated Batman title is not held")
	require.Equal(t, 3, res.SkippedByKind[SkipOwnerManual])
	require.Equal(t, 1, res.Applicable)
}

// A franchise tag of a Library holds a book whose title, path and credits
// name nothing.
func TestGuardBooks_LibraryFranchiseTagHolds(t *testing.T) {
	t.Cleanup(franchise.ReplaceLibraries([]franchise.Library{
		{Franchise: "gotham-knights", Terms: []string{"Knightfall"}},
	}))
	s := newMemStore()
	s.add("tagged", "Escape from Reality", "/lib/neutral/x", nil)
	tags := tagMap{"tagged": {{Tag: "franchise:gotham-knights", Source: "franchise-matcher"}}}
	k, why, err := GuardBooks(s, tags, nil, NewPathResolver(), []string{"tagged"})
	require.NoError(t, err)
	require.Equal(t, SkipOwnerManual, k, why)
	require.Contains(t, why, "franchise:gotham-knights")
}

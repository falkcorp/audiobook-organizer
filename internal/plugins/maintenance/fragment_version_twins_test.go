// file: internal/plugins/maintenance/fragment_version_twins_test.go
// guid: c000eb7a-ad81-4d4b-804f-e468c01c67c0

package maintenance

import (
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// versionTwinFixture is a fragment whose file hash is a row of two live
// multi-file books, neither under iTunes: parent P (the version group's
// primary) and its other version V (is_primary_version=false). Before the
// version-twin rule this was "matches 2 rows of 2 parent books" (ambiguous),
// the Anansi Boys shape on prod 2026-12-16.
func versionTwinFixture(t *testing.T, vTitle string, pPrimary, vPrimary bool) (*dcFixture, string, string, string) {
	t.Helper()
	d := newDCFixture(t)
	p := d.copyBook(t, "P", "Dune", "lib/Dune", dcRow{track: 1, dur: 600, hash: "h1"}, dcRow{track: 2, dur: 600, hash: "h2"})
	v := d.copyBook(t, "V", vTitle, "lib/Dune (2nd copy)", dcRow{track: 1, dur: 600, hash: "h1"}, dcRow{track: 2, dur: 600, hash: "h2"})
	gid := "vg-dune"
	for id, prim := range map[string]bool{p: pPrimary, v: vPrimary} {
		prim := prim
		_, err := d.s.ModifyBook(id, func(b *database.Book) error {
			b.VersionGroupID = &gid
			b.IsPrimaryVersion = &prim
			return nil
		})
		require.NoError(t, err)
	}
	fp := d.file(t, "lib/Dune/02 Dune/02 Dune_copy1.mp3", 777)
	frag := d.book(t, "frag", "02", fp, nil)
	require.NoError(t, d.s.CreateBookFile(&database.BookFile{BookID: frag, FilePath: fp, OriginalFilename: "02.mp3", FileSize: 777, Duration: database.Secs(600), FileHash: "h2"}))
	return d, p, v, frag
}

func TestFragmentFixer_VersionTwinsAreOneParent(t *testing.T) {
	d, p, v, frag := versionTwinFixture(t, "Dune", true, false)
	before, err := d.s.GetBookByID(v)
	require.NoError(t, err)
	beforeRows, err := d.s.GetBookFiles(v)
	require.NoError(t, err)

	res := d.planFor(t, fragFixerID, "op-plan", nil)
	for _, row := range res.Rows {
		require.NotEqual(t, "ambiguous:"+frag, row.RowID, "two versions of one book are not rival parents: %s", row.SkipReason)
	}
	r := findParentRow(t, res, p)
	require.True(t, r.Applicable(), r.SkipReason)
	require.ElementsMatch(t, []string{p, frag}, r.BookIDs, "the other version is not in the row's books")
	require.Contains(t, fmt.Sprint(r.Evidence), "another version of parent "+p)

	out := d.applyFor(t, fragFixerID, "op-plan", "op-apply", []string{r.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	require.False(t, d.live(t, "frag"))
	after, err := d.s.GetBookByID(v)
	require.NoError(t, err)
	require.Equal(t, before.UpdatedAt, after.UpdatedAt, "the other version was never written")
	afterRows, err := d.s.GetBookFiles(v)
	require.NoError(t, err)
	require.Equal(t, beforeRows, afterRows)
	changes, err := d.s.GetOperationChanges("op-apply")
	require.NoError(t, err)
	for _, c := range changes {
		require.NotEqual(t, v, c.BookID, "nothing journaled against the other version")
	}
}

func TestFragmentFixer_VersionTwinRuleHolds(t *testing.T) {
	cases := []struct {
		name     string
		vTitle   string
		pPrimary bool
		vPrimary bool
		why      string
	}{
		{"no primary among the parents", "Dune", false, false, "none of them is its primary"},
		{"two primaries", "Dune", true, true, "both marked primary"},
		{"a version that is another work", "Dune Messiah", true, false, "is not the same work"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			d, _, _, frag := versionTwinFixture(t, tc.vTitle, tc.pPrimary, tc.vPrimary)
			r := findRow(t, d.planFor(t, fragFixerID, "op-plan", nil), "ambiguous:"+frag)
			require.Equal(t, fragSkipAmbiguous, r.Skipped)
			require.Contains(t, r.SkipReason, tc.why)
		})
	}
	t.Run("two version groups stay ambiguous", func(t *testing.T) {
		d, _, v, frag := versionTwinFixture(t, "Dune", true, false)
		other := "vg-other"
		_, err := d.s.ModifyBook(v, func(b *database.Book) error { b.VersionGroupID = &other; return nil })
		require.NoError(t, err)
		r := findRow(t, d.planFor(t, fragFixerID, "op-plan", nil), "ambiguous:"+frag)
		require.Equal(t, fragSkipAmbiguous, r.Skipped)
	})
}

func TestFragmentFixer_VersionTwinRuleIsDecidedAgainAtApply(t *testing.T) {
	setup := func(t *testing.T) (*dcFixture, string, string, string, repairs.Row) {
		d, p, v, frag := versionTwinFixture(t, "Dune", true, false)
		r := findParentRow(t, d.planFor(t, fragFixerID, "op-plan", nil), p)
		require.True(t, r.Applicable(), r.SkipReason)
		return d, p, v, frag, r
	}
	t.Run("the version left the group after the plan: refuses", func(t *testing.T) {
		d, _, v, _, r := setup(t)
		other := "vg-other"
		_, err := d.s.ModifyBook(v, func(b *database.Book) error { b.VersionGroupID = &other; return nil })
		require.NoError(t, err)
		require.Zero(t, d.applyFor(t, fragFixerID, "op-plan", "op-apply", []string{r.RowID}).Applied)
		require.True(t, d.live(t, "frag"))
	})
	t.Run("the primary moved to the other version: refuses", func(t *testing.T) {
		d, p, v, _, r := setup(t)
		yes, no := true, false
		_, err := d.s.ModifyBook(p, func(b *database.Book) error { b.IsPrimaryVersion = &no; return nil })
		require.NoError(t, err)
		_, err = d.s.ModifyBook(v, func(b *database.Book) error { b.IsPrimaryVersion = &yes; return nil })
		require.NoError(t, err)
		require.Zero(t, d.applyFor(t, fragFixerID, "op-plan", "op-apply", []string{r.RowID}).Applied)
		require.True(t, d.live(t, "frag"))
	})
}

// findParentRow is the plan's copy or hash-copy row for parent p.
func findParentRow(t *testing.T, res *repairs.PlanResult, p string) repairs.Row {
	t.Helper()
	for _, r := range res.Rows {
		if len(r.BookIDs) > 0 && (r.RowID == "copy:"+p || r.RowID == "hash-copy:"+p || hasPrefixParent(r, p)) {
			return r
		}
	}
	ids := make([]string, 0, len(res.Rows))
	for _, r := range res.Rows {
		ids = append(ids, r.RowID+" ["+r.Skipped+": "+r.SkipReason+"]")
	}
	t.Fatalf("no parent row for %s in %v", p, ids)
	return repairs.Row{}
}

func hasPrefixParent(r repairs.Row, p string) bool {
	for _, pre := range []string{"copy:", "hash-copy:"} {
		if len(r.RowID) > len(pre)+len(p) && r.RowID[:len(pre)+len(p)] == pre+p {
			return true
		}
	}
	return false
}

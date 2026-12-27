// file: internal/repairs/rowsort_test.go
// guid: ece5e097-bda3-40cd-b017-f56ac09ae43d

package repairs

import (
	"fmt"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
)

func pageIDs(t *testing.T, p *PlanResult, filter, class string, sort RowSort, offset, limit int) []string {
	t.Helper()
	page, err := p.SortedPage("op-plan", filter, class, sort, offset, limit)
	require.NoError(t, err)
	ids := []string{}
	for _, r := range page.Rows {
		ids = append(ids, r.RowID)
	}
	return ids
}

// TestSortedPage_SortsTheWholeListNotThePage: page 1 of a sorted list holds the
// first rows of the whole plan, and numbers in the text sort as numbers.
func TestSortedPage_SortsTheWholeListNotThePage(t *testing.T) {
	const n = 1200 // more than two read chunks
	rows := make([]Row, n)
	for i := range rows {
		rows[i] = Row{RowID: fmt.Sprintf("row-%04d", i), BookIDs: []string{"b"}, Title: fmt.Sprintf("Book %d", n-i),
			Reason: fmt.Sprintf("the book has %d files", (i*7)%n), Risk: RiskLow, Fingerprint: "f"}
	}
	s := newMemStore()
	res := planFor(t, s, &noBookIDsFixer{s: s, rows: rows})
	stored := storeSummary(t, s, s, res, "op-plan")
	for name, p := range map[string]*PlanResult{"in memory": res, "stored": stored} {
		t.Run(name, func(t *testing.T) {
			require.Equal(t, []string{"row-1199", "row-1198"}, pageIDs(t, p, FilterAll, "", RowSort{Key: SortTitle}, 0, 2))
			require.Equal(t, []string{"row-0000", "row-0001"}, pageIDs(t, p, FilterAll, "", RowSort{Key: SortTitle, Desc: true}, 0, 2))
			require.Equal(t, "row-0000", pageIDs(t, p, FilterAll, "", RowSort{Key: SortReason}, 0, 1)[0])

			var all []string
			for off := 0; off < n; off += 500 {
				all = append(all, pageIDs(t, p, FilterAll, "", RowSort{Key: SortReason}, off, 500)...)
			}
			slices.Sort(all)
			require.Len(t, slices.Compact(all), n, "the pages together list every row once")

			// Every risk ties: RowID order either way.
			require.Equal(t, []string{"row-0000", "row-0001"}, pageIDs(t, p, FilterAll, "", RowSort{Key: SortRisk, Desc: true}, 0, 2))
			require.Empty(t, pageIDs(t, p, FilterAll, "", RowSort{Key: SortTitle}, n, 5))
		})
	}
	_, err := stored.SortedPage("op-plan", FilterAll, "", RowSort{Key: "bogus"}, 0, 1)
	require.ErrorIs(t, err, ErrUnknownSort)
}

func TestSortFields_TextIsWhatTheColumnShows(t *testing.T) {
	f := sortFields{RowID: "r", BookIDs: []string{"b1"}, Reason: "why", Skipped: "kind", SkipReason: "held",
		Current: map[string]string{"size": "9", "path": "/a"}, Proposed: map[string]string{"size": "10", "path": "/a"}}
	require.Equal(t, "b1", f.text(SortTitle, false))
	require.Equal(t, "why", f.text(SortReason, false))
	require.Equal(t, "held", f.text(SortReason, true))
	require.Equal(t, "size: 9 → 10", f.text(SortChange, false))
}

// file: internal/repairs/planrows_test.go
// guid: 3f9c1b7a-6d42-4e08-b5a1-7c20e4d9f813

package repairs

import (
	"fmt"
	"slices"
	"sort"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// variedRows is a plan of rows in every combination of class, skip kind and
// owner flag the pager tells apart.
func variedRows(n int) []Row {
	classes := []string{"", "moved", "copy"}
	skips := []string{"", "", SkipITunes, "held"}
	rows := make([]Row, 0, n)
	for i := range n {
		r := Row{RowID: fmt.Sprintf("row-%03d", i), Title: fmt.Sprintf("Title %d", i), Reason: "r", Risk: RiskLow,
			Fingerprint: fmt.Sprintf("fp-%d", i), Class: classes[i%len(classes)], Skipped: skips[i%len(skips)]}
		if r.Skipped == "held" && i%2 == 0 {
			r.OwnerApplicable = true
		}
		switch {
		case i%5 == 0:
			r.Flags = []string{"zeta", "alpha"} // unsorted on purpose: RunPlan sorts
		case i%7 == 0:
			r.Flags = []string{"alpha", "alpha"} // duplicated on purpose: RunPlan de-duplicates
		}
		rows = append(rows, r)
	}
	return rows
}

// TestPage_FlagFilterListsExactlyTheFlaggedRows: ByFlag tallies the flags once
// per row (sorted, de-duplicated by the plan), "flag:<name>" pages exactly those
// rows, whatever their class or skip kind,
// and a malformed flag filter is an unknown filter.
func TestPage_FlagFilterListsExactlyTheFlaggedRows(t *testing.T) {
	s := newMemStore()
	f := &noBookIDsFixer{s: s, rows: variedRows(60)}
	res := planFor(t, s, f)
	wantAlpha, wantZeta := 0, 0
	for i := range res.Rows {
		require.True(t, sort.StringsAreSorted(res.Rows[i].Flags))
		if slices.Contains(res.Rows[i].Flags, "alpha") {
			wantAlpha++
		}
		if slices.Contains(res.Rows[i].Flags, "zeta") {
			wantZeta++
		}
	}
	require.Positive(t, wantAlpha)
	require.Equal(t, map[string]int{"alpha": wantAlpha, "zeta": wantZeta}, res.ByFlag)
	page, err := res.Page("op-plan", FilterFlagPrefix+"alpha", "", 0, 500)
	require.NoError(t, err)
	require.Equal(t, wantAlpha, page.Total, "the chip count is the rows it opens")
	require.Len(t, page.Rows, wantAlpha)
	for _, r := range page.Rows {
		require.Contains(t, r.Flags, "alpha")
	}
	require.Equal(t, res.ByFlag, page.ByFlag)
	_, err = res.Page("op-plan", FilterFlagPrefix, "", 0, 5)
	require.ErrorIs(t, err, ErrUnknownFilter)
}

func TestRunPlan_RefusesAFlagTheIndexCannotCarry(t *testing.T) {
	for _, bad := range []string{"", "a,b", "a b", "a\x00b", "tab\there"} {
		s := newMemStore()
		rows := variedRows(3)
		rows[1].Flags = []string{bad}
		f := &noBookIDsFixer{s: s, rows: rows}
		kt := newKit(t, s, f)
		rc := taskstest.NewFakeRun(t.Context(), kt.kind()).RC()
		src, err := kt.k.candidates(rc, nil)
		require.NoError(t, err)
		_, err = tasks.RunItems(rc, tasks.Fixed(1, "test"), src.Items, func(ic *tasks.ItemRC, c candidate) error {
			_, err := kt.k.evaluate(ic, nil, c)
			return err
		})
		require.Error(t, err, "flag %q", bad)
		require.Contains(t, err.Error(), "invalid row flag")
	}
}

func TestPlanWithout_DropsRowsOfHiddenBooks(t *testing.T) {
	rows := []Row{
		{RowID: "a", BookIDs: []string{"b1"}, Class: "x"},
		{RowID: "b", BookIDs: []string{"b1", "hidden"}, Class: "x"},
		{RowID: "c", BookIDs: []string{"b2"}, Members: []RowMember{{BookID: "hidden"}}, Class: "y"},
		{RowID: "d", BookIDs: []string{"b2"}, Class: "y", Skipped: "held"},
	}
	res := tallyPlan("f", nil, time.Unix(0, 0).UTC(), rows)
	page, err := res.Without(func(id string) bool { return id == "hidden" }).Page("op-plan", FilterAll, "", 0, 10)
	require.NoError(t, err)
	require.Equal(t, 2, page.Total)
	require.Equal(t, 1, page.Applicable)
	require.Equal(t, map[string]int{"x": 1, "y": 1}, page.ByClass)
	require.Equal(t, "a", page.Rows[0].RowID)
	require.Equal(t, "d", page.Rows[1].RowID)
	require.Len(t, res.Rows, 4, "the plan itself is not changed")
}

func TestPlanSelect_KeepsTheSummaryAndTheNamedRows(t *testing.T) {
	res := tallyPlan("f", nil, time.Unix(0, 0).UTC(), variedRows(10))
	sel := res.Select([]string{"row-007", "nope", "row-002", "row-007"})
	require.Len(t, sel.Rows, 2, "an unknown id is absent, a repeated one is listed once")
	require.Equal(t, "row-002", sel.Rows[0].RowID, "the plan's order")
	require.Equal(t, 10, sel.Total)
	require.Len(t, res.Rows, 10, "the plan itself is not changed")
}

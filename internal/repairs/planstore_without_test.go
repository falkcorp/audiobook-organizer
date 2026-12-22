// file: internal/repairs/planstore_without_test.go
// guid: 42eeb667-5781-41a1-b808-2f219d110cdd

package repairs

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestPlanWithout_DropsRowsOfHiddenBooks(t *testing.T) {
	rows := []Row{
		{RowID: "a", BookIDs: []string{"b1"}, Class: "x"},
		{RowID: "b", BookIDs: []string{"b1", "hidden"}, Class: "x"},
		{RowID: "c", BookIDs: []string{"b2"}, Members: []RowMember{{BookID: "hidden"}}, Class: "y"},
		{RowID: "d", BookIDs: []string{"b2"}, Class: "y", Skipped: "held"},
	}
	res := tallyPlan("f", nil, time.Unix(0, 0).UTC(), rows)
	s := newMemStore()
	for name, plan := range map[string]*PlanResult{"in memory": res, "stored": storeSummary(t, s, s, res, "op-plan")} {
		got, err := plan.Without(func(id string) bool { return id == "hidden" })
		require.NoError(t, err, name)
		page, err := got.Page("op-plan", FilterAll, "", 0, 10)
		require.NoError(t, err, name)
		require.Equal(t, 2, page.Total, name)
		require.Equal(t, 1, page.Applicable, name)
		require.Equal(t, map[string]int{"x": 1, "y": 1}, page.ByClass, name)
		require.Equal(t, "a", page.Rows[0].RowID, name)
		require.Equal(t, "d", page.Rows[1].RowID, name)
	}
	require.Len(t, res.Rows, 4, "the plan itself is not changed")
}

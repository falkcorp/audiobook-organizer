// file: internal/plugins/maintenance/version_group_primary_resume_test.go
// guid: 4e9a1c37-5b2d-4f86-a0e3-8c71d2b9f564

package maintenance

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

func explicitTrue(t *testing.T, f *vgRepairFixture, ids ...string) []string {
	t.Helper()
	var out []string
	for _, id := range ids {
		if f.flag(t, id) == "true" {
			out = append(out, id)
		}
	}
	return out
}

// The run is stopped after the winner is crowned and before B is demoted: the
// winner's write passes and the next, B's demotion, is refused. The group is
// left with two explicit primaries. Before the fix Apply stringified the
// Writer's error, the run saw no tasks.ErrFenced, the row settled as `failed` and a resume never
// re-ran it, so the double stayed. Now the row is aborted (not settled) and
// the resumed apply recognises its own half-write and finishes the group.
func TestRepairsOps_LeaseLostAfterWinnerResumesToOnePrimary(t *testing.T) {
	scan := &scriptedScan{renewsLeft: 1}
	f, p, ops := newRepairsFixture(t, scan)
	runPlanOp(t, p, ops, "op-plan")

	res, err := runApplyOp(t, p, ops, "op-plan", []string{"vg-double"})
	require.ErrorIs(t, err, context.Canceled)
	require.NotNil(t, res)
	require.Len(t, res.Rows, 1)
	row := res.Rows[0]
	require.Equal(t, repairs.OutcomeCanceledSkip, row.Outcome, "lease loss must not settle the row: %+v", row)
	require.Contains(t, row.Error, "partially applied", "the winner was written before the refusal")
	require.Equal(t, []string{"A", "B"}, explicitTrue(t, f, "A", "B", "C"), "half-written: A crowned, B not demoted")
	a, err := f.s.GetBookByID("A")
	require.NoError(t, err)
	require.Equal(t, "donor description", *a.Description, "the winner's carry-over landed with the crown")

	// Resume (the checkpoint carries the aborted row, which is not settled).
	scan.mu.Lock()
	scan.renewsLeft = -1
	scan.mu.Unlock()
	res2, err := runApplyOp(t, p, ops, "op-plan", []string{"vg-double"})
	require.NoError(t, err)
	require.Equal(t, 1, res2.Applied, "%+v", res2.Rows)
	require.Equal(t, []string{"A"}, explicitTrue(t, f, "A", "B", "C"), "exactly one primary after the resume")
	require.Equal(t, "false", f.flag(t, "B"))
	require.Equal(t, "false", f.flag(t, "C"))
}

// A change the fixer did not make is still refused: B set false by another
// writer (no history row from this fixer) after the half-write is not
// mistaken for this row's own demotion.
func TestRepairsOps_ResumeRefusesAChangeTheFixerDidNotMake(t *testing.T) {
	scan := &scriptedScan{renewsLeft: 1}
	f, p, ops := newRepairsFixture(t, scan)
	runPlanOp(t, p, ops, "op-plan")
	_, err := runApplyOp(t, p, ops, "op-plan", []string{"vg-double"})
	require.ErrorIs(t, err, context.Canceled)
	_, err = f.s.ModifyBook("B", func(b *database.Book) error {
		v := false
		b.IsPrimaryVersion = &v
		return nil
	})
	require.NoError(t, err)
	scan.mu.Lock()
	scan.renewsLeft = -1
	scan.mu.Unlock()
	res2, err := runApplyOp(t, p, ops, "op-plan", []string{"vg-double"})
	require.NoError(t, err)
	require.Equal(t, 1, res2.ChangedSincePlan, "%+v", res2.Rows)
	require.Equal(t, "nil", f.flag(t, "C"), "nothing more written")
}

// A winner still marked as merged into a book that is gone: crowning it clears
// the mark (a retired main copy would be left out of everything that skips
// retired books), the row says so and is for review, and a half-written row
// still resumes.
func TestRepairsOps_CrowningClearsAStaleMergeMark(t *testing.T) {
	scan := &scriptedScan{renewsLeft: 1}
	f, p, ops := newRepairsFixture(t, scan)
	_, err := f.s.ModifyBook("A", func(b *database.Book) error {
		b.MergedIntoBookID = new("GONE")
		return nil
	})
	require.NoError(t, err)

	rows, err := f.fixer(p).Plan(context.Background(), nil, &repairsOpReporter{})
	require.NoError(t, err)
	i := slices.IndexFunc(rows, func(r repairs.Row) bool { return r.RowID == "vg-double" })
	require.GreaterOrEqual(t, i, 0)
	require.Equal(t, "A", rows[i].Proposed["primary"])
	require.Equal(t, "GONE", rows[i].Proposed["clear_merged_into"])
	require.Equal(t, repairs.RiskReview, rows[i].Risk)
	require.Contains(t, rows[i].Reason, "in the trash or gone")

	runPlanOp(t, p, ops, "op-plan")
	_, err = runApplyOp(t, p, ops, "op-plan", []string{"vg-double"})
	require.ErrorIs(t, err, context.Canceled)
	scan.mu.Lock()
	scan.renewsLeft = -1
	scan.mu.Unlock()
	res, err := runApplyOp(t, p, ops, "op-plan", []string{"vg-double"})
	require.NoError(t, err)
	require.Equal(t, 1, res.Applied, "%+v", res.Rows)
	require.Equal(t, []string{"A"}, explicitTrue(t, f, "A", "B", "C"))
	a, err := f.s.GetBookByID("A")
	require.NoError(t, err)
	require.Nil(t, a.MergedIntoBookID)
	require.False(t, a.IsRetired())
}

// file: internal/plugins/maintenance/owner_lists_test.go
// guid: 440455e5-f266-4be0-b415-a719eb9df401

package maintenance

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
)

// approve puts sum on an approved list for the test.
func approve(t *testing.T, lists map[string]string, sum string, err error) {
	t.Helper()
	require.NoError(t, err)
	lists[sum] = "test"
	t.Cleanup(func() { delete(lists, sum) })
}

// A Doctor Who book gets the author a person gave only through exactly the list
// the owner approved: not without the approval, not from a part of the list or a
// longer one, and not when another fixer's list has the approval. The revert puts
// the reader back.
func TestJunkAuthorFixer_OwnerApprovedList(t *testing.T) {
	f := newJunkFixture(t)
	writer := f.author("Terrance Dicks")
	f.book(junkBookSpec{title: "Some Novel", path: "/lib/novel", author: "Terrance Dicks"})
	reader := f.author("Anton Lesser")
	book := func(title string) string {
		return f.book(junkBookSpec{title: title, path: "/lib/" + title, author: "Anton Lesser"})
	}
	dw, dw2, plain := book("Doctor Who: Placebo Effect"), book("Torchwood: Border Princes"), book("Bleak House")
	to := func(id string) givenAuthor {
		return givenAuthor{BookID: id, From: "Anton Lesser", To: "Terrance Dicks"}
	}
	list := []givenAuthor{to(dw), to(dw2), to(plain)}

	plan := func(given []givenAuthor) (*repairs.PlanResult, map[string]string) {
		raw, err := json.Marshal(junkAuthorParams{Books: given})
		require.NoError(t, err)
		res, err := repairrun.Plan(context.Background(), f.fixer, raw, repairrun.Deps{Guard: f.s})
		require.NoError(t, err)
		skipped := map[string]string{}
		for _, r := range res.Rows {
			skipped[r.RowID] = r.Skipped
		}
		return res, skipped
	}
	held := map[string]string{dw: repairs.SkipOwnerManual, dw2: repairs.SkipOwnerManual, plain: ""}
	_, skipped := plan(list)
	require.Equal(t, held, skipped, "not an approved list")

	sum, err := authorListSum(list)
	approve(t, ownerApprovedDetailLists, sum, err)
	_, skipped = plan(list)
	require.Equal(t, held, skipped, "approved for another fixer")

	approve(t, ownerApprovedAuthorLists, sum, err)
	_, skipped = plan(list[:2])
	require.Equal(t, repairs.SkipOwnerManual, skipped[dw], "part of an approved list is not that list")
	other := to(plain)
	other.BookID = book("Hard Times")
	_, skipped = plan(append(list[:3:3], other))
	require.Equal(t, repairs.SkipOwnerManual, skipped[dw], "nor is a longer one")

	res, skipped := plan(list)
	require.Equal(t, map[string]string{dw: "", dw2: "", plain: ""}, skipped)
	stored := roundTripPlan(t, res)
	w := repairs.NewWriter(f.s, f.s, f.fixer.ID(), "bulk_update", "repairs-").WithJournal(f.s, f.s, junkTestOpID).
		WithCredits(f.s).WithFieldStates(f.s)
	out, err := repairrun.Apply(context.Background(), f.fixer, &stored, "plan-1", []string{dw, dw2, plain}, repairrun.Deps{Guard: f.s, Writer: w, OpID: junkTestOpID})
	require.NoError(t, err)
	require.Equal(t, 3, out.Applied, "outcomes %v", out.ByOutcome)
	require.Equal(t, []int{writer}, f.credits(dw))
	require.Equal(t, writer, *f.primary(dw))

	rev, err := audiobooks.NewRevertService(f.s).RevertOperation(junkTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, []int{reader}, f.credits(dw))
	require.Equal(t, reader, *f.primary(dw))
}

// The approval can be withdrawn between plan and apply: the stored plan then
// changes nothing. A credit the fixer finds by itself never counts as listed.
func TestJunkAuthorFixer_OwnerListNeedsTheApprovalAtApply(t *testing.T) {
	f := newJunkFixture(t)
	f.author("Terrance Dicks")
	dw := f.book(junkBookSpec{title: "Doctor Who: Placebo Effect", path: "/lib/dw", author: "Anton Lesser"})
	list := []givenAuthor{{BookID: dw, From: "Anton Lesser", To: "Terrance Dicks"}}
	sum, err := authorListSum(list)
	approve(t, ownerApprovedAuthorLists, sum, err)
	raw, err := json.Marshal(junkAuthorParams{Books: list})
	require.NoError(t, err)
	res, err := repairrun.Plan(context.Background(), f.fixer, raw, repairrun.Deps{Guard: f.s})
	require.NoError(t, err)
	require.Empty(t, res.Rows[0].Skipped)
	stored := roundTripPlan(t, res)

	delete(ownerApprovedAuthorLists, sum)
	w := repairs.NewWriter(f.s, f.s, f.fixer.ID(), "bulk_update", "repairs-").WithJournal(f.s, f.s, junkTestOpID).
		WithCredits(f.s).WithFieldStates(f.s)
	out, err := repairrun.Apply(context.Background(), f.fixer, &stored, "plan-1", []string{dw}, repairrun.Deps{Guard: f.s, Writer: w, OpID: junkTestOpID})
	require.NoError(t, err)
	require.Zero(t, out.Applied, "outcomes %v", out.ByOutcome)
	require.Equal(t, []int{f.author("Anton Lesser")}, f.credits(dw))

	state, err := json.Marshal(junkAuthorPlanState{People: []int{1}})
	require.NoError(t, err)
	require.False(t, f.fixer.OwnerListed(repairs.Row{State: state}))
	require.False(t, f.fixer.OwnerListed(repairs.Row{}))
}

// A details list (the narrator of a swapped pair) follows the same rule.
func TestJunkTitleFixer_OwnerApprovedDetails(t *testing.T) {
	c := newChapterFixture(t)
	id := c.wrongBook("/lib/Doctor Who/Placebo Effect")
	list := []givenDetails{{BookID: id, Fields: []givenDetail{{Field: detailNarrator, From: "Will Patton", To: "Tom Baker"}}}}
	require.Equal(t, repairs.SkipOwnerManual, c.planDetails(list...).Rows[0].Skipped, "not an approved list")

	sum, err := detailListSum(list)
	approve(t, ownerApprovedDetailLists, sum, err)
	wider := []givenDetails{{BookID: id, Fields: append(list[0].Fields[:1:1], givenDetail{Field: "genre", From: "History", To: ""})}}
	require.Equal(t, repairs.SkipOwnerManual, c.planDetails(wider...).Rows[0].Skipped, "one more field is another list")

	before := c.state(id)
	res := c.planDetails(list...)
	require.Empty(t, res.Rows[0].Skipped)
	const opID = "op-owner-details"
	require.Equal(t, 1, c.applyDetails(res, opID, id).Applied)
	require.Equal(t, "Tom Baker", *c.state(id).book.Narrator)

	rev, err := audiobooks.NewRevertService(c.st).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, before.narrators, c.state(id).narrators)
	require.Equal(t, before.book.Narrator, c.state(id).book.Narrator)
}

func TestOwnerListSum(t *testing.T) {
	a, b := givenAuthor{BookID: "a", From: "1", To: "2"}, givenAuthor{BookID: "b", From: "1", Authors: []string{"2", "3"}}
	sum := func(l ...givenAuthor) string {
		s, err := authorListSum(l)
		require.NoError(t, err)
		return s
	}
	require.Equal(t, sum(a, b), sum(b, a), "the order of the books does not matter")
	c := b
	c.Authors = []string{"3", "2"}
	require.NotEqual(t, sum(a, b), sum(a, c), "the order of a book's authors does")
	c = b
	c.CreateMissing = true
	require.NotEqual(t, sum(a, b), sum(a, c))
	empty, err := detailListSum(nil)
	require.NoError(t, err)
	require.NotEqual(t, sum(), empty, "each kind has its own sums")
}

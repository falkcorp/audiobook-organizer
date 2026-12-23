// file: internal/plugins/maintenance/junk_title_given_test.go
// guid: 8d1883b2-e762-430f-bcd4-599fa7307c1e

package maintenance

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// A person's list is planned as given: only its books, even one the evidence
// rules hold (it shares a folder and its clean title is taken), and never one
// whose title moved, is locked, or is gone. The revert puts the title back.
func TestJunkTitleFixer_GivenTitles(t *testing.T) {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	author, err := st.CreateAuthor("Some Author")
	require.NoError(t, err)
	add := func(title, path string) string { return addJunkBook(t, st, title, &author.ID, path) }
	held := add("02 - Brosk", "/lib/shared/02 - Brosk.m4b")
	add("Brosk", "/lib/shared/Brosk.m4b")
	odd := add("001-132 EV02 The Long Night", "/mnt/data/books/itunes/n/a.m4b") // an iTunes file does not hold it
	moved := add("Renamed Since", "/lib/m/a.m4b")
	locked := add("03 - Tarn", "/lib/t/a.m4b")
	add("04 - Not Listed", "/lib/x/a.m4b")
	require.NoError(t, st.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: locked, Field: "title", OverrideLocked: true}))
	require.Equal(t, junkSkipPossibleFragment, planRows(t, st)[held].Skipped, "the evidence rules hold it")

	raw, err := json.Marshal(junkTitleParams{Titles: []givenTitle{
		{held, "02 - Brosk", "Brosk"}, {odd, "001-132 EV02 The Long Night", "The Long Night"},
		{moved, "05 - Renamed", "Renamed"}, {locked, "03 - Tarn", "Tarn"}, {"nope", "06 - Gone", "Gone"}}})
	require.NoError(t, err)
	f := newJunkTitleFixer(&Plugin{deps: fakeDeps{store: st}, standDownWait: noWait})
	res, err := repairs.RunPlan(context.Background(), f, raw, repairs.PlanDeps{Guard: st}, &fakeReporter{})
	require.NoError(t, err)
	skipped := map[string]string{}
	for _, r := range res.Rows {
		skipped[r.RowID] = r.Skipped
	}
	require.Equal(t, map[string]string{held: "", odd: "", moved: junkSkipTitleMoved, locked: junkSkipUserLocked,
		"nope": junkSkipGone}, skipped)

	const opID = "op-given"
	plan := roundTripPlan(t, res)
	out, err := repairs.RunApply(context.Background(), f, &plan, "plan-1", []string{held, odd, moved, locked}, false,
		repairs.ApplyDeps{Guard: st, OpID: opID, Writer: repairs.NewWriter(st, st, f.ID(), "bulk_update", "repairs-").
			WithJournal(st, st, opID).WithFieldStates(st)}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 2, out.Applied, "outcomes %v", out.ByOutcome)
	title := func(id string) string {
		b, err := st.GetBookByID(id)
		require.NoError(t, err)
		return b.Title
	}
	require.Equal(t, []string{"Brosk", "The Long Night", "Renamed Since", "03 - Tarn"},
		[]string{title(held), title(odd), title(moved), title(locked)})

	rev, err := audiobooks.NewRevertService(st).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, "02 - Brosk", title(held))
	require.Equal(t, "001-132 EV02 The Long Night", title(odd))
}

func TestParseJunkTitleParams(t *testing.T) {
	for _, raw := range []string{"", "null", "{}", `{"titles":[]}`} {
		got, err := parseJunkTitleParams(json.RawMessage(raw))
		require.NoError(t, err, raw)
		require.Empty(t, got, raw)
	}
	for name, raw := range map[string]string{
		"unknown key":  `{"title":[]}`,
		"no old title": `{"titles":[{"book_id":"a","to":"B"}]}`,
		"twice":        `{"titles":[{"book_id":"a","from":"1 - B","to":"B"},{"book_id":"a","from":"1 - B","to":"C"}]}`,
		"still junk":   `{"titles":[{"book_id":"a","from":"01 - 02 - B","to":"02 - B"}]}`,
		"no change":    `{"titles":[{"book_id":"a","from":"B","to":"B"}]}`,
	} {
		_, err := parseJunkTitleParams(json.RawMessage(raw))
		require.Error(t, err, name)
	}
}

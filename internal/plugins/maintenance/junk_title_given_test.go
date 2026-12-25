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
	number := add("Peter Clines", "/lib/n/14.m4b")
	add("04 - Not Listed", "/lib/x/a.m4b")
	require.NoError(t, st.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: locked, Field: "title", OverrideLocked: true}))
	require.Equal(t, junkSkipPossibleFragment, planRows(t, st)[held].Skipped, "the evidence rules hold it")

	raw, err := json.Marshal(junkTitleParams{Titles: []givenTitle{
		{BookID: held, From: "02 - Brosk", To: "Brosk"},
		{BookID: odd, From: "001-132 EV02 The Long Night", To: "The Long Night"},
		{BookID: moved, From: "05 - Renamed", To: "Renamed"}, {BookID: locked, From: "03 - Tarn", To: "Tarn"},
		{BookID: "nope", From: "06 - Gone", To: "Gone"},
		{BookID: number, From: "Peter Clines", To: "14", NumberTitle: true}}})
	require.NoError(t, err)
	f := newJunkTitleFixer(&Plugin{deps: fakeDeps{store: st}, standDownWait: noWait})
	res, err := repairs.RunPlan(context.Background(), f, raw, repairs.PlanDeps{Guard: st}, &fakeReporter{})
	require.NoError(t, err)
	skipped := map[string]string{}
	for _, r := range res.Rows {
		skipped[r.RowID] = r.Skipped
	}
	require.Equal(t, map[string]string{held: "", odd: "", moved: junkSkipTitleMoved, locked: junkSkipUserLocked,
		"nope": junkSkipGone, number: ""}, skipped)

	const opID = "op-given"
	plan := roundTripPlan(t, res)
	out, err := repairs.RunApply(context.Background(), f, &plan, "plan-1", []string{held, odd, moved, locked, number}, false,
		repairs.ApplyDeps{Guard: st, OpID: opID, Writer: repairs.NewWriter(st, st, f.ID(), "bulk_update", "repairs-").
			WithJournal(st, st, opID).WithFieldStates(st)}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 3, out.Applied, "outcomes %v", out.ByOutcome)
	title := func(id string) string {
		b, err := st.GetBookByID(id)
		require.NoError(t, err)
		return b.Title
	}
	require.Equal(t, "14", title(number))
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
		"no position":  `{"titles":[{"book_id":"a","from":"1 - B","to":"B","series":"S"}]}`,
		"no series":    `{"titles":[{"book_id":"a","from":"1 - B","to":"B","position":3}]}`,
		"no change":    `{"titles":[{"book_id":"a","from":"B","to":"B"}]}`,
		"bare number":  `{"titles":[{"book_id":"a","from":"B","to":"14"}]}`,
		"no operation": `{"titles":[{"book_id":"a","from":"1 - B","to":"B","repair_lock":"repair:"}]}`,
		"not a number": `{"titles":[{"book_id":"a","from":"B","to":"Track 14","number_title":true}]}`,
	} {
		_, err := parseJunkTitleParams(json.RawMessage(raw))
		require.Error(t, err, name)
	}
	got, err := parseJunkTitleParams(json.RawMessage(`{"titles":[{"book_id":"a","from":"Peter Clines","to":"14","number_title":true}]}`))
	require.NoError(t, err)
	require.Equal(t, "14", got[0].To)
}

// A given title may move its number into the series position. The Doctor Who
// guard holds such a book unless the plan is exactly a list whose checksum is
// approved in the code, and one more title in the list is enough to lose it.
func TestJunkTitleFixer_GivenSeriesAndOwnerList(t *testing.T) {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	author, err := st.CreateAuthor("Some Author")
	require.NoError(t, err)
	dw, err := st.CreateSeries("Doctor Who", nil)
	require.NoError(t, err)
	master, err := st.CreateSeries("The War Master", &author.ID)
	require.NoError(t, err)
	add := func(title string, series, pos int) string {
		id := addJunkBook(t, st, title, &author.ID, "/lib/"+title+"/a.m4b")
		_, err := st.ModifyBook(id, func(b *database.Book) error {
			b.SeriesID = &series
			if pos > 0 {
				b.SeriesSequence = &pos
			}
			return nil
		})
		require.NoError(t, err)
		return id
	}
	own := add("1001 Runtime", master.ID, 10)
	fresh1, fresh2 := add("101 The Calendar Man", dw.ID, 0), add("102 The Top of the Tree", dw.ID, 0)
	add("Taken", master.ID, 1002)
	clash := add("1002 Orpheus", master.ID, 10)
	given := []givenTitle{
		{own, "1001 Runtime", "Runtime", "The War Master", 1001, false, ""},
		{fresh1, "101 The Calendar Man", "The Calendar Man", "Doctor Who: New Range", 101, false, ""},
		{fresh2, "102 The Top of the Tree", "The Top of the Tree", "Doctor Who: New Range", 102, false, ""},
		{clash, "1002 Orpheus", "Orpheus", "The War Master", 1002, false, ""}}

	f := newJunkTitleFixer(&Plugin{deps: fakeDeps{store: st}, standDownWait: noWait})
	all, err := st.GetAllSeries()
	require.NoError(t, err)
	names := repairs.SeriesNamesFrom(all)
	plan := func(g []givenTitle) (*repairs.PlanResult, json.RawMessage, map[string]string) {
		raw, err := json.Marshal(junkTitleParams{Titles: g})
		require.NoError(t, err)
		res, err := repairs.RunPlan(context.Background(), f, raw, repairs.PlanDeps{Guard: st, Series: names}, &fakeReporter{})
		require.NoError(t, err)
		skipped := map[string]string{}
		for _, r := range res.Rows {
			skipped[r.RowID] = r.Skipped
		}
		return res, raw, skipped
	}
	_, _, skipped := plan(given)
	require.Equal(t, repairs.SkipOwnerManual, skipped[fresh1], "not an approved list")

	sum := givenListSum(given)
	ownerApprovedTitleLists[sum] = "test"
	t.Cleanup(func() { delete(ownerApprovedTitleLists, sum) })
	_, _, skipped = plan(given[:3])
	require.Equal(t, repairs.SkipOwnerManual, skipped[fresh1], "part of an approved list is not that list")
	res, _, skipped := plan(given)
	require.Equal(t, map[string]string{own: "", fresh1: "", fresh2: "", clash: junkSkipNeedsManual}, skipped)

	const opID = "op-given-series"
	stored := roundTripPlan(t, res)
	out, err := repairs.RunApply(context.Background(), f, &stored, "plan-1", []string{own, fresh1, fresh2, clash}, false,
		repairs.ApplyDeps{Guard: st, Series: names, OpID: opID, Writer: repairs.NewWriter(st, st, f.ID(), "bulk_update", "repairs-").
			WithJournal(st, st, opID).WithFieldStates(st)}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 3, out.Applied, "outcomes %v", out.ByOutcome)

	state := func(id string) (string, string, string) {
		b, err := st.GetBookByID(id)
		require.NoError(t, err)
		return b.Title, intPtrString(b.SeriesID), intPtrString(b.SeriesSequence)
	}
	title, series, pos := state(own)
	require.Equal(t, []string{"Runtime", intPtrString(&master.ID), "1001"}, []string{title, series, pos})
	made, err := st.GetSeriesByName("Doctor Who: New Range", nil)
	require.NoError(t, err)
	require.NotNil(t, made)
	for id, want := range map[string]string{fresh1: "101", fresh2: "102"} {
		_, series, pos = state(id)
		require.Equal(t, []string{intPtrString(&made.ID), want}, []string{series, pos}, "one shared new series")
	}
	locks, err := database.LockedUserFields(st, own)
	require.NoError(t, err)
	require.True(t, locks[database.FieldKeyTitle] && locks[database.FieldKeySeriesName] && locks[database.FieldKeySeriesPosition])

	rev, err := audiobooks.NewRevertService(st).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	title, series, pos = state(own)
	require.Equal(t, []string{"1001 Runtime", intPtrString(&master.ID), "10"}, []string{title, series, pos})
	title, series, pos = state(fresh1)
	require.Equal(t, []string{"101 The Calendar Man", intPtrString(&dw.ID), ""}, []string{title, series, pos})
	locks, err = database.LockedUserFields(st, own)
	require.NoError(t, err)
	require.Empty(t, locks)
}

func TestGivenListSum(t *testing.T) {
	a, b := givenTitle{BookID: "a", From: "1", To: "B"}, givenTitle{BookID: "b", From: "2", To: "C", Series: "S", Position: 2}
	require.Equal(t, givenListSum([]givenTitle{a, b}), givenListSum([]givenTitle{b, a}), "the order does not matter")
	b.Position = 3
	require.NotEqual(t, givenListSum([]givenTitle{a, b}), givenListSum([]givenTitle{a, {"b", "2", "C", "S", 2, false, ""}}))
}

// A title that an earlier repair locked can be replaced, but only by a list that
// names that repair's operation. A person's lock is never replaced, whatever the
// list names. The revert hands the title and the earlier lock back.
func TestJunkTitleFixer_GivenTitleOverRepairLock(t *testing.T) {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	author, err := st.CreateAuthor("Some Author")
	require.NoError(t, err)
	series, err := st.CreateSeries("The Best", &author.ID)
	require.NoError(t, err)
	add := func(title string, lock database.MetadataFieldState) string {
		id := addJunkBook(t, st, title, &author.ID, "/lib/"+title+"/a.m4b")
		lock.BookID, lock.Field, lock.OverrideLocked = id, database.FieldKeyTitle, true
		require.NoError(t, st.UpsertMetadataFieldState(&lock))
		return id
	}
	const earlier = "op-earlier"
	byRepair := database.MetadataFieldState{LockSource: database.RepairLockSource(earlier)}
	value := `"Mine"`
	named, moves := add("Best {1.23gb}", byRepair), add("Best 3 {1.4gb}", byRepair)
	unnamed, other := add("Not Named {2gb}", byRepair), add("Other {2gb}", byRepair)
	person := add("Person {2gb}", database.MetadataFieldState{})
	valued := add("Valued {2gb}", database.MetadataFieldState{LockSource: byRepair.LockSource, OverrideValue: &value})
	late := add("Late {2gb}", byRepair)

	raw, err := json.Marshal(junkTitleParams{Titles: []givenTitle{
		{BookID: named, From: "Best {1.23gb}", To: "Best", RepairLock: earlier},
		{BookID: moves, From: "Best 3 {1.4gb}", To: "Best Three", Series: "The Best", Position: 3, RepairLock: earlier},
		{BookID: unnamed, From: "Not Named {2gb}", To: "Not Named"},
		{BookID: other, From: "Other {2gb}", To: "Other", RepairLock: "op-another"},
		{BookID: person, From: "Person {2gb}", To: "Person", RepairLock: earlier},
		{BookID: valued, From: "Valued {2gb}", To: "Valued", RepairLock: earlier},
		{BookID: late, From: "Late {2gb}", To: "Late", RepairLock: earlier}}})
	require.NoError(t, err)
	f := newJunkTitleFixer(&Plugin{deps: fakeDeps{store: st}, standDownWait: noWait})
	res, err := repairs.RunPlan(context.Background(), f, raw, repairs.PlanDeps{Guard: st}, &fakeReporter{})
	require.NoError(t, err)
	skipped := map[string]string{}
	for _, r := range res.Rows {
		skipped[r.RowID] = r.Skipped
	}
	require.Equal(t, map[string]string{named: "", moves: "", unnamed: junkSkipRepairLocked, other: junkSkipRepairLocked,
		person: junkSkipUserLocked, valued: junkSkipUserLocked, late: ""}, skipped)

	// A person takes the title over between the preview and the apply.
	require.NoError(t, st.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: late, Field: database.FieldKeyTitle, OverrideLocked: true}))

	const opID = "op-given-lock"
	plan := roundTripPlan(t, res)
	out, err := repairs.RunApply(context.Background(), f, &plan, "plan-1", []string{named, moves, unnamed, other, person, valued, late}, false,
		repairs.ApplyDeps{Guard: st, OpID: opID, Writer: repairs.NewWriter(st, st, f.ID(), "bulk_update", "repairs-").
			WithJournal(st, st, opID).WithFieldStates(st)}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 2, out.Applied, "outcomes %v", out.ByOutcome)
	state := func(id string) [2]string {
		b, err := st.GetBookByID(id)
		require.NoError(t, err)
		rows, err := st.GetMetadataFieldStates(id)
		require.NoError(t, err)
		for i := range rows {
			if rows[i].Field == database.FieldKeyTitle && rows[i].OverrideLocked {
				return [2]string{b.Title, rows[i].LockSource}
			}
		}
		return [2]string{b.Title, "no lock"}
	}
	require.Equal(t, [2]string{"Best", database.RepairLockSource(opID)}, state(named))
	require.Equal(t, [2]string{"Best Three", database.RepairLockSource(opID)}, state(moves))
	require.Equal(t, [2]string{"Late {2gb}", ""}, state(late))
	require.Equal(t, [2]string{"Other {2gb}", byRepair.LockSource}, state(other))

	rev, err := audiobooks.NewRevertService(st).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed, "%+v", rev)
	require.Equal(t, [2]string{"Best {1.23gb}", byRepair.LockSource}, state(named), "the earlier repair owns its lock again")
	require.Equal(t, [2]string{"Best 3 {1.4gb}", byRepair.LockSource}, state(moves))
	b, err := st.GetBookByID(moves)
	require.NoError(t, err)
	require.Nil(t, b.SeriesID, "%v", series.ID)
}

// The late re-check inside the write refuses a lock the list does not name.
func TestWriteGivenTitle_LockChangedLate(t *testing.T) {
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	id := addJunkBook(t, st, "Best {1.23gb}", nil, "/lib/b/a.m4b")
	w := repairs.NewWriter(st, st, "x", "bulk_update", "repairs-").WithJournal(st, st, "op-w").WithFieldStates(st)
	for _, lock := range []database.MetadataFieldState{{}, {LockSource: database.RepairLockSource("op-other")}} {
		lock.BookID, lock.Field, lock.OverrideLocked = id, database.FieldKeyTitle, true
		require.NoError(t, st.UpsertMetadataFieldState(&lock))
		require.ErrorIs(t, writeTitleOverRepairLock(w, st, id, "Best {1.23gb}", "Best", "op-earlier"), repairs.ErrChangedSincePlan)
	}
	b, err := st.GetBookByID(id)
	require.NoError(t, err)
	require.Equal(t, "Best {1.23gb}", b.Title)
}

func TestGivenListSum_RepairLock(t *testing.T) {
	a := givenTitle{BookID: "a", From: "1", To: "B"}
	b := a
	b.RepairLock = "op-1"
	require.NotEqual(t, givenListSum([]givenTitle{a}), givenListSum([]givenTitle{b}), "an approved list does not cover replacing a lock")
}

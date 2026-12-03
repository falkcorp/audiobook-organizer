// file: internal/plugins/maintenance/added_at_backfill_fixer_test.go
// version: 1.0.0
// guid: 6e1b8d24-3a9f-4c57-b0d8-5f2a7c946e31
// last-edited: 2026-12-02

package maintenance

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// aaLibrary is a small library of Batman books covering every verdict of the
// added-at backfill. Every "copy" is a live organized row created AFTER its
// source (CreateBook stamps created_at = now, in creation order).
type aaLibrary struct {
	st *database.PebbleStore
	// journalCopy: source named by its book_create journal row; the source
	// carries an explicit AddedAt.
	journalSrc, journalCopy string
	// pathCopy: source found through its organize path-change row; the
	// source has only a CreatedAt.
	pathSrc, pathCopy string
	// groupCopy: no link rows; its group holds exactly one older source.
	groupSrc, groupCopy string
	// ambiguousCopy: no link rows; its group holds two older sources.
	ambiguousCopy string
	// chainCopy -> chainMid (journal) -> chainRoot (path); chainRoot has AddedAt.
	chainRoot, chainMid, chainCopy string
	// datedCopy2 -> datedMid (journal) -> datedRoot (path): the intermediate
	// copy already carries a date added, so the walk stops there and never
	// reads the newer root's created_at.
	datedRoot, datedMid, datedCopy2 string
	// inPlace: an original organized in place (created elsewhere, moved), in a
	// group with an older source row. Not a copy: not a row.
	inPlace string
	// rivalA, rivalB: two unlinked copies of one group with one source.
	rivalA, rivalB string
	// notEarlierCopy: its source's date added is LATER than the copy.
	notEarlierCopy string
	// bsgCopy: the copy is in a Battlestar Galactica series.
	bsgCopy string
	// dwCopy: the source is in a Doctor Who series (framework guard).
	dwCopy string
	// datedCopy already carries AddedAt; trashedCopy is retired. Neither is a row.
	datedCopy, trashedCopy string
}

var (
	aaAdded2023 = time.Date(2023, 5, 1, 8, 0, 0, 0, time.UTC)
	aaAdded2024 = time.Date(2024, 3, 1, 8, 0, 0, 0, time.UTC)
)

func newAALibrary(t *testing.T) *aaLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	l := &aaLibrary{st: st}
	n := 0
	strp := func(s string) *string { return &s }
	book := func(title, dir, state, group string, mut func(*database.Book)) string {
		t.Helper()
		n++
		path := "/srv/" + dir + "/aa" + string(rune('a'+n)) + ".m4b"
		b, err := st.CreateBook(&database.Book{Title: title, FilePath: path, Format: "m4b"})
		require.NoError(t, err)
		_, err = st.ModifyBook(b.ID, func(x *database.Book) error {
			x.LibraryState = strp(state)
			if group != "" {
				x.VersionGroupID = strp(group)
			}
			if mut != nil {
				mut(x)
			}
			return nil
		})
		require.NoError(t, err)
		// Distinct created_at per row, whatever the clock's resolution.
		time.Sleep(2 * time.Millisecond)
		return b.ID
	}
	journal := func(copyID, srcID string) {
		t.Helper()
		require.NoError(t, st.CreateOperationChange(&database.OperationChange{
			ID: "chg-" + copyID, OperationID: "op-organize", BookID: copyID, ChangeType: "book_create",
			FieldName: "organized_version", NewValue: "version_of:" + srcID + " path:/srv/library/x"}))
	}
	organizedFrom := func(copyID, srcID string) {
		t.Helper()
		src, err := st.GetBookByID(srcID)
		require.NoError(t, err)
		cp, err := st.GetBookByID(copyID)
		require.NoError(t, err)
		require.NoError(t, st.RecordPathChange(&database.BookPathChange{BookID: copyID, OldPath: src.FilePath,
			NewPath: cp.FilePath, ChangeType: "organize"}))
	}
	at := func(v time.Time) func(*database.Book) { return func(b *database.Book) { b.AddedAt = &v } }

	l.journalSrc = book("Batman: Year One", "import", "organized_source", "g-journal", at(aaAdded2024))
	l.pathSrc = book("Batman: The Long Halloween", "import", "organized_source", "g-path", nil)
	l.groupSrc = book("Batman: Hush", "import", "organized_source", "g-group", nil)
	book("Batman: Dark Victory", "import", "organized_source", "g-ambiguous", nil)
	book("Batman: Dark Victory", "import", "organized_source", "g-ambiguous", nil)
	l.chainRoot = book("Batman: The Killing Joke", "import", "organized_source", "g-chain", at(aaAdded2023))
	l.chainMid = book("Batman: The Killing Joke", "library", "organized_source", "g-chain", nil)
	l.datedRoot = book("Batman: The Dark Knight Returns", "import", "organized_source", "g-datedmid", nil)
	l.datedMid = book("Batman: The Dark Knight Returns", "library", "organized_source", "g-datedmid", at(aaAdded2023))
	book("Batman: Arkham Asylum", "import", "organized_source", "g-inplace", nil)
	notEarlierSrc := book("Batman: Knightfall", "import", "organized_source", "g-late", at(time.Now().Add(240*time.Hour)))
	bsgSeries, err := st.CreateSeries("Battlestar Galactica", nil)
	require.NoError(t, err)
	bsgSrc := book("Batman: The Cult", "import", "organized_source", "g-bsg", nil)
	dwSeries, err := st.CreateSeries("Doctor Who", nil)
	require.NoError(t, err)
	dwSrc := book("Batman: A Death in the Family", "import", "organized_source", "g-dw",
		func(b *database.Book) { b.SeriesID = &dwSeries.ID })
	datedSrc := book("Batman: Gothic", "import", "organized_source", "g-dated", nil)
	trashedSrc := book("Batman: Venom", "import", "organized_source", "g-trash", nil)

	// The copies, all created after every source.
	l.journalCopy = book("Batman: Year One", "library", "organized", "g-journal", nil)
	journal(l.journalCopy, l.journalSrc)
	l.pathCopy = book("Batman: The Long Halloween", "library", "organized", "g-path", nil)
	organizedFrom(l.pathCopy, l.pathSrc)
	l.groupCopy = book("Batman: Hush", "library", "organized", "g-group", nil)
	l.ambiguousCopy = book("Batman: Dark Victory", "library", "organized", "g-ambiguous", nil)
	organizedFrom(l.chainMid, l.chainRoot)
	l.chainCopy = book("Batman: The Killing Joke", "library", "organized", "g-chain", nil)
	journal(l.chainCopy, l.chainMid)
	// Organized in place: created under import/, then moved into the library
	// by ReOrganizeInPlace, which records no path change.
	organizedFrom(l.datedMid, l.datedRoot)
	l.datedCopy2 = book("Batman: The Dark Knight Returns", "library", "organized", "g-datedmid", nil)
	journal(l.datedCopy2, l.datedMid)
	l.inPlace = book("Batman: Arkham Asylum", "import", "organized", "g-inplace",
		func(b *database.Book) { b.FilePath = "/srv/library/arkham.m4b" })
	// One source, two copies with no record of which one it made.
	book("Batman: Earth One", "import", "organized_source", "g-rival", nil)
	l.rivalA = book("Batman: Earth One", "library", "organized", "g-rival", nil)
	l.rivalB = book("Batman: Earth One", "library", "organized", "g-rival", nil)
	l.notEarlierCopy = book("Batman: Knightfall", "library", "organized", "g-late", nil)
	journal(l.notEarlierCopy, notEarlierSrc)
	l.bsgCopy = book("Batman: The Cult", "library", "organized", "g-bsg",
		func(b *database.Book) { b.SeriesID = &bsgSeries.ID })
	journal(l.bsgCopy, bsgSrc)
	l.dwCopy = book("Batman: A Death in the Family", "library", "organized", "g-dw", nil)
	journal(l.dwCopy, dwSrc)
	l.datedCopy = book("Batman: Gothic", "library", "organized", "g-dated", at(aaAdded2024))
	journal(l.datedCopy, datedSrc)
	l.trashedCopy = book("Batman: Venom", "library", "organized", "g-trash",
		func(b *database.Book) { yes := true; b.MarkedForDeletion = &yes })
	journal(l.trashedCopy, trashedSrc)
	return l
}

func (l *aaLibrary) plan(t *testing.T, f *addedAtBackfillFixer) (*repairs.PlanResult, map[string]repairs.Row) {
	t.Helper()
	series, err := l.st.GetAllSeries()
	require.NoError(t, err)
	res, err := repairs.RunPlan(context.Background(), f, nil,
		repairs.PlanDeps{Guard: l.st, Series: repairs.SeriesNamesFrom(series)}, &fakeReporter{})
	require.NoError(t, err)
	byID := map[string]repairs.Row{}
	for _, r := range res.Rows {
		byID[r.RowID] = r
	}
	return res, byID
}

func (l *aaLibrary) createdAt(t *testing.T, id string) time.Time {
	t.Helper()
	b, err := l.st.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b.CreatedAt)
	return b.CreatedAt.UTC()
}

// The plan is the preview: each copy is matched to its source by the
// strongest link available, a copy of a copy is followed to its root, and
// everything that cannot be dated safely is held with a reason.
func TestAddedAtBackfill_Classification(t *testing.T) {
	l := newAALibrary(t)
	f := newAddedAtBackfillFixer(&Plugin{deps: fakeDeps{store: l.st}})
	_, rows := l.plan(t, f)

	applicable := map[string]time.Time{
		l.journalCopy: aaAdded2024,
		l.pathCopy:    l.createdAt(t, l.pathSrc), // a source with no AddedAt: its CreatedAt
		l.groupCopy:   l.createdAt(t, l.groupSrc),
		l.chainCopy:   aaAdded2023, // the ROOT's date, not the intermediate copy's
		l.datedCopy2:  aaAdded2023, // the dated intermediate's date, not its newer root's
	}
	for id, want := range applicable {
		r, ok := rows[id]
		require.True(t, ok, "%s is a row", id)
		assert.Empty(t, r.Skipped, "%s: %s", id, r.SkipReason)
		assert.Equal(t, aaClassCopy, r.Class)
		assert.Equal(t, want.Format(time.RFC3339), r.Proposed["added_at"], "%s", id)
	}
	assert.Equal(t, repairs.RiskLow, rows[l.journalCopy].Risk)
	assert.Equal(t, repairs.RiskReview, rows[l.groupCopy].Risk, "the group fallback is the weak link")
	assert.Equal(t, []string{aaFlagGroupFallback}, rows[l.groupCopy].Flags)
	assert.Equal(t, []string{l.chainCopy, l.chainMid, l.chainRoot}, rows[l.chainCopy].BookIDs,
		"every book of the chain is guarded")
	assert.Equal(t, []string{l.datedCopy2, l.datedMid}, rows[l.datedCopy2].BookIDs,
		"the walk stops at the first row that carries a date added")

	assert.Equal(t, aaSkipAmbiguous, rows[l.ambiguousCopy].Skipped, "two possible sources: never guess")
	assert.Equal(t, aaSkipAmbiguous, rows[l.rivalA].Skipped, "one source, two unrecorded copies: never guess")
	assert.Equal(t, aaSkipAmbiguous, rows[l.rivalB].Skipped, "one source, two unrecorded copies: never guess")
	assert.Equal(t, aaSkipNotEarlier, rows[l.notEarlierCopy].Skipped, "never make a book look newer")
	assert.Equal(t, aaSkipManualBSG, rows[l.bsgCopy].Skipped, "Battlestar Galactica is left to the owner")
	assert.Equal(t, repairs.SkipOwnerManual, rows[l.dwCopy].Skipped, "a Doctor Who source holds the copy (framework guard)")

	for _, id := range []string{l.inPlace, l.datedCopy, l.trashedCopy} {
		r, listed := rows[id]
		assert.False(t, listed, "%s is not a row (organized in place, already dated, or retired): %+v", id, r)
	}
}

// Apply writes only AddedAt, journals it, leaves created_at and the
// writeback/iTunes markers alone, and is undone by "undo last apply".
func TestAddedAtBackfill_ApplyWritesOnlyAddedAtAndIsUndoable(t *testing.T) {
	l := newAALibrary(t)
	f := newAddedAtBackfillFixer(&Plugin{deps: fakeDeps{store: l.st}})
	res, _ := l.plan(t, f)

	before, err := l.st.GetBookByID(l.journalCopy)
	require.NoError(t, err)
	const opID = "op-aa"
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, opID)
	out, err := repairs.RunApply(context.Background(), f, res, "plan-1",
		[]string{l.journalCopy, l.chainCopy, l.ambiguousCopy}, false,
		repairs.ApplyDeps{Guard: l.st, Writer: w, OpID: opID}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 2, out.Applied, "%v", out.ByOutcome)
	assert.Equal(t, 1, out.ByOutcome[repairs.OutcomeNotApplicable], "the held row is never written")

	got, err := l.st.GetBookByID(l.journalCopy)
	require.NoError(t, err)
	require.NotNil(t, got.AddedAt)
	assert.True(t, got.AddedAt.Equal(aaAdded2024), "AddedAt = %v", got.AddedAt)
	assert.True(t, got.CreatedAt.Equal(*before.CreatedAt), "created_at is the row's and stays")
	assert.True(t, got.EffectiveAddedAt().Equal(aaAdded2024))
	assert.Equal(t, before.MetadataUpdatedAt, got.MetadataUpdatedAt, "not a user-visible metadata change")
	assert.Equal(t, before.LastWrittenAt, got.LastWrittenAt)
	assert.Equal(t, before.ITunesSyncStatus, got.ITunesSyncStatus, "no iTunes dirtiness")
	assert.Equal(t, before.Title, got.Title)
	chain, err := l.st.GetBookByID(l.chainCopy)
	require.NoError(t, err)
	require.NotNil(t, chain.AddedAt)
	assert.True(t, chain.AddedAt.Equal(aaAdded2023))
	held, err := l.st.GetBookByID(l.ambiguousCopy)
	require.NoError(t, err)
	assert.Nil(t, held.AddedAt, "a held copy is not written")
	mid, err := l.st.GetBookByID(l.chainMid)
	require.NoError(t, err)
	assert.Nil(t, mid.AddedAt, "only the copy is written, never its sources")

	changes, err := l.st.GetOperationChanges(opID)
	require.NoError(t, err)
	journaled := map[string]string{}
	for _, c := range changes {
		if c.ChangeType == "metadata_update" && c.FieldName == addedAtField {
			journaled[c.BookID] = c.OldValue
		}
	}
	assert.Equal(t, map[string]string{l.journalCopy: "", l.chainCopy: ""}, journaled,
		"one journal row per written copy, restoring 'no value'")

	_, err = metafetch.NewService(l.st).UndoLastApply(l.journalCopy)
	require.NoError(t, err)
	undone, err := l.st.GetBookByID(l.journalCopy)
	require.NoError(t, err)
	assert.Nil(t, undone.AddedAt, "undo clears the date again")
	assert.True(t, undone.EffectiveAddedAt().Equal(*before.CreatedAt), "and the copy falls back to its created_at")
}

// A copy dated after the plan is refused as changed_since_plan and never
// overwritten; a dry run writes nothing.
func TestAddedAtBackfill_ChangedSincePlanAndDryRun(t *testing.T) {
	l := newAALibrary(t)
	f := newAddedAtBackfillFixer(&Plugin{deps: fakeDeps{store: l.st}})
	res, _ := l.plan(t, f)

	dry, err := repairs.RunApply(context.Background(), f, res, "plan-1", []string{l.pathCopy}, true,
		repairs.ApplyDeps{Guard: l.st}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, 1, dry.ByOutcome[repairs.OutcomeWouldApply])
	b, err := l.st.GetBookByID(l.pathCopy)
	require.NoError(t, err)
	assert.Nil(t, b.AddedAt, "a dry run writes nothing")

	mine := aaAdded2023
	_, err = l.st.ModifyBook(l.pathCopy, func(b *database.Book) error { b.AddedAt = &mine; return nil })
	require.NoError(t, err)
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-aa-csp")
	out, err := repairs.RunApply(context.Background(), f, res, "plan-1", []string{l.pathCopy}, false,
		repairs.ApplyDeps{Guard: l.st, Writer: w, OpID: "op-aa-csp"}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, 0, out.Applied)
	assert.Equal(t, 1, out.ByOutcome[repairs.OutcomeChangedSincePlan], "%v", out.ByOutcome)
	b, err = l.st.GetBookByID(l.pathCopy)
	require.NoError(t, err)
	assert.True(t, b.AddedAt.Equal(aaAdded2023), "the date set since the plan is kept")
}

// Apply itself is a compare-and-set on "still unset", whatever was re-planned.
func TestAddedAtBackfill_ApplyCompareAndSet(t *testing.T) {
	l := newAALibrary(t)
	f := newAddedAtBackfillFixer(&Plugin{deps: fakeDeps{store: l.st}})
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-aa-cas")
	err := f.Apply(context.Background(), w, repairs.Row{RowID: l.datedCopy,
		Detail: &aaDecision{bookID: l.datedCopy, to: aaAdded2023}})
	require.True(t, errors.Is(err, repairs.ErrChangedSincePlan), "err = %v", err)
	b, err := l.st.GetBookByID(l.datedCopy)
	require.NoError(t, err)
	assert.True(t, b.AddedAt.Equal(aaAdded2024), "the existing date is not replaced")
}

// file: internal/plugins/maintenance/import_state_fixer_test.go
// version: 1.0.0
// guid: 2e9b4c71-6d03-4a58-9f1e-c5a780b3d924
// last-edited: 2026-12-02

package maintenance

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// isLibrary is a small library of Batman books covering every verdict of the
// import-state backfill. The one marker word the fixer matches on, in the
// series name and the path of two of them, is the only non-Batman text.
type isLibrary struct {
	st *database.PebbleStore
	// nilState / emptyState / explicitPrimary: no state, primary: applicable.
	// notPrimary: no state, an alternate version. trashed: no state, retired.
	// organized / imported: already have a state, not rows.
	// bsgSeries / bsgPath: no state, held by the fixer's own Battlestar rule.
	// doctorWho: no state, held by the framework's franchise guard.
	nilState, emptyState, explicitPrimary, notPrimary, trashed string
	organized, imported, bsgSeries, bsgPath, doctorWho         string
}

func newISLibrary(t *testing.T) *isLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	l := &isLibrary{st: st}
	n := 0
	book := func(title, dir string, mod func(*database.Book)) string {
		n++
		created, err := st.CreateBook(&database.Book{Title: title, FilePath: "/srv/library/" + dir + "/is" + string(rune('a'+n)) + ".m4b", Format: "m4b"})
		require.NoError(t, err)
		if mod != nil {
			// Through the store's own write, after create, so what is read
			// back is what the test means (CreateBook may default fields).
			_, err = st.ModifyBook(created.ID, func(cur *database.Book) error { mod(cur); return nil })
			require.NoError(t, err)
		}
		return created.ID
	}
	str := func(s string) *string { return &s }
	yes, no := true, false

	l.nilState = book("Batman: Year One", "a", nil)
	l.emptyState = book("Batman: The Long Halloween", "b", func(b *database.Book) { b.LibraryState = str("") })
	l.explicitPrimary = book("Batman: Hush", "c", func(b *database.Book) { b.IsPrimaryVersion = &yes })
	l.notPrimary = book("Batman: The Killing Joke", "d", func(b *database.Book) { b.IsPrimaryVersion = &no })
	l.trashed = book("Batman: Knightfall", "e", func(b *database.Book) { b.MarkedForDeletion = &yes })
	l.organized = book("Batman: Arkham Asylum", "f", func(b *database.Book) { b.LibraryState = str("organized") })
	l.imported = book("Batman: Dark Victory", "g", func(b *database.Book) { b.LibraryState = str("imported") })
	series, err := st.CreateSeries("Battlestar Galactica", nil)
	require.NoError(t, err)
	l.bsgSeries = book("Batman: The Cult", "h", func(b *database.Book) { b.SeriesID = &series.ID })
	l.bsgPath = book("Batman: Ego", "battlestar galactica", nil)
	// Held by series name, not by title: the title is a fixture, the series is
	// what the framework's franchise guard reads here.
	dwSeries, err := st.CreateSeries("Doctor Who", nil)
	require.NoError(t, err)
	l.doctorWho = book("Batman: Gotham by Gaslight", "i", func(b *database.Book) { b.SeriesID = &dwSeries.ID })
	return l
}

func (l *isLibrary) plan(t *testing.T, f *importStateFixer) (*repairs.PlanResult, map[string]repairs.Row) {
	t.Helper()
	res, err := repairs.RunPlan(context.Background(), f, nil,
		repairs.PlanDeps{Guard: l.st, Series: l.seriesNames(t)}, &fakeReporter{})
	require.NoError(t, err)
	byID := map[string]repairs.Row{}
	for _, r := range res.Rows {
		byID[r.RowID] = r
	}
	return res, byID
}

// seriesNames is the framework guard's series reader, built the way the
// production plan builds it: a book is held as Doctor Who by its series name,
// not by anything in its title.
func (l *isLibrary) seriesNames(t *testing.T) repairs.SeriesNamer {
	t.Helper()
	series, err := l.st.GetAllSeries()
	require.NoError(t, err)
	return repairs.SeriesNamesFrom(series)
}

func (l *isLibrary) state(t *testing.T, id string) *string {
	t.Helper()
	b, err := l.st.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b)
	return b.LibraryState
}

// The plan is the dry run: only live, primary books with no state are
// applicable; every other book with no state is listed held with its reason,
// and a book that already has a state is not a row at all.
func TestImportStateFixer_Classification(t *testing.T) {
	l := newISLibrary(t)
	f := newImportStateFixer(&Plugin{deps: fakeDeps{store: l.st}})
	_, rows := l.plan(t, f)

	for _, id := range []string{l.nilState, l.emptyState, l.explicitPrimary} {
		r, ok := rows[id]
		require.True(t, ok, "%s is a row", id)
		assert.Empty(t, r.Skipped, "%s: %s", id, r.SkipReason)
		assert.Equal(t, isClassStateless, r.Class)
		assert.Equal(t, "imported", r.Proposed[importStateField])
	}
	assert.Equal(t, isSkipNotPrimary, rows[l.notPrimary].Skipped, "a non-primary book is never written")
	// GetAllBooksCore does not return a trashed book, so the plan never lists
	// one; a re-plan (which reads the row by id) holds it.
	_, listed := rows[l.trashed]
	assert.False(t, listed, "a trashed book is not in the plan")
	replanned, err := f.Replan(context.Background(), nil, repairs.Row{RowID: l.trashed}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, isSkipRetired, replanned.Skipped)
	assert.Equal(t, isSkipBSG, rows[l.bsgSeries].Skipped, "held by series name")
	assert.Equal(t, isSkipBSG, rows[l.bsgPath].Skipped, "held by path")
	assert.Equal(t, repairs.SkipOwnerManual, rows[l.doctorWho].Skipped, "held by the framework's franchise guard")
	for _, id := range []string{l.organized, l.imported} {
		_, has := rows[id]
		assert.False(t, has, "%s already has a state and is not a row", id)
	}
	for id, r := range rows {
		// A row the framework guard holds keeps the fixer's proposal; the
		// fixer's own holds drop it.
		if r.Skipped != "" && r.Skipped != repairs.SkipOwnerManual {
			assert.Nil(t, r.Proposed, "%s: a held row proposes nothing", id)
		}
	}
}

// Apply writes only library_state, only on the rows it was handed, journals it
// and is undoable; a held row handed to it is refused and stays as it was.
func TestImportStateFixer_ApplyWritesOnlyTheStateAndIsUndoable(t *testing.T) {
	l := newISLibrary(t)
	f := newImportStateFixer(&Plugin{deps: fakeDeps{store: l.st}})
	res, _ := l.plan(t, f)

	const opID = "op-is"
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, opID)
	before, err := l.st.GetBookByID(l.nilState)
	require.NoError(t, err)
	out, err := repairs.RunApply(context.Background(), f, res, "plan-1",
		[]string{l.nilState, l.emptyState, l.notPrimary, l.bsgSeries, l.doctorWho}, false,
		repairs.ApplyDeps{Guard: l.st, Series: l.seriesNames(t), Writer: w, OpID: opID}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 2, out.Applied, "%v", out.ByOutcome)

	for _, id := range []string{l.nilState, l.emptyState} {
		got := l.state(t, id)
		require.NotNil(t, got, id)
		assert.Equal(t, "imported", *got)
	}
	for _, id := range []string{l.notPrimary, l.bsgSeries, l.doctorWho, l.explicitPrimary, l.trashed} {
		assert.Nil(t, l.state(t, id), "%s was not written", id)
	}
	after, err := l.st.GetBookByID(l.nilState)
	require.NoError(t, err)
	assert.Equal(t, before.Title, after.Title, "only the state changes")
	assert.Equal(t, before.FilePath, after.FilePath)
	// "imported" is not "organized": the ABS listing still does not show it.
	assert.False(t, database.ABSLibraryFilter().Matches(after))

	changes, err := l.st.GetOperationChanges(opID)
	require.NoError(t, err)
	journal := map[string]string{}
	for _, c := range changes {
		if c.ChangeType == "metadata_update" && c.FieldName == importStateField {
			journal[c.BookID] = c.OldValue + "->" + c.NewValue
		}
	}
	assert.Equal(t, map[string]string{l.nilState: "->imported", l.emptyState: "->imported"}, journal)

	// "Undo last apply" puts back no state (a pointer to "" or nil, which the
	// fixer reads the same).
	_, err = metafetch.NewService(l.st).UndoLastApply(l.nilState)
	require.NoError(t, err)
	undone := l.state(t, l.nilState)
	assert.True(t, undone == nil || *undone == "", "restored to no state, got %v", undone)
	// ... and a re-plan lists it again, which is why the predicate treats ""
	// as no state.
	_, rows := l.plan(t, f)
	assert.Empty(t, rows[l.nilState].Skipped, "an undone book is applicable again")
}

// A state written after the plan (a scan stamped it, the owner organized it) is
// refused as changed_since_plan and not overwritten; a dry run writes nothing.
func TestImportStateFixer_ChangedSincePlanAndDryRun(t *testing.T) {
	l := newISLibrary(t)
	f := newImportStateFixer(&Plugin{deps: fakeDeps{store: l.st}})
	res, _ := l.plan(t, f)

	dry, err := repairs.RunApply(context.Background(), f, res, "plan-1", []string{l.nilState}, true,
		repairs.ApplyDeps{Guard: l.st}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, 1, dry.ByOutcome[repairs.OutcomeWouldApply])
	assert.Nil(t, l.state(t, l.nilState), "a dry run writes nothing")

	organized := "organized"
	_, err = l.st.ModifyBook(l.nilState, func(b *database.Book) error { b.LibraryState = &organized; return nil })
	require.NoError(t, err)
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-is-csp")
	out, err := repairs.RunApply(context.Background(), f, res, "plan-1", []string{l.nilState}, false,
		repairs.ApplyDeps{Guard: l.st, Writer: w, OpID: "op-is-csp"}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, 0, out.Applied)
	assert.Equal(t, 1, out.ByOutcome[repairs.OutcomeChangedSincePlan], "%v", out.ByOutcome)
	got := l.state(t, l.nilState)
	require.NotNil(t, got)
	assert.Equal(t, "organized", *got, "a state set since the plan is never overwritten")
	changes, err := l.st.GetOperationChanges("op-is-csp")
	require.NoError(t, err)
	assert.Empty(t, changes, "nothing is journaled for a write that was not made")
}

// Apply is a compare-and-set whatever the engine re-planned: under the write
// lock it refuses a book that has a state, was retired, or is not primary.
func TestImportStateFixer_ApplyCompareAndSet(t *testing.T) {
	l := newISLibrary(t)
	f := newImportStateFixer(&Plugin{deps: fakeDeps{store: l.st}})
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-is-cas")
	for name, id := range map[string]string{
		"has a state": l.organized, "retired": l.trashed, "not primary": l.notPrimary, "Battlestar path": l.bsgPath,
	} {
		err := f.Apply(context.Background(), w, repairs.Row{RowID: id, Detail: &isDecision{bookID: id}})
		require.True(t, errors.Is(err, repairs.ErrChangedSincePlan), "%s: err = %v", name, err)
	}
	assert.Nil(t, l.state(t, l.trashed))
	organized := l.state(t, l.organized)
	require.NotNil(t, organized)
	assert.Equal(t, "organized", *organized)
}

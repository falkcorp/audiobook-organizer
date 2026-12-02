// file: internal/plugins/maintenance/auto_filled_status_fixer_test.go
// version: 1.0.0
// guid: f7a2095c-1a71-454e-b5e0-6cf06658889e
// last-edited: 2026-11-29

package maintenance

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/franchise"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// afLibrary is a small library of Batman books covering every verdict of the
// auto-filled status backfill.
type afLibrary struct {
	st *database.PebbleStore
	// plain: filled by a fetch, no status, no cached candidate: applicable.
	// pending: the same with the "pending" status: applicable.
	// gated: filled, but the cache holds a candidate from the same provider.
	// reset: filled, and its review status was changed then reset.
	// ruled: filled, status matched. never: no fetch ever filled it.
	// trashed: filled but retired.
	plain, pending, gated, reset, ruled, never, trashed string
}

func newAFLibrary(t *testing.T) *afLibrary {
	t.Helper()
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	l := &afLibrary{st: st}
	n := 0
	book := func(title string) string {
		n++
		b, err := st.CreateBook(&database.Book{Title: title, FilePath: "/srv/library/af" + string(rune('a'+n)) + ".m4b", Format: "m4b"})
		require.NoError(t, err)
		return b.ID
	}
	fetched := func(id, field, source string) {
		require.NoError(t, st.RecordMetadataChange(&database.MetadataChangeRecord{BookID: id, Field: field,
			ChangeType: "fetched", Source: source, ChangedAt: time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC), BatchID: "b-" + id}))
	}
	l.plain = book("Batman: Year One")
	fetched(l.plain, "description", "Audible")
	fetched(l.plain, "narrator", "Audible")
	l.pending = book("Batman: The Long Halloween")
	fetched(l.pending, "publisher", "Open Library")
	l.gated = book("Batman: Hush")
	fetched(l.gated, "description", "Audible")
	cand, err := json.Marshal(map[string]any{"title": "Batman: Hush", "source": "Audible"})
	require.NoError(t, err)
	require.NoError(t, st.PutMetadataCache(&database.MetadataCandidateCache{BookID: l.gated, SourceHash: "h",
		FetchedAt: time.Now(), Candidates: []json.RawMessage{cand}}))
	l.reset = book("Batman: The Killing Joke")
	fetched(l.reset, "description", "Audible")
	require.NoError(t, st.RecordMetadataChange(&database.MetadataChangeRecord{BookID: l.reset, Field: afStatusField,
		ChangeType: "undo", Source: "manual", ChangedAt: time.Now()}))
	l.ruled = book("Batman: Arkham Asylum")
	fetched(l.ruled, "description", "Audible")
	l.never = book("Batman: Dark Victory")
	l.trashed = book("Batman: Knightfall")
	fetched(l.trashed, "description", "Audible")

	set := func(id, status string) {
		s := status
		_, err := st.ModifyBook(id, func(b *database.Book) error { b.MetadataReviewStatus = &s; return nil })
		require.NoError(t, err)
	}
	set(l.pending, "pending")
	set(l.ruled, "matched")
	yes := true
	_, err = st.ModifyBook(l.trashed, func(b *database.Book) error { b.MarkedForDeletion = &yes; return nil })
	require.NoError(t, err)
	return l
}

func (l *afLibrary) plan(t *testing.T, f *autoFilledStatusFixer) (*repairs.PlanResult, map[string]repairs.Row) {
	t.Helper()
	res, err := repairs.RunPlan(context.Background(), f, nil, repairs.PlanDeps{Guard: l.st}, &fakeReporter{})
	require.NoError(t, err)
	byID := map[string]repairs.Row{}
	for _, r := range res.Rows {
		byID[r.RowID] = r
	}
	return res, byID
}

// The plan is the dry run: only plain fetch fills are applicable; the rest of
// the books a fetch touched are held with a reason, and books no fetch filled
// are not rows at all.
func TestAutoFilledStatusFixer_Classification(t *testing.T) {
	l := newAFLibrary(t)
	f := newAutoFilledStatusFixer(&Plugin{deps: fakeDeps{store: l.st}})
	_, rows := l.plan(t, f)

	for _, id := range []string{l.plain, l.pending} {
		r, ok := rows[id]
		require.True(t, ok, "%s is a row", id)
		assert.Empty(t, r.Skipped, "%s: %s", id, r.SkipReason)
		assert.Equal(t, afClassPlainFetch, r.Class)
		assert.Equal(t, database.MetadataReviewAutoFilled, r.Proposed["status"])
	}
	assert.Equal(t, "Audible", rows[l.plain].Current["providers"])
	assert.Equal(t, "narrator,description", rows[l.plain].Current["filled_fields"])
	assert.Equal(t, "pending", rows[l.pending].Current["status"])

	assert.Equal(t, afSkipPossiblyGA, rows[l.gated].Skipped, "a cached candidate from the filling provider holds the row")
	assert.Equal(t, afSkipStatusLog, rows[l.reset].Skipped, "a status that was reset is not relabelled")
	for _, id := range []string{l.ruled, l.never, l.trashed} {
		_, listed := rows[id]
		assert.False(t, listed, "%s is not a row (ruled, never filled, or retired)", id)
	}
}

// Apply writes only the status, journals it, and leaves the held and unplanned
// books alone; the op revert and "undo last apply" both put nil back.
func TestAutoFilledStatusFixer_ApplyWritesOnlyTheStatusAndIsUndoable(t *testing.T) {
	l := newAFLibrary(t)
	f := newAutoFilledStatusFixer(&Plugin{deps: fakeDeps{store: l.st}})
	res, _ := l.plan(t, f)

	const opID = "op-af"
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, opID)
	before, err := l.st.GetBookByID(l.plain)
	require.NoError(t, err)
	out, err := repairs.RunApply(context.Background(), f, res, "plan-1", []string{l.plain, l.pending, l.gated}, false,
		repairs.ApplyDeps{Guard: l.st, Writer: w, OpID: opID}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 2, out.Applied, "%v", out.ByOutcome)
	assert.Equal(t, 1, out.ByOutcome[repairs.OutcomeNotApplicable], "the held row is never written")

	got, err := l.st.GetBookByID(l.plain)
	require.NoError(t, err)
	require.NotNil(t, got.MetadataReviewStatus)
	assert.Equal(t, database.MetadataReviewAutoFilled, *got.MetadataReviewStatus)
	assert.Equal(t, before.Title, got.Title, "only the status changes")
	held, err := l.st.GetBookByID(l.gated)
	require.NoError(t, err)
	assert.Nil(t, held.MetadataReviewStatus, "a held book is not written")

	changes, err := l.st.GetOperationChanges(opID)
	require.NoError(t, err)
	journal := map[string]string{}
	for _, c := range changes {
		if c.ChangeType == "metadata_update" && c.FieldName == afStatusField {
			journal[c.BookID] = c.OldValue + "->" + c.NewValue
		}
	}
	assert.Equal(t, map[string]string{
		l.plain:   "->auto_filled",
		l.pending: "pending->auto_filled",
	}, journal)

	// Undo last apply restores the earlier status: none for the first book,
	// "pending" for the second.
	svc := metafetch.NewService(l.st)
	_, err = svc.UndoLastApply(l.plain)
	require.NoError(t, err)
	undone, err := l.st.GetBookByID(l.plain)
	require.NoError(t, err)
	// The undo engine empties a *string to a pointer to "" (RestoreRenderedBookField
	// says why), which says nothing exactly as nil does (MetadataRuledNothing).
	require.NotNil(t, undone.MetadataReviewStatus)
	assert.Empty(t, *undone.MetadataReviewStatus, "restored to no status")
	assert.True(t, database.MetadataRuledNothing(undone.MetadataReviewStatus))
	_, err = svc.UndoLastApply(l.pending)
	require.NoError(t, err)
	undone, err = l.st.GetBookByID(l.pending)
	require.NoError(t, err)
	require.NotNil(t, undone.MetadataReviewStatus)
	assert.Equal(t, "pending", *undone.MetadataReviewStatus)
}

// A status written after the plan (the owner applied, or a fetch recorded
// auto_filled itself) is refused as changed_since_plan, not overwritten, and
// nothing is journaled for the write that was not made. A dry run writes
// nothing.
func TestAutoFilledStatusFixer_ChangedSincePlanAndDryRun(t *testing.T) {
	l := newAFLibrary(t)
	f := newAutoFilledStatusFixer(&Plugin{deps: fakeDeps{store: l.st}})
	res, _ := l.plan(t, f)

	dry, err := repairs.RunApply(context.Background(), f, res, "plan-1", []string{l.plain}, true,
		repairs.ApplyDeps{Guard: l.st}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, 1, dry.ByOutcome[repairs.OutcomeWouldApply])
	b, err := l.st.GetBookByID(l.plain)
	require.NoError(t, err)
	assert.Nil(t, b.MetadataReviewStatus, "a dry run writes nothing")

	matched := "matched"
	_, err = l.st.ModifyBook(l.plain, func(b *database.Book) error { b.MetadataReviewStatus = &matched; return nil })
	require.NoError(t, err)
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-af-csp")
	out, err := repairs.RunApply(context.Background(), f, res, "plan-1", []string{l.plain}, false,
		repairs.ApplyDeps{Guard: l.st, Writer: w, OpID: "op-af-csp"}, &fakeReporter{})
	require.NoError(t, err)
	assert.Equal(t, 0, out.Applied)
	assert.Equal(t, 1, out.ByOutcome[repairs.OutcomeChangedSincePlan], "%v", out.ByOutcome)
	b, err = l.st.GetBookByID(l.plain)
	require.NoError(t, err)
	require.NotNil(t, b.MetadataReviewStatus)
	assert.Equal(t, "matched", *b.MetadataReviewStatus)
	changes, err := l.st.GetOperationChanges("op-af-csp")
	require.NoError(t, err)
	assert.Empty(t, changes)
}

// Apply is a compare-and-set on the status the plan read, whatever the engine
// re-planned: a status that says something now is never replaced.
func TestAutoFilledStatusFixer_ApplyCompareAndSet(t *testing.T) {
	l := newAFLibrary(t)
	f := newAutoFilledStatusFixer(&Plugin{deps: fakeDeps{store: l.st}})
	w := repairs.NewWriter(l.st, l.st, f.ID(), "bulk_update", "repairs-").WithJournal(l.st, l.st, "op-af-cas")
	err := f.Apply(context.Background(), w, repairs.Row{RowID: l.ruled,
		Detail: &afDecision{bookID: l.ruled, from: ""}})
	require.True(t, errors.Is(err, repairs.ErrChangedSincePlan), "err = %v", err)
	err = f.Apply(context.Background(), w, repairs.Row{RowID: l.pending,
		Detail: &afDecision{bookID: l.pending, from: ""}})
	require.True(t, errors.Is(err, repairs.ErrChangedSincePlan), "the planned status was pending, err = %v", err)
}

// A book of an owner-manual Library franchise (named by words alone) is
// skipped and counted by the auto-filled status backfill, whether its title,
// its series or its path names it, exactly as a Doctor Who book is. The list is
// injected with Batman stand-ins.
func TestAutoFilledStatusFixer_LibraryFranchiseIsSkippedAndCounted(t *testing.T) {
	t.Cleanup(franchise.ReplaceLibraries([]franchise.Library{
		{Franchise: "gotham-knights", Terms: []string{"Court of Owls"}},
	}))
	st, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = st.Close() })
	ser, err := st.CreateSeries("The Court of Owls Saga", nil)
	require.NoError(t, err)
	mk := func(title, path string, seriesID *int) string {
		b, err := st.CreateBook(&database.Book{Title: title, FilePath: path, Format: "m4b", SeriesID: seriesID})
		require.NoError(t, err)
		require.NoError(t, st.RecordMetadataChange(&database.MetadataChangeRecord{BookID: b.ID, Field: "description",
			ChangeType: "fetched", Source: "Audible", ChangedAt: time.Date(2026, 11, 1, 9, 0, 0, 0, time.UTC), BatchID: "b-" + b.ID}))
		return b.ID
	}
	byTitle := mk("Batman: Court of Owls", "/srv/library/cw-a.m4b", nil)
	bySeries := mk("Batman: Year One", "/srv/library/cw-b.m4b", &ser.ID)
	byPath := mk("Batman: Hush", "/srv/library/Court of Owls/cw-c.m4b", nil)
	plain := mk("Batman: The Long Halloween", "/srv/library/cw-d.m4b", nil)

	f := newAutoFilledStatusFixer(&Plugin{deps: fakeDeps{store: st}})
	res, err := repairs.RunPlan(context.Background(), f, nil, repairs.PlanDeps{Guard: st,
		Series: repairs.SeriesNamesFrom([]database.Series{*ser})}, &fakeReporter{})
	require.NoError(t, err)
	rows := map[string]repairs.Row{}
	for _, r := range res.Rows {
		rows[r.RowID] = r
	}
	for _, id := range []string{byTitle, bySeries, byPath} {
		assert.Equal(t, repairs.SkipOwnerManual, rows[id].Skipped, "%s: %s", id, rows[id].SkipReason)
	}
	assert.Empty(t, rows[plain].Skipped, rows[plain].SkipReason)
	assert.Equal(t, 3, res.SkippedByKind[repairs.SkipOwnerManual])
	assert.Equal(t, 1, res.Applicable)
}

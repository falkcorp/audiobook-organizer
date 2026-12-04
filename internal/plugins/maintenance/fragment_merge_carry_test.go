// file: internal/plugins/maintenance/fragment_merge_carry_test.go
// version: 1.0.0
// guid: 91b6d0e3-2c7a-4a58-8f14-5e3a7d9c0b27
// last-edited: 2026-12-03

package maintenance

import (
	"context"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// Batman stand-ins only: chapters of one audiobook stored one book per file.
var carryStems = []string{"001 - Crime Alley", "002 - The Bat Signal", "003 - Gotham Gazette", "004 - Wayne Manor",
	"005 - Arkham Intake", "006 - The Joker Laughs", "007 - Rooftop Chase", "008 - Dawn Over Gotham"}

const carryDir = "lib/The Long Halloween"

var (
	carryEarly = time.Date(2023, 3, 1, 9, 0, 0, 0, time.UTC)
	carryLate  = time.Date(2024, 8, 9, 9, 0, 0, 0, time.UTC)
)

func carryStr(s string) *string { return &s }

// carrySet seeds the numbered set and returns the planned row, the survivor
// and the other members in chapter order.
func carrySet(t *testing.T, f *fragFixture) (rowID, survivor string, others []string) {
	t.Helper()
	ids := f.numberedSeed(t, carryDir, carryStems, 300, nil)
	res := f.plan(t, "op-plan")
	r := findRow(t, res, noParentRowID(f.path(carryDir), fragNumberedKey))
	require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
	survivor = r.Proposed["survivor"]
	for _, id := range ids {
		if id != survivor {
			others = append(others, id)
		}
	}
	require.Len(t, others, len(carryStems)-1)
	return r.RowID, survivor, others
}

func carryModify(t *testing.T, f *fragFixture, id string, fn func(b *database.Book)) {
	t.Helper()
	_, err := f.s.ModifyBook(id, func(b *database.Book) error { fn(b); return nil })
	require.NoError(t, err)
}

func carryBook(t *testing.T, f *fragFixture, id string) *database.Book {
	t.Helper()
	b, err := f.s.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b)
	return b
}

// The merge carries what only a retired sibling had onto the survivor, and the
// operation revert puts the survivor's original fields back.
func TestFragmentMergeCarry_ApplyCarriesAndRevertRestores(t *testing.T) {
	f := newFragFixture(t)
	rowID, survivor, others := carrySet(t, f)

	// The second-to-last chapter was added long before the survivor, and it
	// is the one that has a narrator; the first sibling with a cover is the
	// fourth chapter.
	carryModify(t, f, others[5], func(b *database.Book) { b.AddedAt = &carryEarly })
	carryModify(t, f, others[2], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
	carryModify(t, f, others[3], func(b *database.Book) { b.CoverURL = carryStr("/api/v1/covers/local/long-halloween.jpg") })
	carryModify(t, f, others[4], func(b *database.Book) { b.CoverURL = carryStr("/api/v1/covers/local/later-cover.jpg") })
	before := carryBook(t, f, survivor)
	require.Nil(t, before.AddedAt)
	require.Nil(t, before.Narrator)
	require.Nil(t, before.CoverURL)

	out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)

	sb := carryBook(t, f, survivor)
	require.NotNil(t, sb.AddedAt, "the survivor takes the earliest date added")
	require.True(t, sb.AddedAt.Equal(carryEarly), "got %v", sb.AddedAt)
	require.True(t, sb.CreatedAt.Equal(*before.CreatedAt), "created_at is the store's, never rewritten")
	require.True(t, sb.EffectiveAddedAt().Equal(carryEarly))
	require.NotNil(t, sb.Narrator)
	require.Equal(t, "Alfred Pennyworth", *sb.Narrator)
	require.NotNil(t, sb.CoverURL)
	require.Equal(t, "/api/v1/covers/local/long-halloween.jpg", *sb.CoverURL, "the first cover in chapter order")

	// Every carried field is a restorable, journaled metadata_update.
	changes, err := f.s.GetOperationChanges("op-apply")
	require.NoError(t, err)
	fields := map[string]string{}
	for _, c := range changes {
		if c.BookID == survivor && c.ChangeType == "metadata_update" && c.FieldName != "title" {
			fields[c.FieldName] = c.OldValue
			require.True(t, undo.IsRestorable(c), "%s is restorable", c.FieldName)
		}
	}
	require.ElementsMatch(t, []string{"added_at", "narrator", "cover_url"}, mapKeys(fields))
	report, err := preflightUndoConflicts(f.s, "op-apply")
	require.NoError(t, err)
	require.Empty(t, report.CheckFailed, "%+v", report.CheckFailed)
	require.Zero(t, report.NotRestorable, "%v", report.NotRestorableTypes)

	rr, err := audiobooks.NewRevertService(f.s).RevertOperation("op-apply")
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)

	rb := carryBook(t, f, survivor)
	require.Nil(t, rb.AddedAt, "the date added is cleared, so the book falls back to its created_at")
	require.True(t, rb.EffectiveAddedAt().Equal(*before.CreatedAt))
	require.True(t, rb.Narrator == nil || *rb.Narrator == "", "narrator restored to empty")
	require.True(t, rb.CoverURL == nil || *rb.CoverURL == "", "cover restored to empty")
	// The siblings' own values were never touched by either direction.
	require.True(t, carryBook(t, f, others[5]).AddedAt.Equal(carryEarly))
	require.Equal(t, "Alfred Pennyworth", *carryBook(t, f, others[2]).Narrator)
}

// A survivor keeps what it has: its own narrator and cover, and an added date
// that is already the earliest. Nothing is written for them.
func TestFragmentMergeCarry_SurvivorKeepsItsOwn(t *testing.T) {
	f := newFragFixture(t)
	rowID, survivor, others := carrySet(t, f)
	carryModify(t, f, survivor, func(b *database.Book) {
		b.AddedAt = &carryEarly
		b.Narrator = carryStr("Lucius Fox")
		b.CoverURL = carryStr("/api/v1/covers/local/own.jpg")
	})
	for _, id := range others {
		carryModify(t, f, id, func(b *database.Book) {
			b.AddedAt = &carryLate
			b.Narrator = carryStr("Alfred Pennyworth")
			b.CoverURL = carryStr("/api/v1/covers/local/sibling.jpg")
		})
	}
	out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)

	sb := carryBook(t, f, survivor)
	require.True(t, sb.AddedAt.Equal(carryEarly), "a later date never replaces an earlier one")
	require.Equal(t, "Lucius Fox", *sb.Narrator)
	require.Equal(t, "/api/v1/covers/local/own.jpg", *sb.CoverURL)
	changes, err := f.s.GetOperationChanges("op-apply")
	require.NoError(t, err)
	for _, c := range changes {
		if c.BookID == survivor {
			require.NotContains(t, []string{"added_at", "narrator", "cover_url"}, c.FieldName, "nothing journaled for a field that needed no carry")
		}
	}
}

// Siblings that disagree on a field the survivor lacks leave it empty: a
// guess would be worse than the retired rows keeping their own value.
func TestFragmentMergeCarry_DisagreeingNarratorsAreNotGuessed(t *testing.T) {
	f := newFragFixture(t)
	rowID, survivor, others := carrySet(t, f)
	carryModify(t, f, others[0], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
	carryModify(t, f, others[1], func(b *database.Book) { b.Narrator = carryStr("Lucius Fox") })
	carryModify(t, f, others[2], func(b *database.Book) { b.AddedAt = &carryEarly })
	// Planning holds the row: which narrator the merged book takes would be a
	// guess, so it is listed as skipped_fill_conflict and never applied.
	r := findRow(t, f.plan(t, "op-plan"), rowID)
	require.False(t, r.Applicable())
	require.Equal(t, fragSkipFillConflict, r.Skipped)
	out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
	require.Zero(t, out.Applied, "%+v", out.Rows)
	sb := carryBook(t, f, survivor)
	require.Nil(t, sb.AddedAt, "nothing was written to the survivor")
	require.True(t, sb.Narrator == nil || *sb.Narrator == "")

	// A disagreement that appears after planning stops the carry before its
	// first write, as a changed-since-plan error.
	w := f.fragWriter(t, "op-carry")
	steps, err := carryOntoSurvivor(f.s, w, f.root, survivor, others)
	require.ErrorIs(t, err, repairs.ErrChangedSincePlan)
	require.Zero(t, steps)
	require.Nil(t, carryBook(t, f, survivor).AddedAt, "not even the date was carried")
	require.Equal(t, "Alfred Pennyworth", *carryBook(t, f, others[0]).Narrator, "the retired rows keep their own")
}

// The carry is idempotent: a row cut off after it and resumed writes nothing
// more, and a field the user locked is never written.
func TestFragmentMergeCarry_IdempotentAndHonoursLocks(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	carryModify(t, f, others[0], func(b *database.Book) {
		b.AddedAt = &carryEarly
		b.Narrator = carryStr("Alfred Pennyworth")
		b.CoverURL = carryStr("/api/v1/covers/local/dark-knight.jpg")
		b.ASIN = carryStr("B0BATMAN01")
	})
	require.NoError(t, f.s.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: survivor,
		Field: database.FieldKeyNarrator, OverrideLocked: true, UpdatedAt: time.Now()}))

	w := f.fragWriter(t, "op-carry")
	steps, err := carryOntoSurvivor(f.s, w, f.root, survivor, others)
	require.NoError(t, err)
	require.Equal(t, 3, steps, "added_at, asin and cover_url; the locked narrator is skipped")
	sb := carryBook(t, f, survivor)
	require.True(t, sb.AddedAt.Equal(carryEarly))
	require.Equal(t, "B0BATMAN01", *sb.ASIN)
	require.Equal(t, "/api/v1/covers/local/dark-knight.jpg", *sb.CoverURL)
	require.Nil(t, sb.Narrator, "a locked field is never carried")
	journaled := w.Journaled()

	steps, err = carryOntoSurvivor(f.s, w, f.root, survivor, others)
	require.NoError(t, err)
	require.Zero(t, steps, "a second pass finds nothing to carry")
	require.Equal(t, journaled, w.Journaled(), "and journals nothing")
}

// A series every sibling shares, and that the survivor lacks, is carried with
// its position, as two revertable rows; a position never goes back without
// its link.
func TestFragmentMergeCarry_SeriesAndRevert(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	sr, err := f.s.CreateSeries("Knightfall", nil)
	require.NoError(t, err)
	seq := 2
	for _, id := range others[:2] {
		carryModify(t, f, id, func(b *database.Book) { b.SeriesID = &sr.ID; b.SeriesSequence = &seq })
	}
	const opID = "op-carry-series"
	w := f.fragWriter(t, opID)
	steps, err := carryOntoSurvivor(f.s, w, f.root, survivor, others)
	require.NoError(t, err)
	require.Equal(t, 1, steps)
	sb := carryBook(t, f, survivor)
	require.NotNil(t, sb.SeriesID)
	require.Equal(t, sr.ID, *sb.SeriesID)
	require.NotNil(t, sb.SeriesSequence)
	require.Equal(t, 2, *sb.SeriesSequence)

	rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	rb := carryBook(t, f, survivor)
	require.Nil(t, rb.SeriesID)
	require.Nil(t, rb.SeriesSequence)
}

// The planner is the unit PR-5b calls once per side: a survivor and any
// sources, not only a no-parent row's plan. It reads nothing.
func TestFragmentMergeCarry_PlanFromAnySources(t *testing.T) {
	mk := func(id string, fn func(b *database.Book)) *database.Book {
		b := &database.Book{ID: id, Title: "Batman: Year One (" + id + ")"}
		if fn != nil {
			fn(b)
		}
		return b
	}
	env := carryEnv{seriesExists: func(id int) (bool, error) { return id != 987654, nil }}
	keep := mk("keep", nil)
	older := mk("older", func(b *database.Book) { b.AddedAt = &carryEarly })
	covered := mk("covered", func(b *database.Book) { b.CoverURL = carryStr("  /api/v1/covers/local/yr1.jpg ") })

	plan, err := planMergeCarry(keep, []*database.Book{nil, older, covered, keep}, env)
	require.NoError(t, err)
	require.NotNil(t, plan.AddedAt)
	require.True(t, plan.AddedAt.Equal(carryEarly))
	require.Equal(t, "/api/v1/covers/local/yr1.jpg", *plan.CoverURL, "trimmed; the survivor itself is not its own source")
	require.False(t, plan.empty())
	require.Contains(t, plan.summary(), "date added 2023-03-01")

	empty, err := planMergeCarry(keep, []*database.Book{nil, keep}, env)
	require.NoError(t, err)
	require.True(t, empty.empty())

	// A series the sources name that has no row is not written (the book
	// write would refuse it).
	ghost := 987654
	dangling := mk("dangling", func(b *database.Book) { b.SeriesID = &ghost })
	p2, err := planMergeCarry(keep, []*database.Book{dangling}, env)
	require.NoError(t, err)
	require.Nil(t, p2.SeriesID)

	// The author is never carried, and never a conflict: two sources by
	// different authors say nothing about the survivor's.
	a1, a2 := 1, 2
	byOne := mk("byOne", func(b *database.Book) { b.AuthorID = &a1 })
	byTwo := mk("byTwo", func(b *database.Book) { b.AuthorID = &a2 })
	p3, err := planMergeCarry(keep, []*database.Book{byOne, byTwo}, env)
	require.NoError(t, err)
	require.Empty(t, p3.Conflicts)
	require.True(t, p3.empty())

	// A survivor with a cover file named for its id has a cover: a sibling's
	// cover_url is not written over the one the cover routes serve.
	own := carryEnv{seriesExists: env.seriesExists, ownCover: func() bool { return true }}
	p4, err := planMergeCarry(keep, []*database.Book{covered}, own)
	require.NoError(t, err)
	require.Nil(t, p4.CoverURL)
}

// The preview shows what the apply would carry, a disagreement holds the row
// as skipped_fill_conflict, and none of it is in the fingerprint: the row
// applies, and then re-plans (a resumed or repeated plan) to the same
// fingerprint with the carry already made.
func TestFragmentMergeCarry_PreviewHoldAndFingerprint(t *testing.T) {
	f := newFragFixture(t)
	rowID, survivor, others := carrySet(t, f)
	carryModify(t, f, others[1], func(b *database.Book) { b.AddedAt = &carryEarly })
	carryModify(t, f, others[2], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })

	res := f.plan(t, "op-plan-2")
	r := findRow(t, res, rowID)
	require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
	require.Contains(t, r.Proposed["carry"], "date added 2023-03-01")
	require.Contains(t, r.Proposed["carry"], `narrator "Alfred Pennyworth"`)
	fp := r.Fingerprint

	// A run cut off right after the carry (the first writes of a row): the
	// survivor already carries it, and the row re-plans to the same
	// fingerprint, still applicable, with nothing left to show.
	steps, err := carryOntoSurvivor(f.s, f.fragWriter(t, "op-cut"), f.root, survivor, planSourceIDs(r.Detail.(*fragGroupPlan)))
	require.NoError(t, err)
	require.Equal(t, 2, steps)
	again, err := newFragmentFixer(f.p).Replan(context.Background(), nil, r, nil)
	require.NoError(t, err)
	require.Equal(t, fp, again.Fingerprint, "the carry is not part of the fingerprint")
	require.True(t, again.Applicable(), "%s: %s", again.Skipped, again.SkipReason)
	require.Empty(t, again.Proposed["carry"])

	out := f.apply(t, "op-plan-2", "op-apply", []string{rowID}, nil)
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	sb := carryBook(t, f, survivor)
	require.True(t, sb.AddedAt.Equal(carryEarly))
	require.Equal(t, "Alfred Pennyworth", *sb.Narrator)

	// A second set whose members disagree is held, with the reason.
	g := newFragFixture(t)
	grow, _, gothers := carrySet(t, g)
	carryModify(t, g, gothers[0], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
	carryModify(t, g, gothers[1], func(b *database.Book) { b.Narrator = carryStr("Lucius Fox") })
	held := findRow(t, g.plan(t, "op-plan-3"), grow)
	require.False(t, held.Applicable())
	require.Equal(t, fragSkipFillConflict, held.Skipped)
	require.Contains(t, held.SkipReason, "narrator")
}

func mapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

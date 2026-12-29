// file: internal/plugins/maintenance/fragment_merge_carry_test.go
// guid: 91b6d0e3-2c7a-4a58-8f14-5e3a7d9c0b27

package maintenance

import (
	"context"
	"encoding/json"
	"maps"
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

	// The store derived the narrator junction from the carried column.
	require.Len(t, narratorRows(t, f, survivor), 1, "the carried cast is in the junction too")

	// Every carried scalar field is a restorable, journaled metadata_update;
	// the narrator is one merge_carry_narrator row (the column and the junction).
	changes, err := f.s.GetOperationChanges("op-apply")
	require.NoError(t, err)
	fields := map[string]string{}
	narratorRowsJournaled := 0
	for _, c := range changes {
		if c.BookID != survivor {
			continue
		}
		if c.ChangeType == "metadata_update" && c.FieldName != "title" {
			fields[c.FieldName] = c.OldValue
			require.True(t, undo.IsRestorable(c), "%s is restorable", c.FieldName)
		}
		if c.ChangeType == undo.ChangeTypeMergeCarryNarrator {
			narratorRowsJournaled++
			require.True(t, undo.IsRestorable(c))
		}
	}
	require.ElementsMatch(t, []string{"added_at", "cover_url"}, mapKeys(fields))
	require.Equal(t, 1, narratorRowsJournaled)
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
	require.Empty(t, narratorRows(t, f, survivor), "and the junction the store derived from it is cleared too")
	require.True(t, rb.CoverURL == nil || *rb.CoverURL == "", "cover restored to empty")
	// The siblings' own values were never touched by either direction.
	require.True(t, carryBook(t, f, others[5]).AddedAt.Equal(carryEarly))
	require.Equal(t, "Alfred Pennyworth", *carryBook(t, f, others[2]).Narrator)
	require.Len(t, narratorRows(t, f, others[2]), 1, "the sibling's junction was never touched")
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
	steps, err := carryOntoSurvivor(f.s, w, f.root, f.path(carryDir), survivor, others)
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
	steps, err := carryOntoSurvivor(f.s, w, f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.Equal(t, 3, steps, "added_at, asin and cover_url; the locked narrator is skipped")
	sb := carryBook(t, f, survivor)
	require.True(t, sb.AddedAt.Equal(carryEarly))
	require.Equal(t, "B0BATMAN01", *sb.ASIN)
	require.Equal(t, "/api/v1/covers/local/dark-knight.jpg", *sb.CoverURL)
	require.Nil(t, sb.Narrator, "a locked field is never carried")
	journaled := w.Journaled()

	steps, err = carryOntoSurvivor(f.s, w, f.root, f.path(carryDir), survivor, others)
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
	steps, err := carryOntoSurvivor(f.s, w, f.root, f.path(carryDir), survivor, others)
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
	require.NotEmpty(t, plan.summary())
	require.Contains(t, plan.summary(), "date added 2023-03-01")

	empty, err := planMergeCarry(keep, []*database.Book{nil, keep}, env)
	require.NoError(t, err)
	require.Empty(t, empty.summary())

	// A series the sources name that has no row is not written (the book
	// write would refuse it).
	ghost := 987654
	dangling := mk("dangling", func(b *database.Book) { b.SeriesID = &ghost })
	p2, err := planMergeCarry(keep, []*database.Book{dangling}, env)
	require.NoError(t, err)
	require.Nil(t, p2.SeriesID)

	// The author: sources by two different real authors fill nothing and say so
	// (the callers hold such a row: fragMixedAuthors), whoever the survivor is; a
	// placeholder author is missing, and a survivor with none takes the one real
	// author its sources agree on.
	names := map[int]string{1: "Dick Grayson", 2: "Barbara Gordon", 3: "Unknown", 4: "Dick  Grayson"}
	byID := func(id string, aid int) *database.Book {
		return mk(id, func(b *database.Book) { b.AuthorID = &aid })
	}
	authors := carryEnv{seriesExists: env.seriesExists, dir: "lib/Gotham", realAuthor: func(b *database.Book) (*carryAuthor, error) {
		if b.AuthorID == nil || realAuthorOf(names[*b.AuthorID], b.AuthorID, "lib/Gotham", b.Title) == nil {
			return nil, nil
		}
		return &carryAuthor{ID: *b.AuthorID, Name: names[*b.AuthorID]}, nil
	}}
	byOne, byTwo, byPlaceholder := byID("byOne", 1), byID("byTwo", 2), byID("byPlaceholder", 3)
	p3, err := planMergeCarry(keep, []*database.Book{byOne, byTwo}, authors)
	require.NoError(t, err)
	require.Empty(t, p3.Conflicts, "disagreeing authors are not the carry's hold")
	require.NotEmpty(t, p3.AuthorDisagree)
	require.Contains(t, p3.AuthorDisagree, "Dick Grayson")
	require.Nil(t, p3.Author, "no guess")

	p3b, err := planMergeCarry(byID("survivor", 2), []*database.Book{byOne}, authors)
	require.NoError(t, err)
	require.Empty(t, p3b.Conflicts)
	require.Nil(t, p3b.Author, "a survivor's own real author is kept")

	p3c, err := planMergeCarry(byID("survivor", 3), []*database.Book{byPlaceholder, byOne, byOne}, authors)
	require.NoError(t, err)
	require.Empty(t, p3c.Conflicts, "a placeholder author is missing")
	require.NotNil(t, p3c.Author)
	require.Equal(t, 1, p3c.Author.ID)
	require.Equal(t, "byOne", p3c.Author.From, "the first source with the author")
	require.Contains(t, p3c.summary(), `author "Dick Grayson"`)

	p3d, err := planMergeCarry(byID("survivor", 1), []*database.Book{byOne, byPlaceholder, mk("none", nil)}, authors)
	require.NoError(t, err)
	require.Empty(t, p3d.Conflicts)
	require.Nil(t, p3d.Author, "a survivor with a real author keeps it")

	// Two author rows for one person (spelling) are not a disagreement.
	byDup := byID("byDup", 4)
	p3e, err := planMergeCarry(byID("survivor", 3), []*database.Book{byOne, byDup}, authors)
	require.NoError(t, err)
	require.Empty(t, p3e.AuthorDisagree)
	require.NotNil(t, p3e.Author)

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
	steps, err := carryOntoSurvivor(f.s, f.fragWriter(t, "op-cut"), f.root, f.path(carryDir), survivor, planSourceIDs(r.Detail.(*fragGroupPlan)))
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

// A row that turns into a JOIN (the fragments duplicate a live book) carries
// nothing onto it, so a disagreement among the fragments is not a hold: the
// join row stays applicable and shows no carry.
func TestFragmentMergeCarry_JoinRowIsNotHeldByDisagreeingFragments(t *testing.T) {
	f := newFragFixture(t)
	// The existing book sits in the same author folder as the fragments, by that
	// author, so the row reaches the join (a book under another author's name is
	// held as skipped_existing_book before it ever joins).
	const fragDir = "lib/Bruce Wayne/Book 1 - Knightfall"
	existing := f.existingBook(t, "knightfall", "Knightfall", "lib/Bruce Wayne/Knightfall", 4, 900)
	f.setAuthor(t, existing, f.authorID(t, "Bruce Wayne"))
	frags := f.chapterFrags(t, fragDir, "Knightfall", 6, 600)
	carryModify(t, f, frags[0], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
	carryModify(t, f, frags[1], func(b *database.Book) { b.Narrator = carryStr("Lucius Fox") })
	carryModify(t, f, frags[2], func(b *database.Book) { b.AddedAt = &carryEarly })

	res := f.plan(t, "op-plan")
	noRow(t, res, noParentRowID(f.path(fragDir), "knightfall"), "never assembled")
	r := findRow(t, res, existingRowID(f.path(fragDir), "knightfall"))
	require.Equal(t, fragClassExistingBook, r.Class)
	require.True(t, r.Applicable(), "a join carries nothing, so the fragments' narrators are no conflict: %s: %s", r.Skipped, r.SkipReason)
	require.Empty(t, r.Proposed["carry"])
	require.Equal(t, existing, r.Proposed["join"])
	out := f.apply(t, "op-plan", "op-apply", []string{r.RowID}, nil)
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	f.requireRetiredInto(t, frags, existing)
	require.Nil(t, carryBook(t, f, existing).AddedAt, "nothing was carried onto the existing book")
}

// Values are compared trimmed: "Alfred" and "Alfred " are one narrator, a
// whitespace-only narrator is empty, and the value written is the trimmed one.
func TestFragmentMergeCarry_StringsAreTrimmed(t *testing.T) {
	mk := func(id string, fn func(b *database.Book)) *database.Book {
		b := &database.Book{ID: id, Title: "Batman: The Long Halloween (" + id + ")"}
		fn(b)
		return b
	}
	env := carryEnv{seriesExists: func(int) (bool, error) { return true, nil }}
	keep := mk("keep", func(b *database.Book) { b.Narrator = carryStr("   "); b.ASIN = carryStr(" ") })
	a := mk("a", func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth"); b.ASIN = carryStr("B0BATMAN02") })
	b := mk("b", func(b *database.Book) {
		b.Narrator = carryStr(" Alfred Pennyworth ")
		b.ASIN = carryStr("B0BATMAN02\t")
	})
	before := *b.Narrator
	plan, err := planMergeCarry(keep, []*database.Book{a, b}, env)
	require.NoError(t, err)
	require.Empty(t, plan.Conflicts, "the same value with stray whitespace is no disagreement")
	require.NotNil(t, plan.Narrator)
	require.Equal(t, "Alfred Pennyworth", *plan.Narrator)
	require.NotNil(t, plan.ASIN)
	require.Equal(t, "B0BATMAN02", *plan.ASIN)
	require.Equal(t, before, *b.Narrator, "the rows handed in are never rewritten")

	c := mk("c", func(b *database.Book) { b.Narrator = carryStr("Lucius Fox") })
	p2, err := planMergeCarry(keep, []*database.Book{a, c}, env)
	require.NoError(t, err)
	require.NotEmpty(t, p2.Conflicts)
}

// A conflict on a field the survivor's user locked is no conflict at plan time
// or at apply: nothing is ever written to that field, so a guess is not at
// stake. The row stays applicable and the locked field stays untouched; the
// fields that are not locked are still carried.
func TestFragmentMergeCarry_LockedFieldConflictDoesNotHold(t *testing.T) {
	f := newFragFixture(t)
	rowID, survivor, others := carrySet(t, f)
	carryModify(t, f, others[0], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
	carryModify(t, f, others[1], func(b *database.Book) { b.Narrator = carryStr("Lucius Fox") })
	carryModify(t, f, others[2], func(b *database.Book) { b.AddedAt = &carryEarly })
	require.NoError(t, f.s.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: survivor,
		Field: database.FieldKeyNarrator, OverrideLocked: true, UpdatedAt: time.Now()}))

	r := findRow(t, f.plan(t, "op-plan"), rowID)
	require.True(t, r.Applicable(), "narrator is locked, so its disagreement holds nothing: %s: %s", r.Skipped, r.SkipReason)
	require.Contains(t, r.Proposed["carry"], "date added 2023-03-01")
	require.NotContains(t, r.Proposed["carry"], "narrator")

	out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	sb := carryBook(t, f, survivor)
	require.True(t, sb.AddedAt.Equal(carryEarly))
	require.True(t, sb.Narrator == nil || *sb.Narrator == "", "the locked narrator is never written")
}

// carryNamedStore reports chosen author rows under another name, the way a
// legacy placeholder author row reads (the store refuses to create one:
// CreateAuthor("Unknown") is an implausible name). It renames in both reads the
// fragment fixer uses: GetAuthorByID (apply time, the survivor and sources) and
// GetAllAuthors (plan time, loadLibraryFrom's author names), so the plan and the
// apply see the same placeholder.
type carryNamedStore struct{ mcAuthorNameStore }

func (s carryNamedStore) GetAllAuthors() ([]database.Author, error) {
	all, err := s.Store.GetAllAuthors()
	if err != nil {
		return nil, err
	}
	out := append([]database.Author(nil), all...)
	for i := range out {
		if n, ok := s.names[out[i].ID]; ok {
			out[i].Name = n
		}
	}
	return out, nil
}

// nameAuthor makes the fixer's store read author id under the name as.
func (f *fragFixture) nameAuthor(t *testing.T, id int, as string) {
	t.Helper()
	sd, ok := f.p.deps.(scanDeps)
	require.True(t, ok, "fixture deps are %T, not scanDeps", f.p.deps)
	names := map[int]string{}
	if cur, ok := sd.fakeDeps.store.(carryNamedStore); ok {
		maps.Copy(names, cur.names)
	}
	names[id] = as
	sd.fakeDeps.store = carryNamedStore{mcAuthorNameStore{Store: f.s, names: names}}
	f.p.deps = sd
}

// carryStore is the store the fixer reads: f.s, or the wrapper nameAuthor
// installed. A test that calls carryOntoSurvivor directly passes this one, so
// its apply-time reads see the same placeholder the plan did.
func (f *fragFixture) carryStore() OpsStore {
	sd, ok := f.p.deps.(scanDeps)
	if !ok {
		return f.s
	}
	return sd.fakeDeps.store
}

// carryAuthors are the authors the author tests use, by Batman character.
// placeholder is a real row the store reads as "Unknown".
type carryAuthors struct{ dick, barbara, alfred, placeholder int }

func seedCarryAuthors(t *testing.T, f *fragFixture) carryAuthors {
	t.Helper()
	a := carryAuthors{dick: f.authorID(t, "Dick Grayson"), barbara: f.authorID(t, "Barbara Gordon"),
		alfred: f.authorID(t, "Alfred Pennyworth"), placeholder: f.authorID(t, "Harvey Bullock")}
	f.nameAuthor(t, a.placeholder, "Unknown")
	return a
}

// setCredits gives book id a primary author and its credit rows, as the
// metadata writers do.
func setCredits(t *testing.T, f *fragFixture, id string, primary int, credits ...database.BookAuthor) {
	t.Helper()
	carryModify(t, f, id, func(b *database.Book) { b.AuthorID = &primary })
	for i := range credits {
		credits[i].BookID = id
	}
	require.NoError(t, f.s.SetBookAuthors(id, credits))
}

func junction(t *testing.T, f *fragFixture, id string) []database.BookAuthor {
	t.Helper()
	got, err := f.s.GetBookAuthors(id)
	require.NoError(t, err)
	return got
}

func narratorRows(t *testing.T, f *fragFixture, id string) []database.BookNarrator {
	t.Helper()
	got, err := f.s.GetBookNarrators(id)
	require.NoError(t, err)
	return got
}

func carryChanges(t *testing.T, f *fragFixture, opID, bookID, changeType string) []*database.OperationChange {
	t.Helper()
	all, err := f.s.GetOperationChanges(opID)
	require.NoError(t, err)
	var out []*database.OperationChange
	for _, c := range all {
		if c.BookID == bookID && c.ChangeType == changeType {
			out = append(out, c)
		}
	}
	return out
}

// A survivor with no author takes the one real author its siblings agree on,
// as ordered credit rows and a primary; the operation revert takes both back.
func TestFragmentMergeCarry_AuthorFillAndRevert(t *testing.T) {
	f := newFragFixture(t)
	rowID, survivor, others := carrySet(t, f)
	a := seedCarryAuthors(t, f)
	// The sibling's credits are an ordered list: the co-author first in
	// position, so the survivor must keep the order, not sort by id.
	setCredits(t, f, others[1], a.dick,
		database.BookAuthor{AuthorID: a.dick, Role: "author", Position: 0},
		database.BookAuthor{AuthorID: a.barbara, Role: "co-author", Position: 1})
	setCredits(t, f, others[3], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author", Position: 0})
	setCredits(t, f, others[4], a.placeholder, database.BookAuthor{AuthorID: a.placeholder, Role: "author", Position: 0})
	require.Nil(t, carryBook(t, f, survivor).AuthorID)

	r := findRow(t, f.plan(t, "op-plan"), rowID)
	require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
	require.Contains(t, r.Proposed["carry"], `author "Dick Grayson"`)

	out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	sb := carryBook(t, f, survivor)
	require.NotNil(t, sb.AuthorID)
	require.Equal(t, a.dick, *sb.AuthorID)
	require.NotNil(t, sb.Author)
	require.Equal(t, "Dick Grayson", sb.Author.Name)
	got := junction(t, f, survivor)
	require.Len(t, got, 2)
	require.Equal(t, []int{a.dick, a.barbara}, []int{got[0].AuthorID, got[1].AuthorID})
	require.Equal(t, []string{"author", "co-author"}, []string{got[0].Role, got[1].Role})
	require.Equal(t, a.dick, *carryBook(t, f, others[1]).AuthorID, "the retired rows keep their own")
	require.Len(t, junction(t, f, others[1]), 2)

	carried := carryChanges(t, f, "op-apply", survivor, undo.ChangeTypeMergeCarryAuthor)
	require.Len(t, carried, 1)
	require.True(t, undo.IsRestorable(carried[0]))
	report, err := preflightUndoConflicts(f.s, "op-apply")
	require.NoError(t, err)
	require.Empty(t, report.CheckFailed, "%+v", report.CheckFailed)
	require.Zero(t, report.NotRestorable, "%v", report.NotRestorableTypes)

	rr, err := audiobooks.NewRevertService(f.s).RevertOperation("op-apply")
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	rb := carryBook(t, f, survivor)
	require.Nil(t, rb.AuthorID, "the primary goes back to none")
	require.Nil(t, rb.Author)
	require.Empty(t, junction(t, f, survivor), "and so do the credit rows")
	require.Len(t, junction(t, f, others[1]), 2, "the siblings were never touched")
}

// A survivor whose only author is a placeholder has none: the carry replaces
// its credit, and the revert puts the placeholder back exactly.
func TestFragmentMergeCarry_AuthorReplacesPlaceholderAndRevertRestoresIt(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	a := seedCarryAuthors(t, f)
	setCredits(t, f, survivor, a.placeholder, database.BookAuthor{AuthorID: a.placeholder, Role: "author", Position: 0})
	setCredits(t, f, others[0], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author", Position: 0})
	// The survivor displays another spelling than its linked row: the revert
	// puts that spelling back, not the row's name.
	_, err := f.s.SeedLegacyBookRowForTest(survivor, func(b *database.Book) error {
		b.Author = &database.Author{ID: a.placeholder, Name: "unknown author (shown)"}
		return nil
	})
	require.NoError(t, err)

	const opID = "op-carry-author"
	w := f.fragWriter(t, opID)
	steps, err := carryOntoSurvivor(f.carryStore(), w, f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.Equal(t, 1, steps)
	sb := carryBook(t, f, survivor)
	require.Equal(t, a.dick, *sb.AuthorID)
	got := junction(t, f, survivor)
	require.Len(t, got, 1)
	require.Equal(t, a.dick, got[0].AuthorID, "the placeholder credit is replaced, not kept beside it")

	rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	rb := carryBook(t, f, survivor)
	require.NotNil(t, rb.AuthorID)
	require.Equal(t, a.placeholder, *rb.AuthorID)
	require.NotNil(t, rb.Author)
	require.Equal(t, "unknown author (shown)", rb.Author.Name)
	got = junction(t, f, survivor)
	require.Len(t, got, 1)
	require.Equal(t, a.placeholder, got[0].AuthorID)

	// A hand edit after the carry is a later change: the revert refuses it
	// and writes nothing.
	g := newFragFixture(t)
	_, gs, gothers := carrySet(t, g)
	ga := seedCarryAuthors(t, g)
	setCredits(t, g, gothers[0], ga.dick, database.BookAuthor{AuthorID: ga.dick, Role: "author"})
	_, err = carryOntoSurvivor(g.carryStore(), g.fragWriter(t, "op-edit"), g.root, g.path(carryDir), gs, gothers)
	require.NoError(t, err)
	require.NoError(t, g.s.SetBookAuthors(gs, []database.BookAuthor{{BookID: gs, AuthorID: ga.dick, Role: "author"},
		{BookID: gs, AuthorID: ga.barbara, Role: "co-author", Position: 1}}))
	rr, err = audiobooks.NewRevertService(g.s).RevertOperation("op-edit")
	require.ErrorContains(t, err, "credits changed since", "the junction was edited since: refused")
	require.NotZero(t, rr.Failed)
	require.Equal(t, ga.dick, *carryBook(t, g, gs).AuthorID, "nothing was reverted")
}

// Members by different real authors are never guessed between: the row is held
// by the established mixed-authors rule (skipped_mixed_authors) on the numbered-set
// path and on the same-key path, whoever the survivor is, and a placeholder
// author is missing rather than a disagreement.
func TestFragmentMergeCarry_DisagreeingAuthorsHoldOnEveryPath(t *testing.T) {
	t.Run("numbered set (held earlier, by the set's own author check)", func(t *testing.T) {
		f := newFragFixture(t)
		rowID, _, others := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		setCredits(t, f, others[0], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author"})
		setCredits(t, f, others[1], a.barbara, database.BookAuthor{AuthorID: a.barbara, Role: "author"})
		r := findRow(t, f.plan(t, "op-plan"), rowID)
		require.False(t, r.Applicable())
		require.Equal(t, fragSkipNumberedUnsure, r.Skipped, "the numbered-set pass holds it before the carry is asked")
		require.Contains(t, r.SkipReason, "different authors")
	})
	t.Run("same-key group", func(t *testing.T) {
		f := newFragFixture(t)
		const dir = "lib/Gotham Gazette/Year One"
		frags := f.chapterFrags(t, dir, "Year One", 6, 600)
		a := seedCarryAuthors(t, f)
		setCredits(t, f, frags[0], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author"})
		setCredits(t, f, frags[1], a.barbara, database.BookAuthor{AuthorID: a.barbara, Role: "author"})
		r := findRow(t, f.plan(t, "op-plan"), noParentRowID(f.path(dir), "year one"))
		require.False(t, r.Applicable(), "the members are by different authors")
		require.Equal(t, fragSkipMixedAuthors, r.Skipped)
		require.Contains(t, r.SkipReason, "Dick Grayson")
		require.Contains(t, r.SkipReason, "Barbara Gordon")
		out := f.apply(t, "op-plan", "op-apply", []string{r.RowID}, nil)
		require.Zero(t, out.Applied, "%+v", out.Rows)
		for _, id := range frags {
			require.False(t, carryBook(t, f, id).IsSoftDeleted(), "nothing was retired")
		}
	})
	t.Run("a placeholder is missing, not a disagreement", func(t *testing.T) {
		f := newFragFixture(t)
		rowID, survivor, others := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		setCredits(t, f, others[0], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author"})
		setCredits(t, f, others[1], a.placeholder, database.BookAuthor{AuthorID: a.placeholder, Role: "author"})
		r := findRow(t, f.plan(t, "op-plan"), rowID)
		require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
		out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
		require.Equal(t, 1, out.Applied, "%+v", out.Rows)
		require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID)
	})
	t.Run("two rows for one person are one author (same-key group)", func(t *testing.T) {
		f := newFragFixture(t)
		const dir = "lib/Gotham Gazette/Year Two"
		frags := f.chapterFrags(t, dir, "Year Two", 6, 600)
		a := seedCarryAuthors(t, f)
		twin := f.authorID(t, "Richard Grayson")
		f.nameAuthor(t, twin, "dick grayson")
		setCredits(t, f, frags[0], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author"})
		setCredits(t, f, frags[1], twin, database.BookAuthor{AuthorID: twin, Role: "author"})
		r := findRow(t, f.plan(t, "op-plan"), noParentRowID(f.path(dir), "year two"))
		require.True(t, r.Applicable(), "one person under two author rows is no disagreement: %s: %s", r.Skipped, r.SkipReason)
		out := f.apply(t, "op-plan", "op-apply", []string{r.RowID}, nil)
		require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	})
}

// A same-key group credited to two different real authors does not join a live
// book either: the hold is the mixed-authors one, which a join keeps (the join
// clears only the carry's own holds).
func TestFragmentMergeCarry_MixedAuthorsNeverJoinALiveBook(t *testing.T) {
	f := newFragFixture(t)
	const fragDir = "lib/Bruce Wayne/Book 1 - Knightfall"
	existing := f.existingBook(t, "knightfall", "Knightfall", "lib/Bruce Wayne/Knightfall", 4, 900)
	bruce := f.authorID(t, "Bruce Wayne")
	f.setAuthor(t, existing, bruce)
	frags := f.chapterFrags(t, fragDir, "Knightfall", 6, 600)
	f.setAuthor(t, frags[0], bruce)
	f.setAuthor(t, frags[1], f.authorID(t, "Barbara Gordon"))

	res := f.plan(t, "op-plan")
	noRow(t, res, noParentRowID(f.path(fragDir), "knightfall"), "never assembled")
	r := findRow(t, res, existingRowID(f.path(fragDir), "knightfall"))
	require.Equal(t, fragClassExistingBook, r.Class)
	require.False(t, r.Applicable())
	require.Equal(t, fragSkipMixedAuthors, r.Skipped, r.SkipReason)
	out := f.apply(t, "op-plan", "op-apply", []string{r.RowID}, nil)
	require.Zero(t, out.Applied, "%+v", out.Rows)
	for _, id := range frags {
		require.False(t, carryBook(t, f, id).IsSoftDeleted(), "no fragment was retired into the live book")
	}

	// The same set by ONE author does join (the control for the fixture).
	g := newFragFixture(t)
	gex := g.existingBook(t, "knightfall", "Knightfall", "lib/Bruce Wayne/Knightfall", 4, 900)
	gb := g.authorID(t, "Bruce Wayne")
	g.setAuthor(t, gex, gb)
	gfrags := g.chapterFrags(t, fragDir, "Knightfall", 6, 600)
	for _, id := range gfrags {
		g.setAuthor(t, id, gb)
	}
	gr := findRow(t, g.plan(t, "op-plan"), existingRowID(g.path(fragDir), "knightfall"))
	require.True(t, gr.Applicable(), "%s: %s", gr.Skipped, gr.SkipReason)
	require.Equal(t, gex, gr.Proposed["join"])
}

// When the agreeing sources carry different credit lists, the survivor takes the
// MOST COMPLETE one (the list whose credit covers the others'), so a co-author is
// never dropped, whichever chapter has it; among equals the first chapter wins.
// Lists that do not cover each other are a conflict: the row is held.
func TestFragmentMergeCarry_AuthorTakesTheMostCompleteCreditList(t *testing.T) {
	credit := func(a carryAuthors, who ...int) []database.BookAuthor {
		var out []database.BookAuthor
		for i, id := range who {
			role := "author"
			if i > 0 {
				role = "co-author"
			}
			out = append(out, database.BookAuthor{AuthorID: id, Role: role, Position: i})
		}
		return out
	}
	run := func(t *testing.T, short, long int) {
		f := newFragFixture(t)
		rowID, survivor, others := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		lists := map[int][]int{short: {a.dick}, long: {a.dick, a.barbara}}
		for idx, who := range lists {
			setCredits(t, f, others[idx], a.dick, credit(a, who...)...)
		}
		r := findRow(t, f.plan(t, "op-plan"), rowID)
		require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
		out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
		require.Equal(t, 1, out.Applied, "%+v", out.Rows)
		got := junction(t, f, survivor)
		require.Len(t, got, 2, "the co-author is not dropped")
		require.Equal(t, []int{a.dick, a.barbara}, []int{got[0].AuthorID, got[1].AuthorID})
		require.Equal(t, []string{"author", "co-author"}, []string{got[0].Role, got[1].Role})
		require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID)
	}
	t.Run("short list first", func(t *testing.T) { run(t, 0, 3) })
	t.Run("long list first", func(t *testing.T) { run(t, 3, 0) })

	t.Run("lists that do not cover each other are held", func(t *testing.T) {
		f := newFragFixture(t)
		rowID, survivor, others := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		setCredits(t, f, others[0], a.dick, credit(a, a.dick, a.barbara)...)
		setCredits(t, f, others[1], a.dick, credit(a, a.dick, a.alfred)...)
		r := findRow(t, f.plan(t, "op-plan"), rowID)
		require.False(t, r.Applicable())
		require.Equal(t, fragSkipFillConflict, r.Skipped)
		require.Contains(t, r.SkipReason, "co-authors")
		out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
		require.Zero(t, out.Applied, "%+v", out.Rows)
		require.Nil(t, carryBook(t, f, survivor).AuthorID)
		// A disagreement that appears after planning stops the carry before its
		// first write.
		steps, err := carryOntoSurvivor(f.carryStore(), f.fragWriter(t, "op-late"), f.root, f.path(carryDir), survivor, others)
		require.ErrorIs(t, err, repairs.ErrChangedSincePlan)
		require.Zero(t, steps)
		require.Empty(t, junction(t, f, survivor))
	})
}

// mostCompleteCredit is the rule on its own: the covering list, the longest of
// several, the first among equals; none when no list covers the rest.
func TestFragmentMergeCarry_MostCompleteCredit(t *testing.T) {
	best, ok := mostCompleteCredit([][]string{{"Dick Grayson"}, {"Dick Grayson", "Barbara Gordon"}, {"barbara gordon"}})
	require.True(t, ok)
	require.Equal(t, 1, best)
	best, ok = mostCompleteCredit([][]string{{"Dick Grayson", "Barbara Gordon"}, {"Barbara Gordon", "Dick Grayson"}})
	require.True(t, ok)
	require.Equal(t, 0, best, "equal credits: the first")
	_, ok = mostCompleteCredit([][]string{{"Dick Grayson", "Barbara Gordon"}, {"Dick Grayson", "Alfred Pennyworth"}})
	require.False(t, ok)
	best, ok = mostCompleteCredit([][]string{{"Dick Grayson"}})
	require.True(t, ok)
	require.Zero(t, best)
}

// oldTwoStepAuthorRow journals a merge_carry_author row the way the older
// two-step carry wrote it (no SnapshotLive), for a survivor that had no author:
// the move names the junction and primary the carry wrote.
func oldTwoStepAuthorRow(t *testing.T, w *repairs.Writer, survivor string, after []database.BookAuthor, primary int) {
	t.Helper()
	snap, err := json.Marshal(undo.TitleRelinkCreditsSnapshot{Credits: []database.BookAuthor{}})
	require.NoError(t, err)
	move, err := json.Marshal(undo.MergeCarryAuthorMove{IntoAuthorID: primary, CreditsAfter: &after, PrimaryAfter: &primary})
	require.NoError(t, err)
	require.NoError(t, w.RecordChange(survivor, repairs.UndoEntry{ChangeType: undo.ChangeTypeMergeCarryAuthor,
		Field: "book_authors", Old: string(snap), New: string(move)}))
}

// A row written by the older two-step carry (credits, then the primary) can be
// HALF-APPLIED: the journal row stands, the junction is the carry's, the primary
// is still what it was. The operation revert still finishes it (the junction goes
// back) instead of refusing; and a revert cut off the other way round (the
// junction back, the primary still the carry's) is finished too. A row written by
// the current carry is one commit, so neither mix is a state of its own: it is
// refused as a later change, and a primary changed by hand is refused either way.
func TestFragmentMergeCarry_HalfAppliedAuthorCarryIsReverted(t *testing.T) {
	t.Run("older row: credits written, primary not", func(t *testing.T) {
		f := newFragFixture(t)
		_, survivor, _ := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		const opID = "op-half"
		after := []database.BookAuthor{{BookID: survivor, AuthorID: a.dick, Role: "author", Position: 0},
			{BookID: survivor, AuthorID: a.barbara, Role: "co-author", Position: 1}}
		oldTwoStepAuthorRow(t, f.fragWriter(t, opID), survivor, after, a.dick)
		require.NoError(t, f.s.SetBookAuthors(survivor, after))
		require.Nil(t, carryBook(t, f, survivor).AuthorID, "the primary was not written")

		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.NoError(t, err)
		require.Zero(t, rr.Failed, "a half-applied carry is finished, not refused: %+v", rr)
		require.Empty(t, junction(t, f, survivor), "the junction is back to what it was")
		require.Nil(t, carryBook(t, f, survivor).AuthorID)
	})
	t.Run("older row: junction back, primary not", func(t *testing.T) {
		f := newFragFixture(t)
		_, survivor, _ := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		const opID = "op-half-old"
		after := []database.BookAuthor{{BookID: survivor, AuthorID: a.dick, Role: "author"}}
		oldTwoStepAuthorRow(t, f.fragWriter(t, opID), survivor, after, a.dick)
		f.setAuthor(t, survivor, a.dick)

		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.NoError(t, err)
		require.Zero(t, rr.Failed, "%+v", rr)
		require.Nil(t, carryBook(t, f, survivor).AuthorID, "the primary went back too")
		require.Empty(t, junction(t, f, survivor))
	})
	t.Run("one-commit row: a junction back with the primary not is refused", func(t *testing.T) {
		f := newFragFixture(t)
		_, survivor, others := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		setCredits(t, f, others[0], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author"})
		const opID = "op-half-2"
		_, err := carryOntoSurvivor(f.s, f.fragWriter(t, opID), f.root, f.path(carryDir), survivor, others)
		require.NoError(t, err)
		require.NoError(t, f.s.SetBookAuthors(survivor, nil), "somebody emptied the junction by hand")
		require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID)

		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.ErrorContains(t, err, "no longer match")
		require.NotZero(t, rr.Failed)
		require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID, "nothing was written")
	})
	t.Run("a primary changed by hand is still refused", func(t *testing.T) {
		f := newFragFixture(t)
		_, survivor, others := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		setCredits(t, f, others[0], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author"})
		const opID = "op-half-3"
		_, err := carryOntoSurvivor(f.s, f.fragWriter(t, opID), f.root, f.path(carryDir), survivor, others)
		require.NoError(t, err)
		f.setAuthor(t, survivor, a.barbara)
		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.ErrorContains(t, err, "primary author changed since")
		require.NotZero(t, rr.Failed)
		require.Len(t, junction(t, f, survivor), 1, "nothing was written")
	})
}

// A restore that would name an author row that is gone is refused, with nothing
// written: a per-book junk author the carry replaced and a purge removed since.
func TestFragmentMergeCarry_RevertRefusesAPurgedAuthor(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	a := seedCarryAuthors(t, f)
	setCredits(t, f, survivor, a.placeholder, database.BookAuthor{AuthorID: a.placeholder, Role: "author"})
	setCredits(t, f, others[0], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author"})
	const opID = "op-purged"
	_, err := carryOntoSurvivor(f.carryStore(), f.fragWriter(t, opID), f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.NoError(t, f.s.DeleteAuthor(a.placeholder))

	rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
	require.ErrorContains(t, err, "is not restored", "the reason names the purged author")
	require.NotZero(t, rr.Failed, "the placeholder author is gone")
	require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID, "nothing was reverted")
	got := junction(t, f, survivor)
	require.Len(t, got, 1)
	require.Equal(t, a.dick, got[0].AuthorID)
}

// A survivor with a real credit behind a placeholder primary is left alone (the
// carry would replace the list and drop it), and the preview does not promise an
// author that will not be written.
func TestFragmentMergeCarry_RealCreditBehindPlaceholderPrimaryIsLeft(t *testing.T) {
	f := newFragFixture(t)
	rowID, survivor, others := carrySet(t, f)
	a := seedCarryAuthors(t, f)
	setCredits(t, f, survivor, a.placeholder,
		database.BookAuthor{AuthorID: a.placeholder, Role: "author", Position: 0},
		database.BookAuthor{AuthorID: a.barbara, Role: "co-author", Position: 1})
	setCredits(t, f, others[0], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author"})
	carryModify(t, f, others[1], func(b *database.Book) { b.AddedAt = &carryEarly })

	r := findRow(t, f.plan(t, "op-plan"), rowID)
	require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
	require.NotContains(t, r.Proposed["carry"], "author", "the survivor already has an author: nothing is promised")
	require.Contains(t, r.Proposed["carry"], "date added")
	out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	require.Equal(t, a.placeholder, *carryBook(t, f, survivor).AuthorID, "no author was written")
	require.Len(t, junction(t, f, survivor), 2)
	require.Empty(t, carryChanges(t, f, "op-apply", survivor, undo.ChangeTypeMergeCarryAuthor))
}

// A locked author is never written, and the carry stays idempotent: a second
// pass finds the survivor's author carried and writes nothing, and a run cut
// off between the credit rows and the primary finishes the primary.
func TestFragmentMergeCarry_AuthorLockAndResume(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	a := seedCarryAuthors(t, f)
	setCredits(t, f, others[0], a.dick, database.BookAuthor{AuthorID: a.dick, Role: "author"})
	require.NoError(t, f.s.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: survivor,
		Field: database.FieldKeyAuthorName, OverrideLocked: true, UpdatedAt: time.Now()}))
	w := f.fragWriter(t, "op-locked")
	steps, err := carryOntoSurvivor(f.carryStore(), w, f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.Zero(t, steps)
	require.Nil(t, carryBook(t, f, survivor).AuthorID, "a locked author is never carried")
	require.Empty(t, junction(t, f, survivor))

	g := newFragFixture(t)
	_, gs, gothers := carrySet(t, g)
	ga := seedCarryAuthors(t, g)
	setCredits(t, g, gothers[0], ga.dick, database.BookAuthor{AuthorID: ga.dick, Role: "author"})
	gw := g.fragWriter(t, "op-cut")
	// The credit rows landed, the primary did not (the run was cut off).
	require.NoError(t, g.s.SetBookAuthors(gs, []database.BookAuthor{{BookID: gs, AuthorID: ga.dick, Role: "author"}}))
	steps, err = carryOntoSurvivor(g.carryStore(), gw, g.root, g.path(carryDir), gs, gothers)
	require.NoError(t, err)
	require.Equal(t, 1, steps, "the primary is what was left")
	require.Equal(t, ga.dick, *carryBook(t, g, gs).AuthorID)
	journaled := gw.Journaled()
	steps, err = carryOntoSurvivor(g.carryStore(), gw, g.root, g.path(carryDir), gs, gothers)
	require.NoError(t, err)
	require.Zero(t, steps, "a second pass carries nothing")
	require.Equal(t, journaled, gw.Journaled())
}

// The narrator is a credit in two places: the column and the book_narrators
// junction. A survivor with an empty column but a narrator already credited in
// the junction has a narrator: the carry leaves it alone (the column write would
// make the store replace the junction with the carried cast), shows nothing, and
// holds nothing even when the sources disagree.
func TestFragmentMergeCarry_NarratorJunctionOnTheSurvivorIsNotOverwritten(t *testing.T) {
	f := newFragFixture(t)
	rowID, survivor, others := carrySet(t, f)
	lucius, err := f.s.CreateNarrator("Lucius Fox")
	require.NoError(t, err)
	require.NoError(t, f.s.SetBookNarrators(survivor, []database.BookNarrator{{BookID: survivor, NarratorID: lucius.ID, Role: "narrator", Position: 0}}))
	carryModify(t, f, others[0], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
	carryModify(t, f, others[1], func(b *database.Book) { b.Narrator = carryStr("Harvey Bullock") })
	carryModify(t, f, others[2], func(b *database.Book) { b.AddedAt = &carryEarly })
	require.Nil(t, carryBook(t, f, survivor).Narrator)

	r := findRow(t, f.plan(t, "op-plan"), rowID)
	require.True(t, r.Applicable(), "the survivor has a narrator, so the sources' disagreement holds nothing: %s: %s", r.Skipped, r.SkipReason)
	require.NotContains(t, r.Proposed["carry"], "narrator")
	require.Contains(t, r.Proposed["carry"], "date added")

	out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	sb := carryBook(t, f, survivor)
	require.True(t, sb.Narrator == nil || *sb.Narrator == "", "the column is not carried over a credited junction")
	rows := narratorRows(t, f, survivor)
	require.Len(t, rows, 1)
	require.Equal(t, lucius.ID, rows[0].NarratorID, "the junction is the survivor's own")
	require.Empty(t, carryChanges(t, f, "op-apply", survivor, undo.ChangeTypeMergeCarryNarrator))
}

// Reverting the narrator carry takes the junction back with the column, and
// refuses (writing nothing) when a narrator was added to the junction since.
func TestFragmentMergeCarry_NarratorRevertRestoresJunctionAndRefusesDrift(t *testing.T) {
	t.Run("restored", func(t *testing.T) {
		f := newFragFixture(t)
		_, survivor, others := carrySet(t, f)
		carryModify(t, f, others[0], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
		const opID = "op-narr"
		steps, err := carryOntoSurvivor(f.s, f.fragWriter(t, opID), f.root, f.path(carryDir), survivor, others)
		require.NoError(t, err)
		require.Equal(t, 1, steps)
		require.Equal(t, "Alfred Pennyworth", *carryBook(t, f, survivor).Narrator)
		require.Len(t, narratorRows(t, f, survivor), 1)

		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.NoError(t, err)
		require.Zero(t, rr.Failed, "%+v", rr)
		require.True(t, carryBook(t, f, survivor).Narrator == nil || *carryBook(t, f, survivor).Narrator == "")
		require.Empty(t, narratorRows(t, f, survivor), "the junction is back to its before state")
		// A second revert of the same rows finds nothing to do.
		rr, err = audiobooks.NewRevertService(f.s).RevertOperation(opID)
		if err == nil {
			require.Zero(t, rr.Failed, "%+v", rr)
		}
	})
	t.Run("a narrator added since is refused", func(t *testing.T) {
		f := newFragFixture(t)
		_, survivor, others := carrySet(t, f)
		carryModify(t, f, others[0], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
		const opID = "op-narr-2"
		_, err := carryOntoSurvivor(f.s, f.fragWriter(t, opID), f.root, f.path(carryDir), survivor, others)
		require.NoError(t, err)
		extra, err := f.s.CreateNarrator("Lucius Fox")
		require.NoError(t, err)
		rows := append(narratorRows(t, f, survivor), database.BookNarrator{BookID: survivor, NarratorID: extra.ID, Role: "co-narrator", Position: 1})
		require.NoError(t, f.s.SetBookNarrators(survivor, rows))

		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.ErrorContains(t, err, "narrators changed since")
		require.NotZero(t, rr.Failed, "a narrator added by hand is a later change")
		require.Equal(t, "Alfred Pennyworth", *carryBook(t, f, survivor).Narrator, "nothing was reverted")
		require.Len(t, narratorRows(t, f, survivor), 2)
	})
}

func mapKeys(m map[string]string) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	slices.Sort(out)
	return out
}

// commitHookStore runs hook just before the survivor's one-commit credits write
// (ModifyBookCredits), the window between the carry's reads and its lock where a
// concurrent writer can land. It delegates the write itself, and unwraps so the
// capability lookups (the narrator resolver) still find the real store.
type commitHookStore struct {
	database.Store
	hook func()
	// fail, when set, replaces the commit with this error.
	fail error
}

func (s commitHookStore) Unwrap() database.Store { return s.Store }

func (s commitHookStore) ModifyBookCredits(id string, fn func(*database.Book, *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error) {
	if s.hook != nil {
		s.hook()
	}
	if s.fail != nil {
		return nil, database.BookCreditsEdit{}, s.fail
	}
	m, ok := database.AsCapability[database.BookCreditsModifier](s.Store)
	if !ok {
		return nil, database.BookCreditsEdit{}, database.ErrBookCreditsUnsupported
	}
	return m.ModifyBookCredits(id, fn)
}

// ModifyBookNarrators is delegated so the store satisfies
// database.BookCreditsModifier whole: the revert looks the capability up by that
// interface, so a store without it would be bypassed and its hook never run.
func (s commitHookStore) ModifyBookNarrators(id string, fn func([]database.BookNarrator) ([]database.BookNarrator, error)) ([]database.BookNarrator, error) {
	m, ok := database.AsCapability[database.BookCreditsModifier](s.Store)
	if !ok {
		return nil, database.ErrBookCreditsUnsupported
	}
	return m.ModifyBookNarrators(id, fn)
}

// writerOn is a journaled credits Writer whose store is s (so a commit hook on s
// sits in the carry's write path).
func (f *fragFixture) writerOn(t *testing.T, s database.Store, opID string) *repairs.Writer {
	t.Helper()
	f.applyOp(opID, fragFixerID)
	return repairs.NewWriter(s, f.s, fragFixerID, "bulk_update", "repairs-").WithJournal(f.s, f.s, opID).WithCredits(s)
}

// A narrator credited between the carry's read and its write is not replaced:
// the commit checks the junction under the book's stripes and refuses
// (ErrChangedSincePlan) before writing the column or the junction, so the other
// writer's junction stands and the column stays empty.
func TestFragmentMergeCarry_NarratorCreditedMidCarryIsNotOverwritten(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	carryModify(t, f, others[0], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
	lucius, err := f.s.CreateNarrator("Lucius Fox")
	require.NoError(t, err)
	hooked := 0
	store := commitHookStore{Store: f.s, hook: func() {
		hooked++
		require.NoError(t, f.s.SetBookNarrators(survivor, []database.BookNarrator{{BookID: survivor, NarratorID: lucius.ID, Role: "narrator"}}))
	}}
	const opID = "op-narr-race"
	_, err = carryOntoSurvivor(store, f.writerOn(t, store, opID), f.root, f.path(carryDir), survivor, others)
	require.ErrorIs(t, err, repairs.ErrChangedSincePlan)
	require.Equal(t, 1, hooked, "the other writer landed inside the carry's window")
	rows := narratorRows(t, f, survivor)
	require.Len(t, rows, 1)
	require.Equal(t, lucius.ID, rows[0].NarratorID, "the other writer's junction stands")
	require.True(t, carryBook(t, f, survivor).Narrator == nil || *carryBook(t, f, survivor).Narrator == "", "the column was not written")
}

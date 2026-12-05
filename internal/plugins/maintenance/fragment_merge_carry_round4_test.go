// file: internal/plugins/maintenance/fragment_merge_carry_round4_test.go
// version: 1.0.0
// guid: 8e3b6a17-4c52-4d90-b1f7-5a2d9c04e6b8
// last-edited: 2026-12-04

package maintenance

import (
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// primaryOnlyCarry sets up a survivor whose credit list already is the one its
// sibling would give it (Dick Grayson, author, position 0) and whose primary is
// primary(a), runs the carry (which then writes the primary alone) and returns
// the survivor with the journaled row decoded.
func primaryOnlyCarry(t *testing.T, f *fragFixture, opID string, primary func(a carryAuthors) *int) (survivor string, a carryAuthors, snap undo.TitleRelinkCreditsSnapshot, move undo.MergeCarryAuthorMove) {
	t.Helper()
	_, survivor, others := carrySet(t, f)
	a = seedCarryAuthors(t, f)
	setCredits(t, f, others[0], a.dick, narrowCredit(a.dick, "author"))
	p := primary(a)
	carryModify(t, f, survivor, func(b *database.Book) { b.AuthorID = p })
	require.NoError(t, f.s.SetBookAuthors(survivor, []database.BookAuthor{{BookID: survivor, AuthorID: a.dick, Role: "author", Position: 0}}))
	steps, err := carryOntoSurvivor(f.carryStore(), f.fragWriter(t, opID), f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.Equal(t, 1, steps, "the primary is what the carry writes")
	require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID)
	rows := carryChanges(t, f, opID, survivor, undo.ChangeTypeMergeCarryAuthor)
	require.Len(t, rows, 1)
	snap, move, err = undo.DecodeMergeCarryAuthor(rows[0])
	require.NoError(t, err)
	require.True(t, move.OneCommit())
	require.True(t, undo.SameJunction(snap.Credits, *move.CreditsAfter),
		"premise: the snapshot's list and the carry's list are the same list, so the list says nothing about the carry")
	return survivor, a, snap, move
}

// MUST-FIX, scenario A. A survivor whose credit list already is the carry's list
// takes the carry as a primary-only write; the operation revert must take the
// primary back instead of refusing "credits and primary author no longer match"
// every time (the list is at the snapshot AND at the carry's state, so only the
// primary can say whether the carry stands). Both a missing and a placeholder
// primary. A list edited since, or a primary changed since, still refuses with
// nothing written.
func TestFragmentMergeCarry_PrimaryOnlyCarryReverts(t *testing.T) {
	primaries := []struct {
		name    string
		primary func(a carryAuthors) *int
		want    func(a carryAuthors) *int
	}{
		{"nil primary", func(carryAuthors) *int { return nil }, func(carryAuthors) *int { return nil }},
		{"placeholder primary", func(a carryAuthors) *int { p := a.placeholder; return &p }, func(a carryAuthors) *int { p := a.placeholder; return &p }},
	}
	for _, tc := range primaries {
		t.Run(tc.name+": revert restores the primary", func(t *testing.T) {
			f := newFragFixture(t)
			const opID = "op-primary-only"
			survivor, a, _, _ := primaryOnlyCarry(t, f, opID, tc.primary)

			rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
			require.NoError(t, err)
			require.Zero(t, rr.Failed, "%+v", rr)
			got := carryBook(t, f, survivor).AuthorID
			if want := tc.want(a); want == nil {
				require.Nil(t, got, "the primary is back to none")
			} else {
				require.NotNil(t, got)
				require.Equal(t, *want, *got, "the primary is back to the placeholder it was")
			}
			j := junction(t, f, survivor)
			require.Len(t, j, 1, "the survivor's own list is untouched")
			require.Equal(t, a.dick, j[0].AuthorID)

			// Idempotent: the rows are marked reverted, a second run writes nothing.
			_, err = audiobooks.NewRevertService(f.s).RevertOperation(opID)
			require.ErrorContains(t, err, "already been reverted")
			require.Equal(t, got, carryBook(t, f, survivor).AuthorID)
			require.Len(t, junction(t, f, survivor), 1)
		})
	}
	t.Run("a list edited since is refused, nothing written", func(t *testing.T) {
		f := newFragFixture(t)
		const opID = "op-primary-only-list"
		survivor, a, _, _ := primaryOnlyCarry(t, f, opID, tc0(primaries[0].primary))
		require.NoError(t, f.s.SetBookAuthors(survivor, []database.BookAuthor{
			{BookID: survivor, AuthorID: a.dick, Role: "author", Position: 0},
			{BookID: survivor, AuthorID: a.barbara, Role: "co-author", Position: 1}}))

		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.ErrorContains(t, err, "credits changed since")
		require.NotZero(t, rr.Failed)
		require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID, "the primary was not touched")
		require.Len(t, junction(t, f, survivor), 2)
	})
	t.Run("a primary changed since is refused, nothing written", func(t *testing.T) {
		f := newFragFixture(t)
		const opID = "op-primary-only-primary"
		survivor, a, _, _ := primaryOnlyCarry(t, f, opID, tc0(primaries[1].primary))
		f.setAuthor(t, survivor, a.barbara)

		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.ErrorContains(t, err, "primary author changed since")
		require.NotZero(t, rr.Failed)
		require.Equal(t, a.barbara, *carryBook(t, f, survivor).AuthorID)
		require.Len(t, junction(t, f, survivor), 1)
	})
}

// tc0 names the primary a subcase uses, so the table above stays the one place
// the primaries are written.
func tc0(f func(a carryAuthors) *int) func(a carryAuthors) *int { return f }

// MUST-FIX, scenario B. A change journaled by the older two-step carry, cut off
// after the credits and before the primary, is resumed by the current carry,
// which writes the primary alone and journals a second (one-commit) row whose
// snapshot list is already the carry's list. The operation revert undoes both
// rows in one run (newest first: the primary, then the list the old row wrote)
// and a second run finds nothing left, instead of refusing the newer row forever.
func TestFragmentMergeCarry_ResumedTwoStepCarryRevertsInOneRun(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	a := seedCarryAuthors(t, f)
	setCredits(t, f, others[0], a.dick, narrowCredit(a.dick, "author"))
	const opID = "op-resumed"
	w := f.fragWriter(t, opID)
	after := []database.BookAuthor{{BookID: survivor, AuthorID: a.dick, Role: "author", Position: 0}}
	oldTwoStepAuthorRow(t, w, survivor, after, a.dick)
	require.NoError(t, f.s.SetBookAuthors(survivor, after))
	require.Nil(t, carryBook(t, f, survivor).AuthorID, "the older run was cut off before the primary")

	steps, err := carryOntoSurvivor(f.carryStore(), w, f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.Equal(t, 1, steps, "the resume writes the primary")
	require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID)
	rows := carryChanges(t, f, opID, survivor, undo.ChangeTypeMergeCarryAuthor)
	require.Len(t, rows, 2, "the old row and the resume's one-commit row")
	oneCommit := 0
	for _, r := range rows {
		_, m, derr := undo.DecodeMergeCarryAuthor(r)
		require.NoError(t, derr)
		if m.OneCommit() {
			oneCommit++
		}
	}
	require.Equal(t, 1, oneCommit)

	rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "both rows revert in the first run: %+v", rr)
	require.Nil(t, carryBook(t, f, survivor).AuthorID, "the primary is back")
	require.Empty(t, junction(t, f, survivor), "and so is the list the old row wrote")

	_, err = audiobooks.NewRevertService(f.s).RevertOperation(opID)
	require.ErrorContains(t, err, "already been reverted")
	require.Nil(t, carryBook(t, f, survivor).AuthorID)
	require.Empty(t, junction(t, f, survivor))
}

// resumedAcrossOperations sets up the real shape of a resumed carry: an older
// run's two-step row (the list written, the primary not) under one operation, and
// the resume, a SEPARATE apply run with its own operation, writing the primary
// alone as a one-commit row whose snapshot list is already the carry's list.
func resumedAcrossOperations(t *testing.T, f *fragFixture, opOld, opResume string) (survivor string, a carryAuthors) {
	t.Helper()
	_, survivor, others := carrySet(t, f)
	a = seedCarryAuthors(t, f)
	setCredits(t, f, others[0], a.dick, narrowCredit(a.dick, "author"))
	after := []database.BookAuthor{{BookID: survivor, AuthorID: a.dick, Role: "author", Position: 0}}
	oldTwoStepAuthorRow(t, f.fragWriter(t, opOld), survivor, after, a.dick)
	require.NoError(t, f.s.SetBookAuthors(survivor, after))
	require.Nil(t, carryBook(t, f, survivor).AuthorID, "the older run was cut off before the primary")

	steps, err := carryOntoSurvivor(f.carryStore(), f.fragWriter(t, opResume), f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.Equal(t, 1, steps, "the resume writes the primary")
	require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID)

	oldRows := carryChanges(t, f, opOld, survivor, undo.ChangeTypeMergeCarryAuthor)
	require.Len(t, oldRows, 1, "the older run's row stays under its own operation")
	_, om, err := undo.DecodeMergeCarryAuthor(oldRows[0])
	require.NoError(t, err)
	require.False(t, om.OneCommit(), "premise: the older row is the two-step shape")
	newRows := carryChanges(t, f, opResume, survivor, undo.ChangeTypeMergeCarryAuthor)
	require.Len(t, newRows, 1, "the resume journals its own row under its own operation")
	_, nm, err := undo.DecodeMergeCarryAuthor(newRows[0])
	require.NoError(t, err)
	require.True(t, nm.OneCommit(), "premise: the resume's row is the one-commit shape")
	return survivor, a
}

// A resume is its own apply run, so its row sits under a different operation id
// from the older two-step row it finished, and nothing orders reverts across
// operations. Oldest first (the older two-step revert takes the list AND the
// primary back, then the resume's row finds the primary already at its snapshot)
// must not leave the resume's operation failing on every later run with "credits
// changed since the merge author carry" for a book that is already correct.
// Newest first stays clean too. Repeating either revert changes nothing.
func TestFragmentMergeCarry_ResumeAcrossOperationsRevertsInEitherOrder(t *testing.T) {
	const opOld, opResume = "op-old-run", "op-resume-run"
	for _, tc := range []struct {
		name  string
		order []string
	}{
		{"oldest first", []string{opOld, opResume}},
		{"newest first", []string{opResume, opOld}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newFragFixture(t)
			survivor, _ := resumedAcrossOperations(t, f, opOld, opResume)

			for _, op := range tc.order {
				rr, err := audiobooks.NewRevertService(f.s).RevertOperation(op)
				require.NoError(t, err, op)
				require.Zero(t, rr.Failed, "%s: %+v", op, rr)
				require.Equal(t, 1, rr.Restored, "%s: %+v", op, rr)
			}
			require.Nil(t, carryBook(t, f, survivor).AuthorID, "the primary is back to none")
			require.Empty(t, junction(t, f, survivor), "and the list is back to what the survivor had before any carry")

			// A repeat is idempotent: every row is already marked reverted.
			for _, op := range tc.order {
				_, err := audiobooks.NewRevertService(f.s).RevertOperation(op)
				require.ErrorContains(t, err, "already been reverted", op)
			}
			require.Nil(t, carryBook(t, f, survivor).AuthorID)
			require.Empty(t, junction(t, f, survivor))
		})
	}
}

// The accepted side effect of reading a restored primary as "nothing to take
// back": a survivor whose list already was the carry's list, whose primary a user
// then set back by hand and whose list they then edited, is classed as restored
// instead of refused. Nothing is written (the primary and the edited list stand),
// and the row is marked reverted, so a second run reports it done. A primary
// that is neither the carry's nor the snapshot's is still refused (see
// TestFragmentMergeCarry_PrimaryOnlyCarryReverts).
func TestFragmentMergeCarry_PrimarySetBackByHandThenListEditedIsSkipped(t *testing.T) {
	f := newFragFixture(t)
	const opID = "op-hand-then-list"
	survivor, a, _, _ := primaryOnlyCarry(t, f, opID, func(a carryAuthors) *int { p := a.placeholder; return &p })
	f.setAuthor(t, survivor, a.placeholder)
	edited := []database.BookAuthor{
		{BookID: survivor, AuthorID: a.dick, Role: "author", Position: 0},
		{BookID: survivor, AuthorID: a.barbara, Role: "co-author", Position: 1}}
	require.NoError(t, f.s.SetBookAuthors(survivor, edited))
	before := carryBook(t, f, survivor)

	rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	require.Equal(t, 1, rr.Restored, "%+v", rr)
	after := carryBook(t, f, survivor)
	require.Equal(t, a.placeholder, *after.AuthorID, "the primary stands")
	require.Equal(t, before.UpdatedAt, after.UpdatedAt, "the book row was not written")
	require.True(t, undo.SameJunction(edited, junction(t, f, survivor)), "the edited list stands")

	_, err = audiobooks.NewRevertService(f.s).RevertOperation(opID)
	require.ErrorContains(t, err, "already been reverted")
}

// NIT 1. The plan and the apply judge "the survivor's list already is the
// carry's list" the same way: the same people, in the same roles and positions
// (undo.SameJunction), not the same names. A survivor that credits the carried
// author by name but not as the carry would write it (another role, an extra
// co-author, a second author row for the same person) is left alone by the apply,
// so the preview must not promise an author for it; one that credits exactly the
// carry's list has only its primary left, and the preview says so.
func TestFragmentMergeCarry_PlanAndApplyAgreeOnAListThatIsAlreadyTheTarget(t *testing.T) {
	type tcase struct {
		name    string
		credits func(a carryAuthors, dickTwin int) []database.BookAuthor
		carried bool
	}
	cases := []tcase{
		{"exactly the target", func(a carryAuthors, _ int) []database.BookAuthor {
			return []database.BookAuthor{{AuthorID: a.dick, Role: "author", Position: 0}}
		}, true},
		{"same author, another role", func(a carryAuthors, _ int) []database.BookAuthor {
			return []database.BookAuthor{{AuthorID: a.dick, Role: "co-author", Position: 0}}
		}, false},
		{"target plus an extra co-author", func(a carryAuthors, _ int) []database.BookAuthor {
			return []database.BookAuthor{{AuthorID: a.dick, Role: "author", Position: 0}, {AuthorID: a.barbara, Role: "co-author", Position: 1}}
		}, false},
		{"a second author row for the same person", func(a carryAuthors, twin int) []database.BookAuthor {
			return []database.BookAuthor{{AuthorID: twin, Role: "author", Position: 0}}
		}, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newFragFixture(t)
			rowID, survivor, others := carrySet(t, f)
			a := seedCarryAuthors(t, f)
			twin := f.authorID(t, "Grayson, Dick")
			if tc.name == "a second author row for the same person" {
				require.NotEqual(t, a.dick, twin, "premise: the store keeps the spelling variant as its own author row")
			}
			setCredits(t, f, others[0], a.dick, narrowCredit(a.dick, "author"))
			// Something else to carry, so the row is applicable whatever the author does.
			carryModify(t, f, others[1], func(b *database.Book) { b.AddedAt = &carryEarly })
			setCredits(t, f, survivor, a.placeholder, tc.credits(a, twin)...)

			r := findRow(t, f.plan(t, "op-plan"), rowID)
			require.True(t, r.Applicable(), "%s: %s", r.Skipped, r.SkipReason)
			promised := strings.Contains(r.Proposed["carry"], "author")
			out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
			require.Equal(t, 1, out.Applied, "%+v", out.Rows)
			wrote := len(carryChanges(t, f, "op-apply", survivor, undo.ChangeTypeMergeCarryAuthor)) == 1

			require.Equal(t, tc.carried, promised, "preview %q", r.Proposed["carry"])
			require.Equal(t, promised, wrote, "the preview and the apply disagree (preview %q)", r.Proposed["carry"])
			if tc.carried {
				require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID)
			} else {
				require.Equal(t, a.placeholder, *carryBook(t, f, survivor).AuthorID, "nothing was written for the author")
			}
		})
	}
}

// NIT 2. The narrator revert is one commit, as the carry was: one
// ModifyBookCredits write, no separate junction write and no separate column
// write, and the column's history row is recorded (a column-only restore
// records one).
func TestFragmentMergeCarry_NarratorRevertIsOneCommit(t *testing.T) {
	f := newFragFixture(t)
	const opID = "op-narr-one-commit"
	survivor := carryAlfred(t, f, opID)
	require.Len(t, narratorRows(t, f, survivor), 1)

	cs := &countStore{Store: f.s}
	rr, err := audiobooks.NewRevertService(cs).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	require.Equal(t, 1, cs.n("ModifyBookCredits"), "the column and the junction go back in one commit")
	for _, m := range []string{"ModifyBook", "ModifyBookNarrators", "SetBookNarrators", "ModifyBookAuthors", "SetBookAuthors"} {
		require.Zero(t, cs.n(m), "%s: no second write beside the one commit", m)
	}
	require.True(t, carryBook(t, f, survivor).Narrator == nil || *carryBook(t, f, survivor).Narrator == "")
	require.Empty(t, narratorRows(t, f, survivor))

	hist, err := f.s.GetBookChangeHistory(survivor, 1<<20)
	require.NoError(t, err)
	found := false
	for _, h := range hist {
		if h.Source == audiobooks.RevertHistorySource && h.BatchID == opID && h.Field == "narrator" {
			found = true
		}
	}
	require.True(t, found, "the restored narrator column has its history row")
}

// NIT 2 (both halves under the lock). A column edited after the revert started
// and before its commit is judged by the commit: refused as a later change with
// neither half written, the carried junction included.
func TestFragmentMergeCarry_NarratorRevertChecksTheColumnInsideTheCommit(t *testing.T) {
	f := newFragFixture(t)
	const opID = "op-narr-col-race"
	survivor := carryAlfred(t, f, opID)
	hooked := 0
	store := commitHookStore{Store: f.s, hook: func() {
		hooked++
		// ModifyBookCredits runs no column-to-junction sync, so only the column moves.
		m, ok := database.AsCapability[database.BookCreditsModifier](f.s)
		require.True(t, ok)
		_, _, err := m.ModifyBookCredits(survivor, func(b *database.Book, _ *database.BookCreditsEdit) error {
			b.Narrator = carryStr("Lucius Fox")
			return nil
		})
		require.NoError(t, err)
	}}

	rr, err := audiobooks.NewRevertService(store).RevertOperation(opID)
	require.ErrorContains(t, err, "narrator changed since")
	require.NotZero(t, rr.Failed)
	require.Equal(t, 1, hooked)
	require.Equal(t, "Lucius Fox", *carryBook(t, f, survivor).Narrator, "the edited column stands")
	require.Len(t, narratorRows(t, f, survivor), 1, "and the carried junction was not taken back without its column")
}

// NIT 3. The author is carried before the narrator, so the narrator credit is
// resolved against the survivor's authors as they stand with the carry: an
// author-narrator pair ("Dick Grayson, Alfred Pennyworth") leaves only the
// narrator in the junction, as the store's own sync would, not the carried
// author beside him. The column keeps the credit as the sources wrote it, and
// the operation revert takes everything back.
func TestFragmentMergeCarry_CarriedAuthorIsNotAlsoLeftAsANarrator(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	dick := f.authorID(t, "Dick Grayson")
	setCredits(t, f, others[0], dick, narrowCredit(dick, "author"))
	carryModify(t, f, others[1], func(b *database.Book) { b.Narrator = carryStr("Dick Grayson, Alfred Pennyworth") })
	const opID = "op-author-first"
	steps, err := carryOntoSurvivor(f.s, f.fragWriter(t, opID), f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.Equal(t, 2, steps, "the author and the narrator")
	require.Equal(t, dick, *carryBook(t, f, survivor).AuthorID)
	require.Equal(t, "Dick Grayson, Alfred Pennyworth", *carryBook(t, f, survivor).Narrator)

	rows := narratorRows(t, f, survivor)
	require.Len(t, rows, 1, "the carried author is not also a narrator")
	n, err := f.s.GetNarratorByID(rows[0].NarratorID)
	require.NoError(t, err)
	require.Equal(t, "Alfred Pennyworth", n.Name)

	rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	require.Nil(t, carryBook(t, f, survivor).AuthorID)
	require.Empty(t, junction(t, f, survivor))
	require.Empty(t, narratorRows(t, f, survivor))
	require.True(t, carryBook(t, f, survivor).Narrator == nil || *carryBook(t, f, survivor).Narrator == "")
}

// file: internal/plugins/maintenance/fragment_merge_carry_commit_test.go
// version: 1.0.0
// guid: d4a7c1f2-6b39-4e85-9a0d-2c8f5e1b7a63
// last-edited: 2026-12-04

package maintenance

import (
	"encoding/json"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// countStore counts the store writes a carry makes, by method, so a test can say
// "this took ONE commit". It unwraps so capability lookups see the real store.
type countStore struct {
	database.Store
	mu    sync.Mutex
	calls map[string]int
}

func (s *countStore) Unwrap() database.Store { return s.Store }

func (s *countStore) n(name string) int {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.calls[name]
}

func (s *countStore) bump(name string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.calls == nil {
		s.calls = map[string]int{}
	}
	s.calls[name]++
}

func (s *countStore) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	s.bump("ModifyBook")
	return s.Store.ModifyBook(id, fn)
}

func (s *countStore) SetBookAuthors(id string, a []database.BookAuthor) error {
	s.bump("SetBookAuthors")
	return s.Store.SetBookAuthors(id, a)
}

func (s *countStore) ModifyBookAuthors(id string, fn func([]database.BookAuthor) ([]database.BookAuthor, error)) ([]database.BookAuthor, error) {
	s.bump("ModifyBookAuthors")
	return s.Store.ModifyBookAuthors(id, fn)
}

func (s *countStore) SetBookNarrators(id string, n []database.BookNarrator) error {
	s.bump("SetBookNarrators")
	return s.Store.SetBookNarrators(id, n)
}

func (s *countStore) ModifyBookNarrators(id string, fn func([]database.BookNarrator) ([]database.BookNarrator, error)) ([]database.BookNarrator, error) {
	s.bump("ModifyBookNarrators")
	m, ok := database.AsCapability[database.BookCreditsModifier](s.Store)
	if !ok {
		return nil, database.ErrBookCreditsUnsupported
	}
	return m.ModifyBookNarrators(id, fn)
}

func (s *countStore) ModifyBookCredits(id string, fn func(*database.Book, *database.BookCreditsEdit) error) (*database.Book, database.BookCreditsEdit, error) {
	s.bump("ModifyBookCredits")
	m, ok := database.AsCapability[database.BookCreditsModifier](s.Store)
	if !ok {
		return nil, database.BookCreditsEdit{}, database.ErrBookCreditsUnsupported
	}
	return m.ModifyBookCredits(id, fn)
}

// revertHookStore runs hook just before the revert's junction write
// (ModifyBookNarrators), the window where a narrator can be credited between the
// revert's reads and its write.
type revertHookStore struct {
	database.Store
	hook func()
}

func (s revertHookStore) Unwrap() database.Store { return s.Store }

func (s revertHookStore) ModifyBookNarrators(id string, fn func([]database.BookNarrator) ([]database.BookNarrator, error)) ([]database.BookNarrator, error) {
	if s.hook != nil {
		s.hook()
	}
	m, ok := database.AsCapability[database.BookCreditsModifier](s.Store)
	if !ok {
		return nil, database.ErrBookCreditsUnsupported
	}
	return m.ModifyBookNarrators(id, fn)
}

// narrowCredit builds a credit row.
func narrowCredit(id int, role string) database.BookAuthor {
	return database.BookAuthor{AuthorID: id, Role: role}
}

// ITEM 4. The author carry and the narrator carry are ONE store commit each
// (ModifyBookCredits: the row and both lists together). No separate junction or
// primary write is made, so there is no half-applied survivor to finish, and the
// journal rows say which shape wrote them.
func TestFragmentMergeCarry_AuthorAndNarratorAreOneCommitEach(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	a := seedCarryAuthors(t, f)
	setCredits(t, f, others[0], a.dick, narrowCredit(a.dick, "author"), narrowCredit(a.barbara, "co-author"))
	carryModify(t, f, others[1], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })

	cs := &countStore{Store: f.s}
	const opID = "op-one-commit"
	steps, err := carryOntoSurvivor(cs, f.writerOn(t, cs, opID), f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.Equal(t, 2, steps, "the narrator and the author")
	require.Equal(t, 2, cs.n("ModifyBookCredits"), "one commit per carried credit")
	for _, m := range []string{"ModifyBook", "SetBookAuthors", "ModifyBookAuthors", "SetBookNarrators", "ModifyBookNarrators"} {
		require.Zero(t, cs.n(m), "%s: no second write beside the one commit", m)
	}
	require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID)
	require.Len(t, junction(t, f, survivor), 2)
	require.Equal(t, "Alfred Pennyworth", *carryBook(t, f, survivor).Narrator)
	require.Len(t, narratorRows(t, f, survivor), 1)

	rows := carryChanges(t, f, opID, survivor, undo.ChangeTypeMergeCarryAuthor)
	require.Len(t, rows, 1)
	_, move, err := undo.DecodeMergeCarryAuthor(rows[0])
	require.NoError(t, err)
	require.True(t, move.OneCommit(), "a one-commit row names which snapshot authors were live")
	nrows := carryChanges(t, f, opID, survivor, undo.ChangeTypeMergeCarryNarrator)
	require.Len(t, nrows, 1)
	_, nmove, err := undo.DecodeMergeCarryNarrator(nrows[0])
	require.NoError(t, err)
	require.NotNil(t, nmove.NarratorsAfter, "the narrator row journals the junction it wrote")

	// And the operation revert takes both back.
	rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	require.Nil(t, carryBook(t, f, survivor).AuthorID)
	require.Empty(t, junction(t, f, survivor))
	require.Empty(t, narratorRows(t, f, survivor))
}

// ITEM 4 (author half of the race). A survivor given a real author between the
// carry's reads and its commit keeps it: the commit decides on the row it is
// handed under the stripes and writes nothing. The two things it looks at are
// each their own case: a real PRIMARY, and a real CREDIT row behind a primary
// that is still missing (the carry would replace the list and drop it).
func TestFragmentMergeCarry_AuthorCreditedMidCarryIsNotOverwritten(t *testing.T) {
	run := func(t *testing.T, land func(f *fragFixture, survivor string, a carryAuthors)) {
		f := newFragFixture(t)
		_, survivor, others := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		setCredits(t, f, others[0], a.dick, narrowCredit(a.dick, "author"))
		hooked := 0
		store := commitHookStore{Store: f.s, hook: func() { hooked++; land(f, survivor, a) }}
		const opID = "op-author-race"
		steps, err := carryOntoSurvivor(store, f.writerOn(t, store, opID), f.root, f.path(carryDir), survivor, others)
		require.NoError(t, err)
		require.Zero(t, steps)
		require.Equal(t, 1, hooked)
		require.Empty(t, carryChanges(t, f, opID, survivor, undo.ChangeTypeMergeCarryAuthor), "nothing journaled")
		require.NotEqual(t, a.dick, carryAuthorOf(t, f, survivor), "the carried author was not written")
	}
	t.Run("a real primary lands", func(t *testing.T) {
		run(t, func(f *fragFixture, survivor string, a carryAuthors) {
			f.setAuthor(t, survivor, a.barbara)
		})
	})
	t.Run("a real credit lands", func(t *testing.T) {
		run(t, func(f *fragFixture, survivor string, a carryAuthors) {
			require.NoError(t, f.s.SetBookAuthors(survivor, []database.BookAuthor{{BookID: survivor, AuthorID: a.barbara, Role: "author"}}))
		})
	})
}

// carryAuthorOf is the survivor's primary author id, or 0 when it has none; the
// junction's first row stands in when the primary is unset.
func carryAuthorOf(t *testing.T, f *fragFixture, id string) int {
	t.Helper()
	if b := carryBook(t, f, id); b.AuthorID != nil {
		return *b.AuthorID
	}
	if rows := junction(t, f, id); len(rows) > 0 {
		return rows[0].AuthorID
	}
	return 0
}

// ITEM 7. The primary the undo row snapshots is the one under the lock, never
// one read before it: a primary changed between the old pre-lock read point and
// the commit's callback is what the row names, so the revert puts THAT back.
func TestFragmentMergeCarry_PrimaryBeforeIsReadInsideTheLock(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	a := seedCarryAuthors(t, f)
	setCredits(t, f, others[0], a.dick, narrowCredit(a.dick, "author"))
	unknown := 987002 // a primary that names no author row: the carry treats it as no author
	require.Nil(t, carryBook(t, f, survivor).AuthorID, "no primary when the carry first looks")
	hooked := 0
	store := commitHookStore{Store: f.s, hook: func() {
		hooked++
		carryModify(t, f, survivor, func(b *database.Book) { b.AuthorID = &unknown })
	}}
	const opID = "op-primary-in-lock"
	steps, err := carryOntoSurvivor(store, f.writerOn(t, store, opID), f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.Equal(t, 1, steps)
	require.Equal(t, 1, hooked)
	require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID)

	rows := carryChanges(t, f, opID, survivor, undo.ChangeTypeMergeCarryAuthor)
	require.Len(t, rows, 1)
	snap, _, err := undo.DecodeMergeCarryAuthor(rows[0])
	require.NoError(t, err)
	require.NotNil(t, snap.AuthorID, "the snapshot names the primary the commit replaced")
	require.Equal(t, unknown, *snap.AuthorID)

	rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
	require.NoError(t, err)
	require.Zero(t, rr.Failed, "%+v", rr)
	require.Equal(t, unknown, *carryBook(t, f, survivor).AuthorID, "the revert restores what the commit replaced")
}

// ITEM 3. A survivor whose primary author id was ALREADY dangling when the carry
// ran takes the carry, and the revert restores that dangling id instead of
// refusing forever: the row journals which snapshot authors were live at carry
// time and the revert checks only those. A row with no such field (written by the
// older carry) keeps checking every snapshot author, as it always did.
func TestFragmentMergeCarry_DanglingPrimaryDoesNotBlockTheRevert(t *testing.T) {
	const ghost = 987001
	t.Run("one-commit row", func(t *testing.T) {
		f := newFragFixture(t)
		_, survivor, others := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		carryModify(t, f, survivor, func(b *database.Book) { id := ghost; b.AuthorID = &id })
		setCredits(t, f, others[0], a.dick, narrowCredit(a.dick, "author"))
		const opID = "op-ghost"
		steps, err := carryOntoSurvivor(f.carryStore(), f.fragWriter(t, opID), f.root, f.path(carryDir), survivor, others)
		require.NoError(t, err)
		require.Equal(t, 1, steps, "a dangling primary is no author: the carry fills it")
		require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID)

		rows := carryChanges(t, f, opID, survivor, undo.ChangeTypeMergeCarryAuthor)
		require.Len(t, rows, 1)
		_, move, err := undo.DecodeMergeCarryAuthor(rows[0])
		require.NoError(t, err)
		require.NotNil(t, move.SnapshotLive)
		require.NotContains(t, *move.SnapshotLive, ghost, "the dangling primary was not live at carry time")
		require.False(t, move.SnapshotAuthorMustBeLive(ghost))

		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.NoError(t, err)
		require.Zero(t, rr.Failed, "the revert must not refuse for an author that was never live: %+v", rr)
		require.Equal(t, ghost, *carryBook(t, f, survivor).AuthorID, "the dangling id it was")
		require.Empty(t, junction(t, f, survivor))
	})
	t.Run("a row without the field checks every snapshot author", func(t *testing.T) {
		f := newFragFixture(t)
		_, survivor, _ := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		const opID = "op-ghost-old"
		id := ghost
		snap, err := json.Marshal(undo.TitleRelinkCreditsSnapshot{AuthorID: &id, Credits: []database.BookAuthor{}})
		require.NoError(t, err)
		after := []database.BookAuthor{{BookID: survivor, AuthorID: a.dick, Role: "author"}}
		dick := a.dick
		move, err := json.Marshal(undo.MergeCarryAuthorMove{IntoAuthorID: dick, CreditsAfter: &after, PrimaryAfter: &dick})
		require.NoError(t, err)
		require.NoError(t, f.fragWriter(t, opID).RecordChange(survivor, repairsEntry(undo.ChangeTypeMergeCarryAuthor, "book_authors", string(snap), string(move))))
		require.NoError(t, f.s.SetBookAuthors(survivor, after))
		f.setAuthor(t, survivor, a.dick)

		var m undo.MergeCarryAuthorMove
		require.NoError(t, json.Unmarshal(move, &m))
		require.True(t, m.SnapshotAuthorMustBeLive(ghost), "an absent field is today's behaviour")
		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.ErrorContains(t, err, "is not restored")
		require.NotZero(t, rr.Failed)
		require.Equal(t, a.dick, *carryBook(t, f, survivor).AuthorID, "nothing was written")
	})
}

func repairsEntry(changeType, field, old, new string) repairs.UndoEntry {
	return repairs.UndoEntry{ChangeType: changeType, Field: field, Old: old, New: new}
}

// carryAlfred runs the narrator carry (Alfred Pennyworth, from a sibling) onto the
// survivor under opID and returns the survivor.
func carryAlfred(t *testing.T, f *fragFixture, opID string) (survivor string) {
	t.Helper()
	_, survivor, others := carrySet(t, f)
	carryModify(t, f, others[0], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
	steps, err := carryOntoSurvivor(f.s, f.fragWriter(t, opID), f.root, f.path(carryDir), survivor, others)
	require.NoError(t, err)
	require.Equal(t, 1, steps)
	return survivor
}

// ITEM 2. The narrator revert's junction check and write are one step under the
// book_narrators stripe (ModifyBookNarrators): a narrator credited AFTER the
// revert read the junction and BEFORE it wrote is judged by the write itself,
// refused as a later change, never wiped.
func TestFragmentMergeCarry_NarratorRevertChecksInsideTheLock(t *testing.T) {
	f := newFragFixture(t)
	const opID = "op-narr-revert-race"
	survivor := carryAlfred(t, f, opID)
	lucius, err := f.s.CreateNarrator("Lucius Fox")
	require.NoError(t, err)
	hooked := 0
	store := revertHookStore{Store: f.s, hook: func() {
		hooked++
		rows := append(narratorRows(t, f, survivor), database.BookNarrator{BookID: survivor, NarratorID: lucius.ID, Role: "co-narrator", Position: 1})
		require.NoError(t, f.s.SetBookNarrators(survivor, rows))
	}}

	rr, err := audiobooks.NewRevertService(store).RevertOperation(opID)
	require.ErrorContains(t, err, "narrators changed since")
	require.NotZero(t, rr.Failed)
	require.Equal(t, 1, hooked, "the narrator landed inside the revert's window")
	require.Len(t, narratorRows(t, f, survivor), 2, "the narrator credited meanwhile was not wiped")
	require.Equal(t, "Alfred Pennyworth", *carryBook(t, f, survivor).Narrator, "and the column was not touched")
}

// ITEM 8. A column already back at the snapshot (reverted by hand, or by a
// metadata_update row) does not make the revert a no-op: the carried junction is
// still there, so it is judged and restored, and the row is not counted restored
// while it stands. A junction that is neither the snapshot's nor the carry's is
// refused.
func TestFragmentMergeCarry_NarratorRevertWithColumnAlreadyBackStillRestoresJunction(t *testing.T) {
	clearColumn := func(t *testing.T, f *fragFixture, survivor string) {
		t.Helper()
		// ModifyBookCredits does not run the column-to-junction sync, so the
		// carried junction really is left in place.
		m, ok := database.AsCapability[database.BookCreditsModifier](f.s)
		require.True(t, ok)
		_, _, err := m.ModifyBookCredits(survivor, func(b *database.Book, _ *database.BookCreditsEdit) error {
			b.Narrator = nil
			return nil
		})
		require.NoError(t, err)
		require.Len(t, narratorRows(t, f, survivor), 1, "precondition: the carried junction remains")
	}
	t.Run("junction restored", func(t *testing.T) {
		f := newFragFixture(t)
		const opID = "op-col-back"
		survivor := carryAlfred(t, f, opID)
		clearColumn(t, f, survivor)

		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.NoError(t, err)
		require.Zero(t, rr.Failed, "%+v", rr)
		require.Empty(t, narratorRows(t, f, survivor), "the carried junction was taken back, not counted as restored while it stood")
	})
	t.Run("a junction that is neither is refused", func(t *testing.T) {
		f := newFragFixture(t)
		const opID = "op-col-back-2"
		survivor := carryAlfred(t, f, opID)
		clearColumn(t, f, survivor)
		lucius, err := f.s.CreateNarrator("Lucius Fox")
		require.NoError(t, err)
		require.NoError(t, f.s.SetBookNarrators(survivor, append(narratorRows(t, f, survivor),
			database.BookNarrator{BookID: survivor, NarratorID: lucius.ID, Role: "co-narrator", Position: 1})))

		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.ErrorContains(t, err, "narrators changed since")
		require.NotZero(t, rr.Failed)
		require.Len(t, narratorRows(t, f, survivor), 2, "nothing was written")
	})
}

// ITEM 4 (old rows). A narrator row written before the carry journaled the
// junction it wrote (no NarratorsAfter: the store derived the junction after the
// column write) still reverts, judged by the carried credit's people, and still
// refuses a narrator the credit does not name.
func TestFragmentMergeCarry_OldNarratorRowsStillRevert(t *testing.T) {
	seed := func(t *testing.T, opID string) (*fragFixture, string, *database.Narrator) {
		t.Helper()
		f := newFragFixture(t)
		_, survivor, _ := carrySet(t, f)
		alfred, err := f.s.CreateNarrator("Alfred Pennyworth")
		require.NoError(t, err)
		before, err := json.Marshal(undo.MergeCarryNarratorBefore{Narrator: "", Narrators: &[]database.BookNarrator{}})
		require.NoError(t, err)
		move, err := json.Marshal(undo.MergeCarryNarratorMove{Narrator: "Alfred Pennyworth"})
		require.NoError(t, err)
		require.NoError(t, f.fragWriter(t, opID).RecordChange(survivor, repairsEntry(undo.ChangeTypeMergeCarryNarrator, "narrator", string(before), string(move))))
		carryModify(t, f, survivor, func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
		require.NoError(t, f.s.SetBookNarrators(survivor, []database.BookNarrator{{BookID: survivor, NarratorID: alfred.ID, Role: "narrator"}}))
		return f, survivor, alfred
	}
	t.Run("restored", func(t *testing.T) {
		const opID = "op-old-narr"
		f, survivor, _ := seed(t, opID)
		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.NoError(t, err)
		require.Zero(t, rr.Failed, "%+v", rr)
		require.True(t, carryBook(t, f, survivor).Narrator == nil || *carryBook(t, f, survivor).Narrator == "")
		require.Empty(t, narratorRows(t, f, survivor))
	})
	t.Run("a narrator the credit does not name is refused", func(t *testing.T) {
		const opID = "op-old-narr-2"
		f, survivor, alfred := seed(t, opID)
		lucius, err := f.s.CreateNarrator("Lucius Fox")
		require.NoError(t, err)
		require.NoError(t, f.s.SetBookNarrators(survivor, []database.BookNarrator{
			{BookID: survivor, NarratorID: alfred.ID, Role: "narrator"},
			{BookID: survivor, NarratorID: lucius.ID, Role: "co-narrator", Position: 1}}))
		rr, err := audiobooks.NewRevertService(f.s).RevertOperation(opID)
		require.ErrorContains(t, err, "narrators changed since")
		require.NotZero(t, rr.Failed)
		require.Len(t, narratorRows(t, f, survivor), 2)
	})
}

// ITEM 4 (narrator commit failure). A commit that is refused writes neither the
// column nor the junction, and journals nothing: there is no state with the
// column carried and the junction not.
func TestFragmentMergeCarry_NarratorCommitFailureWritesNeitherHalf(t *testing.T) {
	f := newFragFixture(t)
	_, survivor, others := carrySet(t, f)
	carryModify(t, f, others[0], func(b *database.Book) { b.Narrator = carryStr("Alfred Pennyworth") })
	store := commitHookStore{Store: f.s, fail: database.ErrBookCreditsUnsupported}
	const opID = "op-narr-fail"
	_, err := carryOntoSurvivor(store, f.writerOn(t, store, opID), f.root, f.path(carryDir), survivor, others)
	require.Error(t, err)
	require.True(t, carryBook(t, f, survivor).Narrator == nil || *carryBook(t, f, survivor).Narrator == "")
	require.Empty(t, narratorRows(t, f, survivor))
	require.Empty(t, carryChanges(t, f, opID, survivor, undo.ChangeTypeMergeCarryNarrator))
}

// ITEM 5. Credit lists are compared name by name, never as one joined string: a
// "Surname, Given" name must not be cut in two by the list's own separator. A
// source crediting {"Wayne, Bruce"} is covered by one crediting
// {"Wayne, Bruce", "Dick Grayson"}: the longer list is carried, and the row is
// not held as skipped_fill_conflict.
func TestFragmentMergeCarry_SurnameFirstCreditIsCoveredByTheLongerList(t *testing.T) {
	require.True(t, creditCovers([]string{"Wayne, Bruce", "Dick Grayson"}, []string{"Wayne, Bruce"}))
	require.False(t, creditCovers([]string{"Wayne, Bruce"}, []string{"Wayne, Bruce", "Dick Grayson"}))
	best, ok := mostCompleteCredit([][]string{{"Wayne, Bruce"}, {"Wayne, Bruce", "Dick Grayson"}})
	require.True(t, ok, "the longer list covers the shorter")
	require.Equal(t, 1, best)

	f := newFragFixture(t)
	rowID, survivor, others := carrySet(t, f)
	wayne, dick := f.authorID(t, "Wayne, Bruce"), f.authorID(t, "Dick Grayson")
	setCredits(t, f, others[0], wayne, narrowCredit(wayne, "author"))
	setCredits(t, f, others[1], wayne, narrowCredit(wayne, "author"), narrowCredit(dick, "co-author"))
	r := findRow(t, f.plan(t, "op-plan"), rowID)
	require.True(t, r.Applicable(), "not a conflict: %s: %s", r.Skipped, r.SkipReason)
	out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)
	got := junction(t, f, survivor)
	require.Len(t, got, 2, "the co-author is carried")
	require.Equal(t, []int{wayne, dick}, []int{got[0].AuthorID, got[1].AuthorID})
}

// ITEM 6. A placeholder credit ("Unknown") names no one: it is left out of the
// list a source is judged by, so it neither causes a false conflict nor is
// copied onto the survivor.
func TestFragmentMergeCarry_PlaceholderCreditsAreFilteredOnBothSides(t *testing.T) {
	t.Run("not a false conflict", func(t *testing.T) {
		f := newFragFixture(t)
		rowID, survivor, others := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		setCredits(t, f, others[0], a.dick, narrowCredit(a.dick, "author"), narrowCredit(a.placeholder, "co-author"))
		setCredits(t, f, others[1], a.dick, narrowCredit(a.dick, "author"), narrowCredit(a.barbara, "co-author"))
		r := findRow(t, f.plan(t, "op-plan"), rowID)
		require.True(t, r.Applicable(), "the placeholder is no co-author: %s: %s", r.Skipped, r.SkipReason)
		out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
		require.Equal(t, 1, out.Applied, "%+v", out.Rows)
		got := junction(t, f, survivor)
		require.Len(t, got, 2)
		require.Equal(t, []int{a.dick, a.barbara}, []int{got[0].AuthorID, got[1].AuthorID})
	})
	t.Run("not copied", func(t *testing.T) {
		f := newFragFixture(t)
		rowID, survivor, others := carrySet(t, f)
		a := seedCarryAuthors(t, f)
		setCredits(t, f, others[0], a.dick, narrowCredit(a.dick, "author"), narrowCredit(a.placeholder, "co-author"))
		out := f.apply(t, "op-plan", "op-apply", []string{rowID}, nil)
		require.Equal(t, 1, out.Applied, "%+v", out.Rows)
		got := junction(t, f, survivor)
		require.Len(t, got, 1, "the placeholder credit is not carried")
		require.Equal(t, a.dick, got[0].AuthorID)
		require.Zero(t, got[0].Position)
	})
}

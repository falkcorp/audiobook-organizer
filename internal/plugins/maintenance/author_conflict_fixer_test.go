// file: internal/plugins/maintenance/author_conflict_fixer_test.go
// guid: 83995933-9c87-4410-b401-cecaae533f3d

package maintenance

import (
	"context"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

const conflictTestOpID = "op-conflict-apply"

// conflictLib is a real Pebble library for the author-conflict fixer.
type conflictLib struct {
	t     *testing.T
	store *database.PebbleStore
	fixer *authorConflictFixer
}

func newConflictLib(t *testing.T) *conflictLib {
	st := newRepairPebble(t)
	return &conflictLib{t: t, store: st,
		fixer: newAuthorConflictFixer(&Plugin{deps: fakeDeps{store: st}, standDownWait: noWait})}
}

func (l *conflictLib) author(name string, asins ...string) int {
	l.t.Helper()
	a := repairAuthor(l.t, l.store, name)
	for _, asin := range asins {
		_, err := l.store.AddAuthorASIN(a.ID, asin)
		require.NoError(l.t, err)
	}
	return a.ID
}

// twin creates a second live record of a name another record already has.
func (l *conflictLib) twin(name, placeholder string) int {
	l.t.Helper()
	id := l.author(placeholder)
	require.NoError(l.t, l.store.UpdateAuthorName(id, name))
	return id
}

// book seeds a legacy-shaped book: AuthorID, the snapshot on the row and the
// credit list exactly as given, and one file whose artist tag is tag.
func (l *conflictLib) book(id string, authorID, snapshot int, tag string, joins ...int) {
	l.t.Helper()
	repairBook(l.t, l.store, id, &authorID, joins...)
	if snapshot != 0 {
		a, err := l.store.GetAuthorByID(snapshot)
		require.NoError(l.t, err)
		_, err = l.store.ModifyBook(id, func(b *database.Book) error { b.Author = a; return nil })
		require.NoError(l.t, err)
	}
	f := &database.BookFile{BookID: id, FilePath: "/lib/" + id + ".m4b", Format: "m4b"}
	if tag != "" {
		f.RawTags = database.NewFileTags(map[string]string{"artist": tag})
	}
	require.NoError(l.t, l.store.CreateBookFile(f))
}

func (l *conflictLib) plan() (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	res, err := repairs.RunPlan(context.Background(), l.fixer, nil, repairs.PlanDeps{Guard: l.store}, &fakeReporter{})
	require.NoError(l.t, err)
	stored := roundTripPlan(l.t, res)
	rows := map[string]repairs.Row{}
	for _, r := range stored.Rows {
		rows[r.RowID] = r
	}
	return &stored, rows
}

func (l *conflictLib) apply(plan *repairs.PlanResult, ids ...string) *repairs.ApplyResult {
	l.t.Helper()
	w := repairs.NewWriter(l.store, l.store, l.fixer.ID(), "bulk_update", "repairs-").
		WithJournal(l.store, l.store, conflictTestOpID).WithCredits(l.store).WithFieldStates(l.store)
	res, err := repairs.RunApply(context.Background(), l.fixer, plan, "op-conflict-plan", ids, false,
		repairs.ApplyDeps{Guard: l.store, Writer: w, OpID: conflictTestOpID}, &fakeReporter{})
	require.NoError(l.t, err)
	return res
}

// state is the book's AuthorID, snapshot id and credited author ids in order.
func (l *conflictLib) state(id string) (int, int, []int) {
	l.t.Helper()
	b, err := l.store.GetBookByID(id)
	require.NoError(l.t, err)
	cs, err := l.store.GetBookAuthors(id)
	require.NoError(l.t, err)
	snap := 0
	if b.Author != nil {
		snap = b.Author.ID
	}
	return *b.AuthorID, snap, combinedIDs(cs)
}

func (l *conflictLib) requireState(id string, authorID int, joins ...int) {
	l.t.Helper()
	a, snap, js := l.state(id)
	require.Equal(l.t, authorID, a, "AuthorID of %s", id)
	require.Equal(l.t, authorID, snap, "snapshot of %s", id)
	require.Equal(l.t, joins, js, "credits of %s", id)
}

func TestAuthorConflictFixer_EachClassAndTier(t *testing.T) {
	l := newConflictLib(t)
	ann, bob, cat := l.author("Ann Leckie", "B000ANN001"), l.author("Bob Stone"), l.author("Cat Hill")

	// AuthorID against the snapshot, no credit list: the ASIN beats the tag.
	l.book("snap", bob, ann, "Bob Stone")
	applyMetadataForTest(t, l.store, "snap", "B00BOOK001", listedAuthor("A. Leckie", "B000ANN001"))
	// AuthorID not in the list, the snapshot names a credited author.
	l.book("snapjoin", bob, ann, "Ann Leckie", ann, cat)
	// AuthorID credited, but second: the applied list names it first.
	l.book("second", bob, 0, "Ann Leckie", ann, bob)
	applyMetadataForTest(t, l.store, "second", "B00BOOK002", listedAuthor("Bob Stone", ""), listedAuthor("Ann Leckie", "B000ANN001"))
	// Same, decided by the tag alone, for the author who is AuthorID already.
	l.book("first", bob, 0, "Bob Stone", ann, bob)
	// Not a conflict.
	l.book("clean", ann, ann, "Bob Stone", ann)

	plan, rows := l.plan()
	require.Len(t, rows, 4)
	require.Equal(t, cbAuthorIDSnapshotConflict, rows["snap"].Class)
	require.Equal(t, cbAuthorIDSnapshotConflict, rows["snapjoin"].Class)
	require.Equal(t, ccAuthorIDNotPrimary, rows["second"].Class)
	for id, r := range rows {
		require.True(t, r.Applicable(), "%s: %s", id, r.SkipReason)
		require.Equal(t, repairs.RiskReview, r.Risk)
	}
	require.Contains(t, rows["snap"].Reason, "tag disagrees")
	require.Contains(t, rows["second"].Flags, authorConflictFlagTagDisagrees)
	require.NotContains(t, rows["first"].Reason, "tag disagrees")
	require.Contains(t, rows["snap"].Flags, authorConflictFlagReidentify)
	require.Contains(t, rows["first"].Flags, authorConflictFlagTagOnly)
	require.NotContains(t, rows["snap"].Flags, authorConflictFlagTagOnly)

	type st struct {
		a, s int
		j    []int
	}
	before := map[string]st{}
	ids := []string{"snap", "snapjoin", "second", "first"}
	for _, id := range ids {
		a, s, j := l.state(id)
		before[id] = st{a, s, j}
	}
	require.Equal(t, 4, l.apply(plan, ids...).Applied)
	l.requireState("snap", ann, ann)
	l.requireState("snapjoin", ann, ann, cat)
	l.requireState("second", bob, bob, ann)
	l.requireState("first", bob, bob, ann)

	for _, id := range ids {
		b, err := l.store.GetBookByID(id)
		require.NoError(t, err)
		join, err := l.store.GetBookAuthors(id)
		require.NoError(t, err)
		idx, err := buildCreditCensusIndex(l.store)
		require.NoError(t, err)
		classes, err := classifyCreditBook(idx, b, join, nil)
		require.NoError(t, err)
		require.Empty(t, slices.DeleteFunc(classes, func(c string) bool {
			return c != ccAuthorIDJoinEmpty && c != ccAuthorIDNotInJoin && c != ccAuthorIDNotPrimary && c != ccAuthorSnapshotStale
		}), id)
	}
	rep, err := l.store.ReconcileAuthorBooksIndex(context.Background())
	require.NoError(t, err)
	require.Zero(t, rep.UncoveredBooks)
	require.True(t, rep.Trusted)

	rev, err := audiobooks.NewRevertService(l.store).RevertOperation(conflictTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed, "%+v", rev)
	for _, id := range ids {
		a, s, j := l.state(id)
		require.Equal(t, before[id], st{a, s, j}, "%s after revert", id)
	}
}

func TestAuthorConflictFixer_Holds(t *testing.T) {
	l := newConflictLib(t)
	ann, bob := l.author("Ann Leckie"), l.author("Bob Stone")
	pair := l.author("Ann Leckie, Bob Stone")
	unknown := l.author(database.UnknownAuthorName)
	namesake := l.author("Dan Ray", "B000DAN001")
	l.twin("DAN RAY", "dan placeholder")

	l.book("none", bob, 0, "", ann, bob)
	l.book("tagged", bob, 0, "Ann Leckie", ann, bob)
	l.book("both", bob, 0, "Ann Leckie, Bob Stone", ann, bob)
	l.book("namesake", namesake, 0, "Dan Ray", ann, namesake)
	l.book("combined", bob, pair, "Ann Leckie")
	l.book("placeholder", unknown, 0, "", ann, unknown)
	l.book("locked", bob, 0, "Ann Leckie", ann, bob)
	ov := "\"hand typed\""
	require.NoError(t, l.store.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: "locked",
		Field: database.FieldKeyAuthorName, OverrideLocked: true, OverrideValue: &ov}))
	l.book("undone", bob, 0, "", ann, bob)
	applyMetadataForTest(t, l.store, "undone", "B00BOOK003", listedAuthor("Bob Stone", ""))
	require.NoError(t, l.store.RecordMetadataChange(&database.MetadataChangeRecord{BookID: "undone", Field: "title",
		ChangeType: "undo", Source: "Audible", BatchID: "apply-undone"}))

	_, rows := l.plan()
	for id, want := range map[string][2]string{
		"none": {authorConflictSkipUndecided, "no applied metadata"}, "tagged": {authorConflictSkipCoAuthors, "Bob Stone"},
		"both": {authorConflictSkipCoAuthors, "Bob Stone"}, "namesake": {authorConflictSkipUndecided, "2 authors"},
		"combined": {authorConflictSkipCombined, ""}, "placeholder": {authorConflictSkipUndecided, ""},
		"locked": {junkSkipUserLocked, ""}, "undone": {authorConflictSkipUndecided, "undone"},
	} {
		require.Equal(t, want[0], rows[id].Skipped, "%s: %s", id, rows[id].SkipReason)
		require.Contains(t, rows[id].SkipReason, want[1], id)
	}
}

func TestAuthorConflictFixer_DuplicateName(t *testing.T) {
	l := newConflictLib(t)
	ann := l.author("Ann Leckie")
	ann2 := l.twin("ANN LECKIE", "ann placeholder")
	bob := l.author("Bob Stone")
	// One record has the Audible id: it is the one the book keeps.
	cat := l.author("Cat Hill")
	catASIN := l.twin("CAT HILL", "cat placeholder")
	_, err := l.store.AddAuthorASIN(catASIN, "B000CAT001")
	require.NoError(t, err)
	// Two different Audible authors of one name.
	dan := l.author("Dan Ray", "B000DAN001")
	dan2 := l.twin("DAN RAY", "dan placeholder")
	_, err = l.store.AddAuthorASIN(dan2, "B000DAN002")
	require.NoError(t, err)

	l.book("plain", ann2, 0, "", ann)
	l.book("later", ann2, 0, "", bob, ann) // the twin is credited second
	l.book("asin", catASIN, 0, "", cat, bob)
	l.book("people", dan, 0, "", dan2)
	l.book("listed", dan, 0, "", dan2)
	applyMetadataForTest(t, l.store, "listed", "B00BOOK004", listedAuthor("Dan Ray", "B000DAN002"))

	plan, rows := l.plan()
	require.Equal(t, cbAuthorIDDuplicateName, rows["plain"].Class, rows["plain"].SkipReason)
	require.Contains(t, rows["plain"].Flags, authorConflictFlagMergeRecords)
	require.Equal(t, authorConflictSkipUndecided, rows["later"].Skipped)
	require.Equal(t, authorConflictSkipUndecided, rows["people"].Skipped)
	require.Equal(t, 3, l.apply(plan, "plain", "asin", "listed").Applied)
	l.requireState("plain", ann, ann)
	l.requireState("asin", catASIN, catASIN, bob)
	l.requireState("listed", dan2, dan2)
	for _, id := range []int{ann, ann2} {
		a, err := l.store.GetAuthorByID(id)
		require.NoError(t, err)
		require.Equal(t, id, a.ID, "no author record is merged here")
	}
}

func TestAuthorConflictFixer_AChangeSinceThePlanRefuses(t *testing.T) {
	l := newConflictLib(t)
	ann, bob := l.author("Ann Leckie"), l.author("Bob Stone")
	l.book("b", bob, 0, "Bob Stone", ann, bob)
	plan, _ := l.plan()
	require.NoError(t, l.store.SetBookAuthors("b", []database.BookAuthor{{BookID: "b", AuthorID: bob, Role: "author"}}))
	require.Zero(t, l.apply(plan, "b").Applied)
}

// A record that names nobody never becomes, or stays, a book's main author
// (prod preview 2026-12-22: "Audiobook", "Various", "zzJim Butcher").
func TestAuthorConflictFixer_AStandInNeverWins(t *testing.T) {
	l := newConflictLib(t)
	jim, bob := l.author("Jim Butcher"), l.author("Bob Stone")
	zz := l.twin("zzJim Butcher", "zz placeholder")
	audiobook := l.twin("Audiobook", "audiobook placeholder")
	various := l.twin("Various", "various placeholder")

	l.book("tagged", bob, 0, "Audiobook", audiobook, bob)
	l.book("listed", audiobook, 0, "", bob, audiobook)
	applyMetadataForTest(t, l.store, "listed", "B00BOOK011", listedAuthor("Bob Stone", ""))
	l.book("various", various, bob, "Various; Bob Stone")
	l.book("sorted", zz, 0, "zzJim Butcher", jim, zz)
	// Two records of the stand-in agree with each other, which proves nothing.
	other := l.twin("AUDIOBOOK", "other placeholder")
	l.book("twins", audiobook, 0, "", other, audiobook)

	plan, rows := l.plan()
	require.Equal(t, authorConflictSkipUndecided, rows["tagged"].Skipped, "%+v", rows["tagged"])
	require.Equal(t, authorConflictSkipUndecided, rows["twins"].Skipped, "%+v", rows["twins"])
	for _, id := range []string{"listed", "various", "sorted"} {
		require.True(t, rows[id].Applicable(), "%s: %s", id, rows[id].SkipReason)
	}
	require.Equal(t, 3, l.apply(plan, "listed", "various", "sorted").Applied)
	l.requireState("listed", bob, bob)
	l.requireState("various", bob, bob)
	l.requireState("sorted", jim, jim)
}

// The co-author rule is for two writers: a main author the credits call an
// editor, or the winner's own name with a role behind it, still gives way to the
// author the file tags name.
func TestAuthorConflictFixer_ATagStillReplacesAnEditor(t *testing.T) {
	l := newConflictLib(t)
	ann, ed := l.author("Ann Leckie"), l.twin("Bob Stone - editor", "editor placeholder")
	l.book("story", ed, 0, "Ann Leckie", ann, ed)
	marked := l.twin("Ann Leckie - author", "marked placeholder")
	l.book("marked", marked, 0, "Ann Leckie", ann, marked)
	plan, rows := l.plan()
	require.True(t, rows["story"].Applicable(), rows["story"].SkipReason)
	require.True(t, rows["marked"].Applicable(), rows["marked"].SkipReason)
	require.Equal(t, 1, l.apply(plan, "story").Applied)
	l.requireState("story", ann, ann, ed)
}

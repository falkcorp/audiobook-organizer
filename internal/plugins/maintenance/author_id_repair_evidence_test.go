// file: internal/plugins/maintenance/author_id_repair_evidence_test.go
// guid: 4d12cb2b-d96a-475b-a035-ffbce7d1cf3b

package maintenance

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

const deadAuthorID = 987654

func (l *conflictLib) repair(params string) (*authorIDRepairResult, map[string]authorIDScalarChange) {
	l.t.Helper()
	res := runRepair(l.t, New(&fakeDeps{store: l.store}), params)
	out := map[string]authorIDScalarChange{}
	for _, c := range res.DanglingChanges {
		out[c.BookID] = c
	}
	return res, out
}

// A dangling main author goes to whoever the evidence names, not to the next
// credit in line, and the credit list loses the dead id in the same write.
func TestAuthorIDRepair_DanglingAuthorFollowsTheEvidence(t *testing.T) {
	l := newConflictLib(t)
	ann, bob, cat := l.author("Ann Leckie", "B000ANN001"), l.author("Bob Stone"), l.author("Cat Hill")
	dead := deadAuthorID

	repairBook(t, l.store, "applied", &dead, dead, bob, ann)
	applyMetadataForTest(t, l.store, "applied", "B00BOOK001", listedAuthor("A. Leckie", "B000ANN001"))
	l.book("tag", dead, 0, "Cat Hill", dead, bob, cat)
	repairBook(t, l.store, "tie", &dead, dead, bob, ann)
	repairBook(t, l.store, "sole", &dead, dead, bob)
	repairBook(t, l.store, "snapname", &dead)
	_, err := l.store.ModifyBook("snapname", func(b *database.Book) error {
		b.Author = &database.Author{ID: dead, Name: "Cat Hill"}
		return nil
	})
	require.NoError(t, err)
	l.book("orphan", dead, 0, "")
	applyMetadataForTest(t, l.store, "orphan", "B00BOOK002", listedAuthor("Bob Stone", ""))
	l.book("orphan-unlisted", dead, 0, "")
	applyMetadataForTest(t, l.store, "orphan-unlisted", "B00BOOK003", listedAuthor("Nobody Known", ""))
	repairBook(t, l.store, "locked", &dead, dead, bob)
	ov := "\"hand typed\""
	require.NoError(t, l.store.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: "locked",
		Field: database.FieldKeyAuthorName, OverrideLocked: true, OverrideValue: &ov}))

	preview, planned := l.repair(`{"skip_duplicates":true}`)
	require.Equal(t, 5, preview.DanglingOutcomes["would_repoint"], "%+v", preview.DanglingOutcomes)
	require.Equal(t, 2, preview.DanglingOutcomes[authorIDRepairHeldUndecided])
	require.Equal(t, 1, preview.DanglingOutcomes[authorIDRepairHeldLocked])
	require.Contains(t, planned["tie"].Why, "no applied metadata")
	require.Contains(t, planned["orphan-unlisted"].Why, "Nobody Known")

	res, done := l.repair(`{"dry_run":false,"skip_duplicates":true}`)
	require.Equal(t, 5, res.DanglingOutcomes["repointed"], "%+v", res.DanglingChanges)
	for id, c := range done {
		require.Equal(t, planned[id].NewAuthorID, c.NewAuthorID, "%s: the apply does what the preview said", id)
	}
	l.requireState("applied", ann, ann, bob)
	l.requireState("tag", cat, cat, bob)
	l.requireState("sole", bob, bob)
	l.requireState("snapname", cat, cat)
	l.requireState("orphan", bob, bob)
	for _, id := range []string{"tie", "orphan-unlisted", "locked"} {
		a, _, _ := l.state(id)
		require.Equal(t, dead, a, "%s is held", id)
	}

	rev, err := audiobooks.NewRevertService(l.store).RevertOperation("op-id-repair")
	require.NoError(t, err)
	require.Zero(t, rev.Failed, "%+v", rev)
	a, _, joins := l.state("applied")
	require.Equal(t, dead, a)
	require.Equal(t, []int{dead, bob, ann}, joins)
	b, err := l.store.GetBookByID("snapname")
	require.NoError(t, err)
	require.Equal(t, "Cat Hill", b.Author.Name)
	require.Equal(t, dead, b.Author.ID, "the snapshot goes back as it was")
}

// A merged-away author id is followed to the record it was merged into, in
// AuthorID and in the credit list; a dead credit beside a good author is dropped.
func TestAuthorIDRepair_FollowsMergesAndDropsDeadCredits(t *testing.T) {
	l := newConflictLib(t)
	ann, bob := l.author("Ann Leckie"), l.author("Bob Stone")
	old := l.author("Ann Lecky")
	_, err := l.store.MergeDeleteAuthor(old, ann)
	require.NoError(t, err)

	l.book("both", old, 0, "", old, bob)
	l.book("scalar", old, 0, "", ann)
	l.book("join", bob, bob, "", bob, old)
	l.book("dead-credit", bob, bob, "", bob, deadAuthorID)
	l.book("only-dead", bob, bob, "", deadAuthorID)

	res, _ := l.repair(`{"dry_run":false,"skip_duplicates":true}`)
	require.Equal(t, 2, res.DanglingOutcomes["repointed"], "%+v", res.DanglingChanges)
	require.Equal(t, 3, res.DanglingOutcomes[authorIDRepairCreditsRepaired])
	l.requireState("both", ann, ann, bob)
	l.requireState("scalar", ann, ann)
	l.requireState("join", bob, bob, ann)
	l.requireState("dead-credit", bob, bob)
	l.requireState("only-dead", bob, bob)

	again, _ := l.repair(`{"dry_run":false,"skip_duplicates":true}`)
	require.Zero(t, again.DanglingBooks)
	rep, err := l.store.ReconcileAuthorBooksIndex(context.Background())
	require.NoError(t, err)
	require.True(t, rep.Trusted, "%+v", rep)

	rev, err := audiobooks.NewRevertService(l.store).RevertOperation("op-id-repair")
	require.NoError(t, err)
	require.Zero(t, rev.Failed, "%+v", rev)
	a, _, joins := l.state("both")
	require.Equal(t, old, a)
	require.Equal(t, []int{old, bob}, joins)
	_, _, joins = l.state("dead-credit")
	require.Equal(t, []int{bob, deadAuthorID}, joins)
}

// A dead main author on a book with no credits is never filed under Unknown
// Author while something names its author: the folder does, or tags nobody has
// read yet may.
func TestAuthorIDRepair_UnknownAuthorOnlyWhenNothingNamesOne(t *testing.T) {
	l := newConflictLib(t)
	ian := l.author("Ian Sainsbury")
	l.author("Luke Daniels")
	l.author("David Weber & John Ringo")
	l.author("Warhammer 40K The Horus Heresy")
	noArtist := map[string]string{"TSSE": "Lavf57.21.100"}
	add := func(id, path, narrator string, tags map[string]string) {
		dead := deadAuthorID
		repairBook(t, l.store, id, &dead)
		_, err := l.store.ModifyBook(id, func(b *database.Book) error {
			b.FilePath, b.Narrator = path, &narrator
			return nil
		})
		require.NoError(t, err)
		require.NoError(t, l.store.CreateBookFile(&database.BookFile{BookID: id, FilePath: path, Format: "mp3", RawTags: database.NewFileTags(tags)}))
	}
	add("folder", "/lib/Ian Sainsbury/The World Walker/001.mp3", "", noArtist)
	add("folder-unread", "/lib/Ian Sainsbury/The Unmaking Engine/001.mp3", "", nil)
	add("broken-key", "/lib/misc/x1/001.mp3", "", map[string]string{"\ufffdART": "Ian Sainsbury"})
	add("unread", "/lib/misc/x2/001.mp3", "", nil)
	add("narrator-folder", "/lib/Luke Daniels/x3/001.mp3", "Luke Daniels", nil)
	add("two-names", "/lib/David Weber & John Ringo/x4/001.mp3", "", nil)
	add("franchise", "/lib/Warhammer 40K The Horus Heresy/x5/001.mp3", "", nil)
	add("tag-is-narrator", "/lib/misc/x6/001.mp3", "Dan Abnett", map[string]string{"artist": "Dan Abnett"})
	add("nothing", "/lib/misc/x7/001.mp3", "", noArtist)

	_, planned := l.repair(`{"skip_duplicates":true}`)
	for _, id := range []string{"folder", "folder-unread", "broken-key"} {
		require.Equal(t, ian, planned[id].NewAuthorID, "%s: %+v", id, planned[id])
	}
	require.Equal(t, authorIDRepairReasonPath, planned["folder"].Reason)
	for _, id := range []string{"unread", "narrator-folder", "two-names", "franchise", "tag-is-narrator"} {
		require.Empty(t, planned[id].Reason, "%s is held: %+v", id, planned[id])
		require.NotEmpty(t, planned[id].Why, id)
	}
	require.Equal(t, authorIDRepairReasonUnknown, planned["nothing"].Reason)
}

// A book whose main author is no person keeps its dead credits: dropping them
// would leave, or write, the junk name as its author.
func TestAuthorIDRepair_AMainAuthorWhoIsNobodyIsHeld(t *testing.T) {
	l := newConflictLib(t)
	junk, unknown, ann := l.author("Unknown Title"), l.author(database.UnknownAuthorName), l.author("Ann Leckie")
	l.book("junk", junk, 0, "", deadAuthorID)
	l.book("unknown", unknown, 0, "", deadAuthorID)
	l.book("person", ann, 0, "", deadAuthorID)

	res, _ := l.repair(`{"dry_run":false,"skip_duplicates":true}`)
	require.Equal(t, 2, res.DanglingOutcomes[authorIDRepairHeldNotAPerson], "%+v", res.DanglingChanges)
	require.Equal(t, 1, res.DanglingOutcomes[authorIDRepairCreditsRepaired])
	for id, author := range map[string]int{"junk": junk, "unknown": unknown} {
		got, _, joins := l.state(id)
		require.Equal(t, author, got, id)
		require.Equal(t, []int{deadAuthorID}, joins, id)
	}
	l.requireState("person", ann, ann)
}

// Doctor Who and Big Finish books are the owner's to fix by hand.
func TestAuthorIDRepair_OwnerManualBooksAreHeld(t *testing.T) {
	l := newConflictLib(t)
	tom := l.author("Tom Baker")
	l.book("dw", deadAuthorID, 0, "Tom Baker", tom)
	_, err := l.store.ModifyBook("dw", func(b *database.Book) error { b.Title = "Doctor Who: The Relics of Time"; return nil })
	require.NoError(t, err)

	res, _ := l.repair(`{"dry_run":false,"skip_duplicates":true}`)
	require.Equal(t, 1, res.DanglingOutcomes[authorIDRepairHeldOwnerManual], "%+v", res.DanglingOutcomes)
	got, _, joins := l.state("dw")
	require.Equal(t, deadAuthorID, got)
	require.Equal(t, []int{tom}, joins)
}

// A book_ids run plans and writes only the named books and lists the ones it had
// nothing to repair on. Merging duplicate author rows touches books nobody named,
// so it cannot be part of such a run.
func TestAuthorIDRepair_BookIDsLimitsTheRun(t *testing.T) {
	l := newConflictLib(t)
	bob := l.author("Bob Stone")
	dead := deadAuthorID
	repairBook(t, l.store, "picked", &dead, dead, bob)
	repairBook(t, l.store, "other", &dead, dead, bob)
	repairBook(t, l.store, "fine", &bob, bob)

	const scope = `"skip_duplicates":true,"book_ids":["picked","fine","missing"]`
	_, planned := l.repair(`{` + scope + `}`)
	require.Len(t, planned, 1)
	require.Contains(t, planned, "picked")

	res, done := l.repair(`{"dry_run":false,` + scope + `}`)
	require.Len(t, done, 1)
	require.True(t, done["picked"].Applied)
	require.Equal(t, []string{"fine", "missing"}, res.BookIDsUnaffected)
	l.requireState("picked", bob, bob)
	got, _, joins := l.state("other")
	require.Equal(t, dead, got)
	require.Equal(t, []int{dead, bob}, joins)

	for _, params := range []string{
		`{"book_ids":["picked"]}`,
		`{"book_ids":["picked"],"skip_dangling":true,"skip_duplicates":true}`,
		`{"book_ids":[],"skip_duplicates":true}`,
	} {
		_, err := New(&fakeDeps{store: l.store}).authorIDRepair(context.Background(), decodeRepairParams(t, params), &opIDReporter{id: "op-id-repair"})
		require.ErrorContains(t, err, "book_ids", params)
	}
}

func TestAuthorIDRepair_NativeParamsCarryBookIDs(t *testing.T) {
	var np authorIDRepairNativeParams
	require.NoError(t, json.Unmarshal([]byte(`{"skip_duplicates":true,"book_ids":["a"]}`), &np))
	require.Equal(t, []string{"a"}, np.core().BookIDs)
	require.True(t, np.core().SkipDuplicates)
}

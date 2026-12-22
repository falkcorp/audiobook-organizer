// file: internal/plugins/maintenance/author_id_repair_evidence_test.go
// guid: 4d12cb2b-d96a-475b-a035-ffbce7d1cf3b

package maintenance

import (
	"context"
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

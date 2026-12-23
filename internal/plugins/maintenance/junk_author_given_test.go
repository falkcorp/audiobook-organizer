// file: internal/plugins/maintenance/junk_author_given_test.go
// guid: 4857ae39-26d8-473f-a3a6-7b790299903b

package maintenance

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

// A person's list is planned as given: a real person's name (the reader) is
// replaced, though no rule calls it junk, and only on the listed books. The
// revert puts the reader back and takes the lock off.
func TestJunkAuthorFixer_GivenAuthors(t *testing.T) {
	f := newJunkFixture(t)
	dickens := f.author("Charles Dickens")
	f.book(junkBookSpec{title: "Bleak House", path: "/lib/bleak", author: "Charles Dickens"})
	book := func(title, author string) string {
		return f.book(junkBookSpec{title: title, path: "/lib/" + title, author: author,
			tags: map[string]string{"artist": "Anton Lesser"}})
	}
	wrong := book("Great Expectations", "Anton Lesser")
	unlisted := book("Hard Times", "Anton Lesser")
	moved := book("Little Dorrit", "Someone Else")
	locked := book("Oliver Twist", "Anton Lesser")
	missing := book("Dombey and Son", "Anton Lesser")
	many := f.book(junkBookSpec{title: "The Pickwick Papers", path: "/lib/pickwick", author: "Anton Lesser",
		coAuthor: "Frank Muller", narratorCredit: "Simon Vance"})
	coWritten := f.book(junkBookSpec{title: "No Thoroughfare", path: "/lib/no", author: "Anton Lesser", coAuthor: "Wilkie Collins"})
	require.NoError(t, f.s.UpsertMetadataFieldState(&database.MetadataFieldState{BookID: locked,
		Field: database.FieldKeyAuthorName, OverrideLocked: true}))
	lesser := f.author("Anton Lesser")
	require.Empty(t, f.plan().Rows, "no rule calls these names junk")

	to := func(id, name string) givenAuthor { return givenAuthor{BookID: id, From: "Anton Lesser", To: name} }
	raw, err := json.Marshal(junkAuthorParams{Books: []givenAuthor{to(wrong, "Charles Dickens"), to(moved, "Charles Dickens"),
		to(locked, "Charles Dickens"), to(missing, "Charels Dickens"), to("nope", "Charles Dickens"),
		{BookID: many, From: "Anton Lesser", To: "Charles Dickens", SoleAuthor: true}, to(coWritten, "Charles Dickens")}})
	require.NoError(t, err)
	res, err := repairs.RunPlan(context.Background(), f.fixer, raw, repairs.PlanDeps{Guard: f.s}, &fakeReporter{})
	require.NoError(t, err)
	skipped := map[string]string{}
	for _, r := range res.Rows {
		skipped[r.RowID] = r.Skipped
	}
	require.Equal(t, map[string]string{wrong: "", moved: junkAuthorSkipAuthorMoved, locked: junkAuthorSkipUserLocked,
		missing: junkAuthorSkipAmbiguous, "nope": junkSkipGone, many: "", coWritten: ""}, skipped)

	plan := roundTripPlan(t, res)
	w := repairs.NewWriter(f.s, f.s, f.fixer.ID(), "bulk_update", "repairs-").WithJournal(f.s, f.s, junkTestOpID).
		WithCredits(f.s).WithFieldStates(f.s)
	out, err := repairs.RunApply(context.Background(), f.fixer, &plan, "plan-1", []string{wrong, moved, locked, missing, many, coWritten}, false,
		repairs.ApplyDeps{Guard: f.s, Writer: w, OpID: junkTestOpID}, &fakeReporter{})
	require.NoError(t, err)
	require.Equal(t, 3, out.Applied, "outcomes %v", out.ByOutcome)
	require.Equal(t, []int{dickens}, f.credits(wrong))
	require.Equal(t, dickens, *f.primary(wrong))
	require.Equal(t, []int{lesser}, f.credits(unlisted))
	require.Equal(t, []int{dickens, f.author("Simon Vance")}, f.credits(many), "the other author goes, the reader stays")
	require.Equal(t, dickens, *f.primary(many))
	require.Equal(t, []int{dickens, f.author("Wilkie Collins")}, f.credits(coWritten), "a co-author stays")
	require.Equal(t, []int{lesser}, f.credits(locked))
	authorLocked := func() bool {
		locks, err := database.LoadFieldLocks(f.s, wrong)
		require.NoError(t, err)
		return locks.Locked(database.FieldKeyAuthorName)
	}
	require.True(t, authorLocked())

	rev, err := audiobooks.NewRevertService(f.s).RevertOperation(junkTestOpID)
	require.NoError(t, err)
	require.Zero(t, rev.Failed)
	require.Equal(t, []int{lesser}, f.credits(wrong))
	require.Equal(t, lesser, *f.primary(wrong))
	require.False(t, authorLocked())
	require.Equal(t, []int{lesser, f.author("Frank Muller"), f.author("Simon Vance")}, f.credits(many))
	require.Equal(t, lesser, *f.primary(many))
}

func TestDecodeJunkAuthorParams_Given(t *testing.T) {
	for name, raw := range map[string]string{
		"no new name": `{"books":[{"book_id":"a","from":"B"}]}`,
		"twice":       `{"books":[{"book_id":"a","from":"B","to":"C"},{"book_id":"a","from":"B","to":"D"}]}`,
		"no change":   `{"books":[{"book_id":"a","from":"B","to":"B"}]}`,
		"mixed":       `{"author_ids":[1],"books":[{"book_id":"a","from":"B","to":"C"}]}`,
	} {
		_, err := decodeJunkAuthorParams(json.RawMessage(raw))
		require.Error(t, err, name)
	}
}

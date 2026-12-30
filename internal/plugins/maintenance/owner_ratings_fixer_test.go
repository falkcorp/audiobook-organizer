// file: internal/plugins/maintenance/owner_ratings_fixer_test.go
// guid: 1e8a25e9-4aff-44c2-9709-8dce0c6ab9c4

package maintenance

import (
	"context"
	"encoding/json"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/repairrun"
)

type orLib struct {
	*arsLib
	fixer *ownerRatingsFixer
}

func newORLib(t *testing.T) *orLib {
	l := newARSLib(t)
	return &orLib{arsLib: l, fixer: newOwnerRatingsFixer(l.p)}
}

// rated adds a book with an old rating, shared by everyone.
func (l *orLib) rated(key string, stars float64) string {
	l.t.Helper()
	id := l.book(key, arsBook{title: "Rated " + key, author: "Pat Example", minutes: 60})
	b, err := l.store.GetBookByID(id)
	require.NoError(l.t, err)
	b.UserRatingOverall, b.UserRatingNotes = &stars, new("note on "+key)
	_, err = l.store.UpdateBook(id, b)
	require.NoError(l.t, err)
	return id
}

func (l *orLib) run() (*repairs.PlanResult, map[string]repairs.Row) {
	l.t.Helper()
	res, err := repairrun.Plan(context.Background(), l.fixer, json.RawMessage(`{"user_id":"`+l.user+`"}`), l.p.repairsDeps(l.store, nil))
	require.NoError(l.t, err)
	stored, byID := roundTripPlan(l.t, res), map[string]repairs.Row{}
	for _, r := range stored.Rows {
		byID[r.RowID] = r
	}
	return &stored, byID
}

func (l *orLib) applyAll(plan *repairs.PlanResult) {
	l.t.Helper()
	var ids []string
	for _, r := range plan.Rows {
		if r.Applicable() {
			ids = append(ids, r.RowID)
		}
	}
	w := repairs.NewWriter(l.store, l.store, l.fixer.ID(), "bulk_update", "repairs-").
		WithJournal(l.store, l.store, arsTestApplyOp).WithUserState(l.p.deps.UserReadStateStore())
	_, err := repairrun.Apply(context.Background(), l.fixer, plan, arsTestPlanOp, ids, repairrun.Deps{Guard: l.store, Tags: repairsGuardTags(l.p.deps), Writer: w, OpID: arsTestApplyOp})
	require.NoError(l.t, err)
}

func TestOwnerRatings_CopyOnceAndRevert(t *testing.T) {
	l := newORLib(t)
	fresh, _, mine, gone := l.rated("fresh", 4), l.rated("heard", 3), l.rated("mine", 1), l.rated("gone", 5)
	guarded := l.rated("guarded", 2)
	b, err := l.store.GetBookByID(guarded)
	require.NoError(t, err)
	b.Title = "Doctor Who: A Held Title" // repairs may not touch the book; its rating is not the book
	_, err = l.store.UpdateBook(guarded, b)
	require.NoError(t, err)
	l.book("plain", arsBook{title: "Never Rated", author: "Pat Example", minutes: 60})
	l.setState("heard", database.UserBookState{Status: database.UserBookStatusInProgress, ProgressPct: 40, LastActivityAt: arsAudibleTS})
	l.setState("mine", database.UserBookState{Rating: &database.UserRating{Overall: new(5.0), RatedAt: arsAudibleTS}})
	l.setState("gone", database.UserBookState{Rating: &database.UserRating{RatedAt: arsAudibleTS}})

	plan, rows := l.run()
	require.Len(t, rows, 5)
	require.Equal(t, 3, plan.Applicable)
	require.Equal(t, orSkipRated, rows[mine].Class)
	require.Equal(t, orSkipRated, rows[gone].Class, "a rating taken back stays back")
	require.Equal(t, orWouldCopy, rows[guarded].Class)
	l.applyAll(plan)

	require.Equal(t, 4.0, *l.state("fresh").Rating.Overall)
	require.Equal(t, "note on fresh", l.state("fresh").Rating.Notes)
	require.True(t, l.state("fresh").Rating.RatedAt.IsZero(), "when it was given is not known")
	require.Empty(t, l.state("fresh").Status)
	require.Equal(t, 40, l.state("heard").ProgressPct)
	require.True(t, l.state("heard").LastActivityAt.Equal(arsAudibleTS))
	require.Equal(t, 2.0, *l.state("guarded").Rating.Overall)
	require.Equal(t, 5.0, *l.state("mine").Rating.Overall)
	require.False(t, l.state("gone").Rating.Rated())
	b, err = l.store.GetBookByID(fresh)
	require.NoError(t, err)
	require.Equal(t, 4.0, *b.UserRatingOverall, "the book keeps its old fields")

	again, _ := l.run()
	require.Zero(t, again.Applicable, "a second run changes nothing")

	// Rated anew since: the revert leaves that one and undoes the others.
	s := l.state("heard")
	s.Rating = &database.UserRating{Overall: new(1.5), RatedAt: time.Now().UTC()}
	require.NoError(t, l.store.SetUserBookState(s))
	rr, err := audiobooks.NewRevertService(l.store).RevertOperation(arsTestApplyOp)
	require.Error(t, err)
	require.Equal(t, 2, rr.Restored, "%+v", rr)
	require.Equal(t, 1, rr.Failed, "%+v", rr)
	require.Nil(t, l.state("fresh"))
	require.Equal(t, 1.5, *l.state("heard").Rating.Overall)
}

func TestOwnerRatings_WhoseTheyAre(t *testing.T) {
	before := config.Snapshot().OwnerEmail
	set := func(email string) { config.Mutate(func(c *config.Config) { c.OwnerEmail = email }) }
	t.Cleanup(func() { set(before) })
	set("")
	l := newORLib(t)
	owner := func(named string) (string, error) {
		u, err := ratingsOwner(l.p.deps.UserReadStateStore(), named)
		if err != nil {
			return "", err
		}
		return u.ID, nil
	}
	user := func(name, role string) string {
		u, err := l.store.CreateUser(name, name+"@example.invalid", "argon2id", "x", []string{role}, "active")
		require.NoError(t, err)
		return u.ID
	}

	_, err := owner("")
	require.ErrorContains(t, err, "user_id", "no administrator and no owner email")
	boss := user("boss", "admin")
	got, err := owner("")
	require.NoError(t, err)
	require.Equal(t, boss, got)
	second := user("second", "admin")
	_, err = owner("")
	require.ErrorContains(t, err, "user_id", "two administrators: do not guess")
	set("second@example.invalid")
	got, err = owner("")
	require.NoError(t, err)
	require.Equal(t, second, got)
	got, err = owner(l.user)
	require.NoError(t, err)
	require.Equal(t, l.user, got)
	_, err = owner("nobody")
	require.Error(t, err)
}

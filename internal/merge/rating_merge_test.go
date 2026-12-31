// file: internal/merge/rating_merge_test.go
// guid: 5a7b300e-4dd8-4a10-9e9b-765fff71f1c7

package merge

import (
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func stars(n float64, at time.Time) *database.UserRating {
	return &database.UserRating{Overall: &n, RatedAt: at}
}

// The rating is combined apart from the listening: neither side's listening
// brings, or costs, a rating.
func TestPlanUserStateMerge_Rating(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	rate := func(s *database.UserBookState, r *database.UserRating) *database.UserBookState {
		s.Rating = r
		return s
	}

	t.Run("a loser with only a rating leaves the survivor's listening alone", func(t *testing.T) {
		w := st(database.UserBookStatusInProgress, 40, t0)
		p := planUserStateMerge("u", "W", userStateSide{rate(st("", 0, time.Time{}), stars(4, t0.Add(time.Hour))), nil}, userStateSide{w, pos("b", t0)})
		require.Equal(t, 4.0, *p.state.Rating.Overall)
		require.Equal(t, database.UserBookStatusInProgress, p.state.Status)
		require.Equal(t, 40, p.state.ProgressPct)
		require.False(t, p.loserPositionsWin)
	})
	t.Run("a survivor with only a rating takes the loser's listening and keeps its rating", func(t *testing.T) {
		p := planUserStateMerge("u", "W", userStateSide{st(database.UserBookStatusFinished, 100, t0), pos("a", t0)}, userStateSide{rate(st("", 0, time.Time{}), stars(2, t0)), nil})
		require.Equal(t, 2.0, *p.state.Rating.Overall)
		require.Equal(t, database.UserBookStatusFinished, p.state.Status)
		require.True(t, p.loserPositionsWin)
	})
	t.Run("the later rating wins whichever side listened last", func(t *testing.T) {
		p := planUserStateMerge("u", "W",
			userStateSide{rate(st(database.UserBookStatusInProgress, 10, t0.Add(9*time.Hour)), stars(1, t0)), pos("a", t0.Add(9*time.Hour))},
			userStateSide{rate(st(database.UserBookStatusInProgress, 50, t0), stars(5, t0.Add(time.Hour))), pos("b", t0)})
		require.Equal(t, 5.0, *p.state.Rating.Overall)
		require.Equal(t, 10, p.state.ProgressPct)
	})
}

func TestFollowAbsorbedJournaled_Rating(t *testing.T) {
	t0 := time.Date(2026, 9, 1, 12, 0, 0, 0, time.UTC)
	for _, tc := range []struct {
		name       string
		surv, slot *database.UserRating
		slice      *SliceMapping
		want       float64
	}{
		{"whole book: the rating follows", nil, stars(4, t0), nil, 4},
		{"whole book: the later one stands", stars(2, t0), stars(4, t0.Add(time.Hour)), nil, 4},
		{"chapter: it becomes the book's when that has none", nil, stars(4, t0), &SliceMapping{OffsetSeconds: 300, Mappable: true}, 4},
		{"chapter: the book's own stands, even an older one", stars(2, t0), stars(4, t0.Add(time.Hour)), &SliceMapping{OffsetSeconds: 300, Mappable: true}, 2},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, u, surv, abs := fjStore(t)
			if tc.surv != nil {
				require.NoError(t, s.SetUserBookState(&database.UserBookState{UserID: u, BookID: surv, Rating: tc.surv}))
			}
			require.NoError(t, s.SetUserBookState(&database.UserBookState{UserID: u, BookID: abs, Rating: tc.slot}))
			_, _, err := FollowAbsorbedJournaled(s, surv, abs, tc.slice, nil)
			require.NoError(t, err)
			got, err := s.GetUserBookState(u, surv)
			require.NoError(t, err)
			require.Equal(t, tc.want, *got.Rating.Overall)
			require.Empty(t, got.Status, "a rating starts no book")
		})
	}
}

// Taking a combine apart gives each book its own rating back, and keeps one
// given since.
func TestUndoCombine_Rating(t *testing.T) {
	t0 := time.Now().Add(-time.Hour).UTC().Truncate(time.Second)
	for _, since := range []bool{false, true} {
		store := setupTestStore(t).(*database.PebbleStore)
		keep, gone := overrideBooks(t, store)
		u := seedSyncUser(t, store)
		require.NoError(t, store.SetUserBookState(&database.UserBookState{UserID: u.ID, BookID: keep, Rating: stars(2, t0)}))
		require.NoError(t, store.SetUserBookState(&database.UserBookState{UserID: u.ID, BookID: gone, Rating: stars(4, t0.Add(time.Minute))}))
		rating := func(book string) *database.UserRating {
			st, err := store.GetUserBookState(u.ID, book)
			require.NoError(t, err)
			require.NotNil(t, st)
			return st.Rating
		}
		res, err := NewService(store).CombineBooksWithOptions([]string{keep, gone}, keep, nil, CombineOptions{})
		require.NoError(t, err)
		kept := rating(keep)
		require.NotNil(t, kept)
		want := *stars(2, t0).Overall
		if since {
			want = 5
			st, err := store.GetUserBookState(u.ID, keep)
			require.NoError(t, err)
			st.Rating = stars(5, time.Now().UTC())
			require.NoError(t, store.SetUserBookState(st))
		}
		_, err = NewService(store).UndoCombine(res.JournalID)
		require.NoError(t, err)
		require.Equal(t, want, *rating(keep).Overall, "since=%v", since)
		require.Equal(t, 4.0, *rating(gone).Overall, "since=%v", since)
	}
}

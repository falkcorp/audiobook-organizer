// file: internal/books/store/user_rating_test.go
// guid: c1a02170-f38f-4a2e-ba45-057b9aae3dd3

package store

import (
	"encoding/json"
	"math"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestCombineRatings(t *testing.T) {
	t0 := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	old := &UserRating{Overall: new(2.0), Story: new(3.0), Notes: "old"} // undated: from before each person had their own
	mine := &UserRating{Overall: new(5.0), RatedAt: t0}
	gone := &UserRating{RatedAt: t0.Add(time.Hour)}

	require.Nil(t, CombineRatings(nil, nil))
	require.Same(t, mine, CombineRatings(mine, nil))
	require.Same(t, mine, CombineRatings(nil, mine))
	for _, got := range []*UserRating{CombineRatings(mine, old), CombineRatings(old, mine)} {
		require.Equal(t, &UserRating{Overall: new(5.0), Story: new(3.0), Notes: "old", RatedAt: t0}, got)
	}
	for _, got := range []*UserRating{CombineRatings(mine, gone), CombineRatings(gone, mine), CombineRatings(old, gone)} {
		require.False(t, got.Rated(), "a rating taken back does not return")
	}
	require.Equal(t, 1.0, *CombineRatings(&UserRating{Overall: new(1.0)}, &UserRating{Overall: new(2.0)}).Overall, "a tie keeps the kept one")
	require.Nil(t, mine.Story, "the inputs are not changed")
}

func TestRatingEdit(t *testing.T) {
	now := time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)
	for _, bad := range []RatingEdit{{Overall: new(5.5)}, {Story: new(-0.5)}, {Performance: new(3.3)}, {Overall: new(math.NaN())},
		{Overall: new(math.Inf(1))}, {Notes: new(strings.Repeat("é", MaxRatingNotes+1))}} {
		var want *RatingError
		require.ErrorAs(t, bad.Check(), &want)
	}
	require.NoError(t, RatingEdit{Overall: new(0.0), Story: new(4.5), Notes: new(strings.Repeat("é", MaxRatingNotes))}.Check())

	r, changed := RatingEdit{Overall: new(4.0), Notes: new("  good ")}.Apply(nil, now)
	require.True(t, changed)
	require.Equal(t, &UserRating{Overall: new(4.0), Notes: "good", RatedAt: now}, r)

	same, changed := RatingEdit{Overall: new(4.0)}.Apply(r, now.Add(time.Hour))
	require.False(t, changed)
	require.Same(t, r, same)

	next, changed := RatingEdit{ClearOverall: true, ClearNotes: true}.Apply(r, now.Add(time.Hour))
	require.True(t, changed)
	require.False(t, next.Rated())
	require.Equal(t, now.Add(time.Hour), next.RatedAt, "when it was taken back is kept")
	require.Equal(t, 4.0, *r.Overall)

	none, changed := RatingEdit{ClearStory: true}.Apply(nil, now)
	require.False(t, changed)
	require.Nil(t, none)
}

func TestUserRatingRow(t *testing.T) {
	raw, err := json.Marshal(UserBookState{UserID: "u", BookID: "b", Rating: &UserRating{Overall: new(4.5)}})
	require.NoError(t, err)
	require.Contains(t, string(raw), `"rating":{"overall":4.5}`)
	raw, err = json.Marshal(UserBookState{UserID: "u", BookID: "b"})
	require.NoError(t, err)
	require.NotContains(t, string(raw), "rating")
}

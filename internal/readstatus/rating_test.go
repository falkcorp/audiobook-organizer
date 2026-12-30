// file: internal/readstatus/rating_test.go
// guid: 1616b7dd-b06e-49c8-adc1-18958f62254f

package readstatus

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestSetRating(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(filepath.Join(t.TempDir(), "p"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	at := time.Date(2025, 5, 5, 0, 0, 0, 0, time.UTC)
	require.NoError(t, store.SetUserBookState(&database.UserBookState{UserID: "u", BookID: "heard", Status: database.UserBookStatusInProgress, ProgressPct: 40, LastActivityAt: at}))

	r, err := SetRating(store, "u", "heard", database.RatingEdit{Overall: new(4.5)})
	require.NoError(t, err)
	require.Equal(t, 4.5, *r.Overall)
	st, err := store.GetUserBookState("u", "heard")
	require.NoError(t, err)
	require.Equal(t, database.UserBookStatusInProgress, st.Status)
	require.Equal(t, 40, st.ProgressPct)
	require.True(t, st.LastActivityAt.Equal(at), "rating is not listening")

	// Marking the book keeps the rating.
	_, err = SetManualStatusAt(store, "u", "heard", database.UserBookStatusFinished, nil)
	require.NoError(t, err)
	st, err = store.GetUserBookState("u", "heard")
	require.NoError(t, err)
	require.Equal(t, 4.5, *st.Rating.Overall)

	// A book never opened gets a row with a rating and nothing else.
	_, err = SetRating(store, "u", "new", database.RatingEdit{Story: new(3.0)})
	require.NoError(t, err)
	st, err = store.GetUserBookState("u", "new")
	require.NoError(t, err)
	require.Empty(t, st.Status)
	require.True(t, st.LastActivityAt.IsZero())

	// Nothing to take back, and stars that do not exist: no row.
	for _, edit := range []database.RatingEdit{{ClearOverall: true}, {Overall: new(9.0)}} {
		_, _ = SetRating(store, "u", "none", edit)
		st, err = store.GetUserBookState("u", "none")
		require.NoError(t, err)
		require.Nil(t, st)
	}

	// Another person's rating of the same book is theirs.
	_, err = SetRating(store, "v", "heard", database.RatingEdit{Overall: new(1.0)})
	require.NoError(t, err)
	st, err = store.GetUserBookState("u", "heard")
	require.NoError(t, err)
	require.Equal(t, 4.5, *st.Rating.Overall)
}

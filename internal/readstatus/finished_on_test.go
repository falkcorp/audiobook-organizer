// file: internal/readstatus/finished_on_test.go
// guid: f29fbff5-f4b6-4fa2-a146-ca1129cde74b

package readstatus

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestParseFinishedOn(t *testing.T) {
	now := time.Date(2026, 12, 30, 3, 0, 0, 0, time.UTC)
	for in, want := range map[string]string{
		"2024-07-31":                "2024-07-31T12:00:00Z",
		"2024-07-31T23:00:00-04:00": "2024-08-01T03:00:00Z",
		"2026-12-30":                "2026-12-30T03:00:00Z", // noon has not come yet
		"2026-12-31":                "",
		"2027-01-01":                "",
		"2026-12-30T04:00:00Z":      "",
		"0001-01-01":                "",
		"July":                      "",
	} {
		got, err := ParseFinishedOn(in, now)
		if want == "" {
			var bad *FinishDateError
			require.ErrorAs(t, err, &bad, in)
			continue
		}
		require.NoError(t, err, in)
		require.Equal(t, want, got.Format(time.RFC3339), in)
	}
	// 1 AM on the 31st in Kiribati, where it is still the 30th in UTC.
	got, err := ParseFinishedOn("2026-12-31", now.Add(8*time.Hour))
	require.NoError(t, err)
	require.Equal(t, now.Add(8*time.Hour), got)
}

func TestSetManualStatusAt_LastActivity(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(filepath.Join(t.TempDir(), "p"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	old, recent := time.Date(2020, 1, 2, 12, 0, 0, 0, time.UTC), time.Date(2025, 5, 5, 0, 0, 0, 0, time.UTC)

	st, err := SetManualStatusAt(store, "u", "new", database.UserBookStatusFinished, &old)
	require.NoError(t, err)
	require.Equal(t, old, st.LastActivityAt, "marking an old read is not activity now")

	require.NoError(t, store.SetUserBookState(&database.UserBookState{UserID: "u", BookID: "heard", Status: database.UserBookStatusInProgress, LastActivityAt: recent}))
	st, err = SetManualStatusAt(store, "u", "heard", database.UserBookStatusFinished, &old)
	require.NoError(t, err)
	require.Equal(t, recent, st.LastActivityAt)
	require.Equal(t, old, *st.FinishedAt)

	// Ordinary writers still cannot move a date.
	st.FinishedAt = &recent
	require.NoError(t, store.SetUserBookState(st))
	require.Equal(t, old, *st.FinishedAt)

	_, err = SetManualStatusAt(store, "u", "heard", database.UserBookStatusUnstarted, &old)
	require.ErrorIs(t, err, ErrFinishDateNeedsFinished)
}

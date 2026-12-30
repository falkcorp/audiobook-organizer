// file: internal/server/reading_stats_test.go
// guid: 6e0d7a52-3b0e-4f2b-8d53-0c4b2f1e7a90

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/readinghistory"
)

// TestReadingStatsAndAdminHistory: a person's statistics are their own and name
// no hidden book; only an admin reads another account's history, and each read
// is in the audit log.
func TestReadingStatsAndAdminHistory(t *testing.T) {
	f := newHiddenSweep(t)
	web := httptest.NewServer(f.srv.router)
	defer web.Close()
	member, err := f.store.GetUserByUsername("member")
	require.NoError(t, err)
	other, err := f.store.CreateUser("other", "other@x.test", "bcrypt", "hash", nil, "active")
	require.NoError(t, err)
	at := time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)
	for user, books := range map[string][]string{member.ID: {sweepOpen, sweepHidden}, other.ID: {sweepOpen}} {
		for _, b := range books {
			require.NoError(t, f.store.SetUserBookState(&database.UserBookState{UserID: user, BookID: b,
				Status: database.UserBookStatusFinished, StatusManual: true, FinishedAt: &at, LastActivityAt: at, ProgressPct: 100}))
		}
	}

	code, body := f.get(t, web.URL, f.member, "/api/v1/me/reading-stats?tz=America/New_York")
	require.Equal(t, http.StatusOK, code, body)
	require.NotContains(t, body, "Zebra")
	require.NotContains(t, body, "Zed")
	var stats struct{ Data readinghistory.Stats }
	require.NoError(t, json.Unmarshal([]byte(body), &stats))
	require.Equal(t, 1, stats.Data.Finished)
	require.Equal(t, []readinghistory.Count{{Name: "2025-12", Count: 1}}, stats.Data.ByMonth)
	require.Equal(t, []readinghistory.Count{{Name: "Olive Openauthor", Count: 1}}, stats.Data.TopAuthors)
	code, _ = f.get(t, web.URL, f.member, "/api/v1/me/reading-stats?tz=Nowhere")
	require.Equal(t, http.StatusBadRequest, code)

	path := "/api/v1/users/" + other.ID + "/reading-history"
	code, body = f.get(t, web.URL, f.member, path)
	require.Equal(t, http.StatusForbidden, code, body)
	code, _ = f.get(t, web.URL, f.admin, "/api/v1/users/nobody/reading-history")
	require.Equal(t, http.StatusNotFound, code)
	code, body = f.get(t, web.URL, f.admin, path+"?format=csv")
	require.Equal(t, http.StatusOK, code, body)
	require.Contains(t, body, "Open Book")

	require.NotNil(t, f.srv.activityService)
	entries, _, err := f.srv.activityService.Query(t.Context(), database.ActivityFilter{Type: "reading_history_read", Limit: 10})
	require.NoError(t, err)
	require.Len(t, entries, 1, "the refused reads are not recorded")
	require.Equal(t, other.ID, entries[0].Details["user_id"])
}

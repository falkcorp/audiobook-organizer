// file: internal/server/reading_history_test.go
// guid: abb7882f-c488-4063-90e8-348ae014054f

package server

import (
	"encoding/csv"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

type historyAnswer struct {
	Data struct {
		Rows []struct {
			BookID     string     `json:"book_id"`
			Title      string     `json:"title"`
			Authors    []string   `json:"authors"`
			Narrators  []string   `json:"narrators"`
			FinishedAt *time.Time `json:"finished_at"`
			Source     string     `json:"source"`
		} `json:"rows"`
		Undated, Unreadable int
		MissingBooks        int `json:"missing_books"`
	} `json:"data"`
}

// TestReadingHistory: the caller's own finished books with their names and
// dates; never another person's, never a hidden book, and the gaps counted.
func TestReadingHistory(t *testing.T) {
	f := newHiddenSweep(t)
	web := httptest.NewServer(f.srv.router)
	defer web.Close()
	member, err := f.store.GetUserByUsername("member")
	require.NoError(t, err)
	other, err := f.store.CreateUser("other", "other@x.test", "bcrypt", "hash", nil, "active")
	require.NoError(t, err)

	yes, group, survivor := true, "history-group", sweepOpen
	for _, b := range []database.Book{
		{ID: "h-formula", Title: "=cmd()"},
		{ID: "h-undated", Title: "Undated"},
		{ID: "h-v1", Title: "Two Versions", VersionGroupID: &group, IsPrimaryVersion: &yes},
		{ID: "h-v2", Title: "Two Versions", VersionGroupID: &group},
		{ID: "h-mixed", Title: "Another Book", VersionGroupID: &group},
		{ID: "h-merged", Title: "Open Book copy", MergedIntoBookID: &survivor},
		{ID: "h-other", Title: "Other's Book"},
	} {
		b.FilePath = "/lib/h/" + b.ID + ".m4b"
		_, err := f.store.CreateBook(&b)
		require.NoError(t, err)
	}
	// The last evening of 2025 in New York is already 2026 in UTC.
	newYear := time.Date(2026, 1, 1, 3, 0, 0, 0, time.UTC)
	finish := func(user, book string, at time.Time) {
		require.NoError(t, f.store.SetUserBookState(&database.UserBookState{UserID: user, BookID: book,
			Status: database.UserBookStatusFinished, StatusManual: true, FinishedAt: &at, LastActivityAt: at, ProgressPct: 100}))
	}
	finish(member.ID, sweepOpen, newYear)
	finish(member.ID, "h-merged", newYear.AddDate(0, 0, -5))
	finish(member.ID, sweepHidden, newYear)
	finish(member.ID, "h-formula", newYear.AddDate(0, 2, 0))
	finish(member.ID, "h-v1", newYear.AddDate(0, 3, 0))
	finish(member.ID, "h-v2", newYear.AddDate(0, 4, 0))
	finish(member.ID, "h-mixed", newYear.AddDate(0, 5, 0))
	finish(member.ID, "h-gone", newYear)
	finish(other.ID, "h-other", newYear)
	raw, err := json.Marshal(database.UserBookState{UserID: member.ID, BookID: "h-undated", Status: database.UserBookStatusFinished})
	require.NoError(t, err)
	require.NoError(t, f.store.SetRaw("ubs:"+member.ID+":h-undated", raw))
	require.NoError(t, f.store.SetRaw("idx:ubs:status:"+member.ID+":finished:h-undated", nil))
	require.NoError(t, f.store.SetRaw("ubs:"+member.ID+":h-bad", []byte("{")))
	require.NoError(t, f.store.SetRaw("idx:ubs:status:"+member.ID+":finished:h-bad", nil))
	lists := database.NewMasterListStoreFromStore(f.srv.storeForWiring())
	for _, u := range []string{member.ID, other.ID} {
		require.NoError(t, lists.CreateElsewhere(database.MasterListElsewhere{ID: database.ElsewhereID(u, "k"), UserID: u, ListID: "l",
			Title: "Elsewhere of " + u, Authors: []string{"Far Author"}, Status: "finished", FinishedAt: "2020-05-01T00:00:00Z"}))
	}
	audiobooks.ForgetHidden()

	get := func(query string) historyAnswer {
		code, body := f.get(t, web.URL, f.member, "/api/v1/me/reading-history"+query)
		require.Equal(t, http.StatusOK, code, body)
		require.NotContains(t, body, "Zebra")
		require.NotContains(t, body, "Other's Book")
		var a historyAnswer
		require.NoError(t, json.Unmarshal([]byte(body), &a), body)
		return a
	}
	titles := func(a historyAnswer) (out []string) {
		for _, r := range a.Data.Rows {
			out = append(out, r.Title)
		}
		return out
	}

	all := get("")
	require.Equal(t, []string{"Another Book", "Two Versions", "=cmd()", "Open Book", "Elsewhere of " + member.ID, "Undated"}, titles(all))
	require.Equal(t, 1, all.Data.Undated)
	require.Equal(t, 1, all.Data.Unreadable)
	require.Equal(t, 1, all.Data.MissingBooks)
	require.Equal(t, []string{"Olive Openauthor"}, all.Data.Rows[3].Authors)
	require.Equal(t, []string{"Olive Openreader"}, all.Data.Rows[3].Narrators)
	require.True(t, all.Data.Rows[1].FinishedAt.Equal(newYear.AddDate(0, 3, 0)), "the first finish of two versions")
	require.True(t, all.Data.Rows[3].FinishedAt.Equal(newYear.AddDate(0, 0, -5)), "the first finish of a merged copy")

	require.Equal(t, []string{"Another Book", "Two Versions", "=cmd()", "Open Book", "Undated"}, titles(get("?elsewhere=false")))
	require.Equal(t, []string{"=cmd()"}, titles(get("?from=2026-01-01&to=2026-02-28&tz=America/New_York")))
	require.Equal(t, []string{"=cmd()"}, titles(get("?from=2026-01-01&to=2026-03-01")))
	require.Empty(t, titles(get("?status=in_progress")))

	code, body := f.get(t, web.URL, f.member, "/api/v1/me/reading-history?format=csv&tz=America/New_York")
	require.Equal(t, http.StatusOK, code)
	recs, err := csv.NewReader(strings.NewReader(body)).ReadAll()
	require.NoError(t, err)
	require.Len(t, recs, 7)
	require.Equal(t, "'=cmd()", recs[3][0])
	require.Equal(t, "2026-02-28", recs[3][7])
	require.Empty(t, recs[6][7])

	for _, q := range []string{"?status=nope", "?from=yesterday", "?format=xml", "?tz=Nowhere"} {
		code, _ := f.get(t, web.URL, f.member, "/api/v1/me/reading-history"+q)
		require.Equal(t, http.StatusBadRequest, code, q)
	}
	// The route it sits beside still answers.
	code, _ = f.get(t, web.URL, f.member, "/api/v1/me/finished")
	require.Equal(t, http.StatusOK, code)
}

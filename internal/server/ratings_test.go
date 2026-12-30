// file: internal/server/ratings_test.go
// guid: 7a3e2f1b-9c4d-4e8a-b6f0-1d5c2a0e3b7f

package server

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// call sends a JSON request as token and returns the answer.
func (f *mcpFixture) call(t *testing.T, token, method, path, body string) (int, string) {
	t.Helper()
	req := httptest.NewRequestWithContext(t.Context(), method, path, strings.NewReader(body))
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	w := httptest.NewRecorder()
	f.srv.router.ServeHTTP(w, req)
	return w.Code, w.Body.String()
}

func TestRating_EachPersonHasTheirOwn(t *testing.T) {
	f := newMCPFixture(t)
	// The rating everyone shared before, still on the book.
	b, err := f.store.GetBookByID(sweepOpen)
	require.NoError(t, err)
	b.UserRatingOverall, b.UserRatingNotes = new(1.0), new("shared note")
	_, err = f.store.UpdateBook(sweepOpen, b)
	require.NoError(t, err)

	viewer, path := f.as(t, "vera", auth.SeedRoleViewer), "/api/v1/audiobooks/"+sweepOpen+"/rating"
	rating := func(code int, body string) *database.UserRating {
		t.Helper()
		require.Equal(t, http.StatusOK, code, body)
		var a struct{ Data *database.UserRating }
		require.NoError(t, json.Unmarshal([]byte(body), &a))
		return a.Data
	}
	require.Nil(t, rating(f.call(t, viewer, http.MethodGet, path, "")), "the old shared rating is nobody's")

	// A viewer may rate, and another person's stars differ.
	r := rating(f.call(t, viewer, http.MethodPatch, path, `{"overall": 4.5, "story": 4, "performance": 5, "notes": "Great!"}`))
	require.Equal(t, []any{4.5, 4.0, 5.0, "Great!"}, []any{*r.Overall, *r.Story, *r.Performance, r.Notes})
	require.False(t, r.RatedAt.IsZero())
	rating(f.call(t, f.member, http.MethodPatch, path, `{"overall": 2}`))
	require.Equal(t, 4.5, *rating(f.call(t, viewer, http.MethodGet, path, "")).Overall)
	require.Equal(t, 2.0, *rating(f.call(t, f.member, http.MethodGet, path, "")).Overall)

	// null takes a part back; a part not named stays.
	r = rating(f.call(t, viewer, http.MethodPatch, path, `{"overall": null}`))
	require.Nil(t, r.Overall)
	require.Equal(t, 4.0, *r.Story)

	for body, want := range map[string]int{`{"overall": 6}`: 400, `{"story": 3.3}`: 400, `{"notes": "` + strings.Repeat("x", database.MaxRatingNotes+1) + `"}`: 400} {
		code, answer := f.call(t, viewer, http.MethodPatch, path, body)
		require.Equal(t, want, code, answer)
	}
	// A book hidden from them answers as one that does not exist.
	for _, id := range []string{sweepHidden, "no-such-book"} {
		code, _ := f.call(t, viewer, http.MethodPatch, "/api/v1/audiobooks/"+id+"/rating", `{"overall": 3}`)
		require.Equal(t, http.StatusNotFound, code, id)
		st, err := f.store.GetUserBookState(f.userID(t, viewer), id)
		require.NoError(t, err)
		require.Nil(t, st)
	}

	// The book itself shows no rating to anyone.
	for _, p := range []string{"/api/v1/audiobooks/" + sweepOpen, "/api/v1/audiobooks"} {
		code, body := f.call(t, f.admin, http.MethodGet, p, "")
		require.Equal(t, http.StatusOK, code, body)
		require.NotContains(t, body, "user_rating")
		require.NotContains(t, body, "shared note")
	}
	// A rating is not listening.
	code, body := f.call(t, viewer, http.MethodGet, "/api/v1/me/reading-history", "")
	require.Equal(t, http.StatusOK, code)
	require.NotContains(t, body, "Open Book")
}

type mcpRating struct {
	Overall, Story, Performance *float64
	Notes                       string
}

type mcpRated struct {
	Books []struct {
		ID            string
		Before, After *mcpRating
	}
}

func TestMCP_RateBooks(t *testing.T) {
	f := newMCPFixture(t)
	f.shelf(t, 4)
	long := strings.Repeat("n", 500)
	rate := func(books ...any) mcpRated {
		return toolAnswer[mcpRated](t, f, f.member, "rate_books", map[string]any{"books": books})
	}
	one := func(id string, more map[string]any) map[string]any {
		out := map[string]any{"id": id}
		for k, v := range more {
			out[k] = v
		}
		return out
	}
	got := rate(one("m0", map[string]any{"overall": 4.5, "notes": long}), map[string]any{"title": "Volume 2", "story": 2})
	require.Len(t, got.Books, 2)
	require.Nil(t, got.Books[0].Before)
	require.Equal(t, 4.5, *got.Books[0].After.Overall)
	require.Equal(t, 2.0, *got.Books[1].After.Story)

	type shown struct {
		ID     string
		Status string     `json:"my_status"`
		Rating *mcpRating `json:"my_rating"`
	}
	whole := toolAnswer[shown](t, f, f.member, "get_book", map[string]any{"id": "m0"})
	require.Equal(t, long, whole.Rating.Notes)
	require.Nil(t, toolAnswer[shown](t, f, f.admin, "get_book", map[string]any{"id": "m0"}).Rating, "someone else's stars are not mine")
	list := func(token, query string) (out []shown) {
		return toolAnswer[struct{ Books []shown }](t, f, token, "find_books", map[string]any{"query": query}).Books
	}
	high := list(f.member, "user_rating_overall:>=4")
	require.Len(t, high, 1)
	require.Equal(t, "m0", high[0].ID)
	require.Less(t, len(high[0].Rating.Notes), 300, "a list cuts the note")
	require.Empty(t, list(f.admin, "user_rating_overall:>=4"))

	// Marking shows the rated book as not started, and keeps the stars.
	m := toolAnswer[mcpMarks](t, f, f.member, "mark_books", map[string]any{"status": "read", "books": ids("m0")})
	require.Equal(t, "unstarted", m.Books[0].Before.Status)
	reading := toolAnswer[struct {
		Books []shown
	}](t, f, f.member, "my_reading", map[string]any{})
	require.Len(t, reading.Books, 1)
	require.Equal(t, 4.5, *reading.Books[0].Rating.Overall)

	// Taking it back; before is what undoes it.
	back := rate(one("m0", map[string]any{"clear": []string{"all"}}))
	require.Equal(t, 4.5, *back.Books[0].Before.Overall)
	require.Nil(t, back.Books[0].After)

	for _, bad := range [][]any{
		{one("m3", map[string]any{"overall": 3}), one("m0", map[string]any{"overall": 7})},
		{one("m3", map[string]any{"overall": 3}), one("nope", map[string]any{"overall": 3})},
		{one("m3", map[string]any{"overall": 3}), one(sweepHidden, map[string]any{"overall": 3})},
		{one("m3", map[string]any{"overall": 3}), map[string]any{"title": "Volume 4", "overall": 2}},
		{one("m3", nil)},
		{one("m3", map[string]any{"overall": 3, "clear": []string{"overall"}})},
		{one("m3", map[string]any{"clear": []string{"stars"}})},
		{},
	} {
		text, refused := f.tool(t, f.member, "rate_books", map[string]any{"books": bad})
		require.True(t, refused, "%v: %s", bad, text)
	}
	st, err := f.store.GetUserBookState(f.userID(t, f.member), "m3")
	require.NoError(t, err)
	require.Nil(t, st, "one bad book: none is written")
}

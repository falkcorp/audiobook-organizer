// file: internal/server/mcp_tools_test.go
// guid: d6fd39bc-9a39-4262-9784-0faaeb362899

package server

import (
	"encoding/json"
	"fmt"
	"net/http"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex/searchindextest"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/search"
)

func (f *mcpFixture) userID(t *testing.T, token string) string {
	t.Helper()
	s, err := f.store.GetSession(token)
	require.NoError(t, err)
	return s.UserID
}

// indexBooks gives the server a search index of the books it holds now.
func (f *mcpFixture) indexBooks(t *testing.T) {
	t.Helper()
	idx := searchindextest.NewIndex(t)
	sums, err := f.store.GetAllBookSummariesFiltered(0, 0, database.BookSummaryFilter{})
	require.NoError(t, err)
	books := make([]*database.Book, len(sums))
	for i := range sums {
		books[i], err = f.store.GetBookByID(sums[i].ID)
		require.NoError(t, err)
		doc := search.BookDocument{BookID: books[i].ID, Title: books[i].Title}
		if books[i].Genre != nil {
			doc.Genre = *books[i].Genre
		}
		if books[i].AuthorID != nil {
			a, err := f.store.GetAuthorByID(*books[i].AuthorID)
			require.NoError(t, err)
			doc.Author = a.Name
		}
		require.NoError(t, idx.IndexBook(doc))
	}
	f.srv.setSearchIndex(idx.Searcher)
	f.srv.audiobookService.SetSearchIndex(idx.Searcher)
	audiobooks.ForgetHidden()
}

// shelf adds books m0..m(n-1), "Volume 1".."Volume n" of one series.
func (f *mcpFixture) shelf(t *testing.T, n int) {
	t.Helper()
	yes, genre := true, "Science Fiction"
	author, err := f.store.CreateAuthor("Ann Writer")
	require.NoError(t, err)
	series, err := f.store.CreateSeries("The Volumes", &author.ID)
	require.NoError(t, err)
	for i := range n {
		num := i + 1
		_, err := f.store.CreateBook(&database.Book{ID: fmt.Sprintf("m%d", i), Title: fmt.Sprintf("Volume %d", num), FilePath: fmt.Sprintf("/lib/m/%d.m4b", i),
			AuthorID: &author.ID, SeriesID: &series.ID, SeriesSequence: &num, Genre: &genre, IsPrimaryVersion: &yes})
		require.NoError(t, err)
	}
	f.indexBooks(t)
}

func ids(list ...string) (out []any) {
	for _, id := range list {
		out = append(out, map[string]any{"id": id})
	}
	return out
}

type mcpMark struct {
	Status   string
	Finished *time.Time `json:"finished_at"`
}

type mcpMarks struct {
	Books []struct {
		ID            string
		Before, After mcpMark
	}
}

type mcpReading struct {
	Books []struct {
		ID, Title, Status string
		Finished          *time.Time `json:"finished_at"`
	}
	Total   int
	Undated int `json:"finished_without_a_date"`
	Note    string
	Next    string `json:"next_cursor"`
}

type mcpPlaylist struct {
	ID, Name, Kind, Rule, Note string
	Total                      int
	Gone                       int      `json:"not_available_to_you"`
	First                      []string `json:"first_titles"`
	Books                      []struct{ ID, Title string }
}

func TestMCP_MarkBooksAndReadThemBack(t *testing.T) {
	f := newMCPFixture(t)
	f.shelf(t, 4)
	mark := func(args map[string]any) mcpMarks { return toolAnswer[mcpMarks](t, f, f.member, "mark_books", args) }

	m := mark(map[string]any{"status": "read", "finished_on": "2024-07-31", "books": []any{map[string]any{"title": "Volume 1"}, map[string]any{"id": "m1"}}})
	require.Len(t, m.Books, 2)
	require.Equal(t, "unstarted", m.Books[0].Before.Status)
	require.Equal(t, "2024-07-31T12:00:00Z", m.Books[0].After.Finished.UTC().Format(time.RFC3339))

	// A known date is kept without one, and corrected with one.
	require.Equal(t, 2024, mark(map[string]any{"status": "read", "books": ids("m0")}).Books[0].After.Finished.Year())
	require.Equal(t, 2023, mark(map[string]any{"status": "read", "finished_on": "2023-01-02", "books": ids("m0")}).Books[0].After.Finished.Year())
	require.WithinDuration(t, time.Now(), *mark(map[string]any{"status": "read", "books": ids("m2")}).Books[0].After.Finished, time.Minute)
	require.Nil(t, mark(map[string]any{"status": "unread", "books": ids("m2")}).Books[0].After.Finished)
	mark(map[string]any{"status": "read", "books": ids("m2")})

	// One bad book: none is written.
	for _, bad := range []map[string]any{
		{"status": "read", "books": append(ids("m3"), map[string]any{"title": "no such book"})},
		{"status": "read", "books": ids("m3", sweepHidden)},
		{"status": "read", "books": ids("m3"), "finished_on": time.Now().AddDate(0, 0, 3).Format(time.DateOnly)},
		{"status": "read", "books": ids("m3"), "finished_on": "last summer"},
		{"status": "unread", "books": ids("m3"), "finished_on": "2024-07-31"},
		{"status": "done", "books": ids("m3")},
		{"status": "read", "books": []any{}},
	} {
		text, refused := f.tool(t, f.member, "mark_books", bad)
		require.True(t, refused, "%v: %s", bad, text)
	}
	st, err := f.store.GetUserBookState(f.userID(t, f.member), "m3")
	require.NoError(t, err)
	require.Nil(t, st)

	read := func(token string, args map[string]any) mcpReading {
		return toolAnswer[mcpReading](t, f, token, "my_reading", args)
	}
	all := read(f.member, map[string]any{})
	require.Equal(t, 3, all.Total)
	require.Equal(t, "Volume 3", all.Books[0].Title, "newest first")
	require.Zero(t, read(f.admin, map[string]any{}).Total, "someone else's marks are not mine")
	require.Equal(t, 1, read(f.member, map[string]any{"finished_from": "2024-01-01", "finished_to": "2024-12-31"}).Total)

	// The same rows as the download.
	code, body := f.get(t, f.web.URL, f.member, "/api/v1/me/reading-history")
	require.Equal(t, http.StatusOK, code)
	var export struct {
		Data struct {
			Rows []struct {
				ID string `json:"book_id"`
			}
		}
	}
	require.NoError(t, json.Unmarshal([]byte(body), &export))
	require.Len(t, export.Data.Rows, all.Total)
	for i, r := range export.Data.Rows {
		require.Equal(t, r.ID, all.Books[i].ID)
	}
	first := read(f.member, map[string]any{"limit": 2})
	require.Contains(t, first.Note, "3 in all")
	require.Len(t, read(f.member, map[string]any{"limit": 2, "cursor": first.Next}).Books, 1)

	// Undated finishes are counted, and said when a date range hides them.
	prev := database.UserBookState{UserID: f.userID(t, f.member), BookID: "m3", Status: database.UserBookStatusFinished}
	raw, err := json.Marshal(prev)
	require.NoError(t, err)
	require.NoError(t, f.store.SetRaw("ubs:"+prev.UserID+":m3", raw))
	require.NoError(t, f.store.SetUserBookState(&prev)) // already finished: stays undated
	dated := read(f.member, map[string]any{"finished_from": "2020-01-01"})
	require.Equal(t, 3, dated.Total)
	require.Equal(t, 1, dated.Undated)
	require.Contains(t, dated.Note, "no known date")

	type names struct {
		Names []struct {
			Name     string
			Books    int
			Finished int `json:"i_finished"`
		}
	}
	open := map[string]any{"kind": "series", "unfinished_only": true}
	require.Empty(t, toolAnswer[names](t, f, f.member, "browse", open).Names, "all four are finished")
	mark(map[string]any{"status": "unread", "books": ids("m3")})
	left := toolAnswer[names](t, f, f.member, "browse", open).Names
	require.Len(t, left, 1)
	require.Equal(t, 4, left[0].Books)
	require.Equal(t, 3, left[0].Finished)
	require.Len(t, toolAnswer[names](t, f, f.member, "browse", map[string]any{"kind": "authors", "contains": "ann w"}).Names, 1)
	for _, bad := range []map[string]any{{"kind": "genres"}, {"kind": "authors", "unfinished_only": true}, {"kind": "tags", "cursor": "-1"}} {
		_, refused := f.tool(t, f.member, "browse", bad)
		require.True(t, refused, bad)
	}
}

// Marking and an app's progress sync at the same moment lose neither.
func TestMCP_MarkBooksBesideASync(t *testing.T) {
	f := newMCPFixture(t)
	f.shelf(t, 1)
	id, secs := f.userID(t, f.member), 1000
	require.NoError(t, f.store.CreateBookFile(&database.BookFile{ID: "seg", BookID: "m0", FilePath: "/lib/m/0.m4b", Format: "m4b", Duration: &secs}))
	var wg sync.WaitGroup
	for i := range 8 {
		wg.Go(func() {
			req, err := http.NewRequest(http.MethodPost, f.web.URL+"/api/v1/audiobooks/m0/position",
				strings.NewReader(fmt.Sprintf(`{"segment_id":"seg","position_seconds":%d}`, 100+i)))
			if err == nil {
				req.Header.Set("Authorization", "Bearer "+f.member)
				req.Header.Set("Content-Type", "application/json")
				var res *http.Response
				if res, err = http.DefaultClient.Do(req); err == nil {
					_ = res.Body.Close()
				}
			}
			if err != nil {
				t.Error(err)
			}
		})
	}
	toolAnswer[mcpMarks](t, f, f.member, "mark_books", map[string]any{"status": "read", "finished_on": "2024-07-31", "books": ids("m0")})
	wg.Wait()
	st, err := f.store.GetUserBookState(id, "m0")
	require.NoError(t, err)
	require.Equal(t, database.UserBookStatusFinished, st.Status)
	require.Equal(t, 2024, st.FinishedAt.Year())
}

func TestMCP_Playlists(t *testing.T) {
	f := newMCPFixture(t)
	f.shelf(t, 12)
	save := func(token string, args map[string]any) mcpPlaylist {
		return toolAnswer[mcpPlaylist](t, f, token, "save_playlist", args)
	}
	show := func(token, name string) mcpPlaylist {
		return toolAnswer[mcpPlaylist](t, f, token, "get_playlist", map[string]any{"playlist": name, "limit": 100})
	}
	refusal := func(token, tool string, args map[string]any) string {
		t.Helper()
		text, refused := f.tool(t, token, tool, args)
		require.True(t, refused, "%s %v: %s", tool, args, text)
		return text
	}

	// Dynamic: "my unread science fiction".
	toolAnswer[mcpMarks](t, f, f.member, "mark_books", map[string]any{"status": "read", "books": ids("m0")})
	rule := map[string]any{"genre": "science", "status": "unstarted"}
	found := toolAnswer[mcpBooks](t, f, f.member, "find_books", rule)
	pl := save(f.member, map[string]any{"name": "Unread SF", "genre": "science", "status": "unstarted"})
	require.Equal(t, "dynamic", pl.Kind)
	require.Equal(t, 11, pl.Total)
	require.Equal(t, found.Total, pl.Total, "what was found is what is saved")
	require.Len(t, pl.First, 10)
	// Audiobookshelf apps are served the stored list, filled on save.
	stored, err := f.store.GetUserPlaylist(pl.ID)
	require.NoError(t, err)
	require.Len(t, stored.MaterializedBookIDs, 11)
	toolAnswer[mcpMarks](t, f, f.member, "mark_books", map[string]any{"status": "read", "books": ids("m1")})
	require.Equal(t, 10, show(f.member, "unread sf").Total, "it follows the marks")
	require.Equal(t, 3, save(f.member, map[string]any{"playlist": "Unread SF", "limit": 3, "sort": "title", "descending": true}).Total)
	require.Equal(t, "Volume 9", show(f.member, pl.ID).Books[0].Title)
	require.Equal(t, 1, save(f.member, map[string]any{"name": "By title", "title": "volume 12"}).Total)
	require.Contains(t, save(f.member, map[string]any{"name": "Nothing", "author": "nobody"}).Note, "Nothing matches")
	// A rule of one's own choosing says nothing about a hidden book.
	probe := save(f.member, map[string]any{"name": "Probe", "title": "Zebra"})
	require.Zero(t, probe.Total)
	require.Zero(t, show(f.member, "Probe").Gone)

	// Fixed.
	fixed := save(f.member, map[string]any{"name": "Road trip", "books": ids("m2", "m0", "m1")})
	require.Equal(t, "fixed", fixed.Kind)
	require.Equal(t, []string{"Volume 3", "Volume 1", "Volume 2"}, fixed.First)
	change := func(args map[string]any) mcpPlaylist {
		args["playlist"] = "road trip"
		return toolAnswer[mcpPlaylist](t, f, f.member, "change_playlist_books", args)
	}
	require.Equal(t, 5, change(map[string]any{"action": "add", "books": ids("m3", "m4", "m0")}).Total)
	require.Equal(t, 4, change(map[string]any{"action": "remove", "books": []any{map[string]any{"title": "volume 5"}}}).Total)
	require.Equal(t, "Volume 4", change(map[string]any{"action": "move", "position": 1, "books": ids("m3")}).First[0])
	require.Equal(t, "Volume 4", change(map[string]any{"action": "move", "position": 9, "books": ids("m3")}).First[3])
	require.Equal(t, "Holiday", save(f.member, map[string]any{"playlist": "road trip", "name": "Holiday"}).Name)

	// Two changes at once both land.
	var wg sync.WaitGroup
	for _, id := range []string{"m6", "m7"} {
		wg.Go(func() {
			if text, refused := f.tool(t, f.member, "change_playlist_books", map[string]any{"playlist": "Holiday", "action": "add", "books": ids(id)}); refused {
				t.Error(text)
			}
		})
	}
	wg.Wait()
	require.Equal(t, 6, show(f.member, "Holiday").Total)

	// A book that is gone is counted on a fixed list.
	_, err = f.store.ModifyBook("m6", func(b *database.Book) error { yes := true; b.MarkedForDeletion = &yes; return nil })
	require.NoError(t, err)
	require.Equal(t, 1, show(f.member, "Holiday").Gone)

	// Other people's playlists do not exist, except for their name.
	guest := f.as(t, "guest", auth.SeedRoleViewer)
	require.Contains(t, refusal(guest, "get_playlist", map[string]any{"playlist": fixed.ID}), "no playlist")
	require.Contains(t, refusal(guest, "change_playlist_books", map[string]any{"playlist": "Holiday", "action": "add", "books": ids("m1")}), "no playlist")
	require.Contains(t, refusal(guest, "save_playlist", map[string]any{"name": "holiday", "books": ids("m1")}), "not available")
	require.Contains(t, refusal(f.member, "save_playlist", map[string]any{"name": "holiday", "books": ids("m1")}), "already has")
	require.Contains(t, refusal(f.member, "save_playlist", map[string]any{"playlist": "By title", "name": "Holiday"}), "already has")

	before, _, err := f.store.ListUserPlaylistsForUser(f.userID(t, f.member), "", 0, 0)
	require.NoError(t, err)
	for _, bad := range []map[string]any{
		{"name": "x"}, {"books": ids("m1")}, {"name": "x", "books": ids("m1"), "genre": "science"},
		{"name": "x", "books": ids("m1", sweepHidden)}, {"name": "x", "query": "codec:flac"}, {"name": "x", "query": "(broken"},
		{"name": "x", "status": "done"}, {"name": "x", "genre": "science", "sort": "narrator"}, {"name": "x", "genre": "science", "limit": -1},
		{"playlist": "Holiday"}, {"playlist": "Holiday", "genre": "science"}, {"playlist": "Holiday", "books": ids("m1")}, {"playlist": "nope", "name": "y"},
	} {
		refusal(f.member, "save_playlist", bad)
	}
	for _, bad := range []map[string]any{
		{"playlist": "Unread SF", "action": "add", "books": ids("m1")}, {"playlist": "Holiday", "action": "sort", "books": ids("m1")},
		{"playlist": "Holiday", "action": "move", "books": ids("m1")}, {"playlist": "Holiday", "action": "remove", "books": ids("m11")},
		{"playlist": "Holiday", "action": "add", "books": ids(sweepHidden)},
	} {
		refusal(f.member, "change_playlist_books", bad)
	}
	after, _, err := f.store.ListUserPlaylistsForUser(f.userID(t, f.member), "", 0, 0)
	require.NoError(t, err)
	require.Equal(t, before, after, "a refused call writes nothing")

	// While the index loads, a dynamic list is "not yet", never "empty".
	f.srv.setSearchIndex(nil)
	require.Contains(t, refusal(f.member, "get_playlist", map[string]any{"playlist": "Unread SF"}), "Try again shortly")
	require.Contains(t, save(f.member, map[string]any{"name": "Later", "genre": "science"}).Note, "It was saved")
}

// The web routes refuse a book the caller cannot see, as they do one that is
// not there.
func TestPlaylistRoutes_RefuseBooksOneCannotSee(t *testing.T) {
	f := newMCPFixture(t)
	f.shelf(t, 1)
	post := func(path, body string) int {
		req, err := http.NewRequest(http.MethodPost, f.web.URL+path, strings.NewReader(body))
		require.NoError(t, err)
		req.Header.Set("Authorization", "Bearer "+f.member)
		req.Header.Set("Content-Type", "application/json")
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		return res.StatusCode
	}
	pl, err := f.store.CreateUserPlaylist(&database.UserPlaylist{Name: "p", Type: database.UserPlaylistTypeStatic, CreatedByUserID: f.userID(t, f.member)})
	require.NoError(t, err)
	for _, id := range []string{sweepHidden, "no-such-book"} {
		require.Equal(t, http.StatusBadRequest, post("/api/v1/playlists", `{"name":"q","type":"static","book_ids":["`+id+`"]}`))
		require.Equal(t, http.StatusBadRequest, post("/api/v1/playlists/"+pl.ID+"/books", `{"book_ids":["m0","`+id+`"]}`))
	}
	require.Equal(t, http.StatusOK, post("/api/v1/playlists/"+pl.ID+"/books", `{"book_ids":["m0"]}`))
}

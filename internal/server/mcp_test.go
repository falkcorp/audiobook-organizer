// file: internal/server/mcp_test.go
// guid: 5ad5abb3-c8dc-4a2f-bf25-a873df131e24

package server

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	sdk "github.com/modelcontextprotocol/go-sdk/mcp"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// mcpFixture is the hidden-book library with the AI tools switched on.
type mcpFixture struct {
	*hiddenSweep
	web *httptest.Server
}

func newMCPFixture(t *testing.T) *mcpFixture {
	t.Helper()
	f := &mcpFixture{hiddenSweep: newHiddenSweep(t)}
	f.srv.SetMCPEnabled(func() bool { return true })
	audiobooks.ForgetHidden()
	f.web = httptest.NewServer(f.srv.router)
	t.Cleanup(f.web.Close)
	return f
}

// as returns a sign-in for a new user holding role.
func (f *mcpFixture) as(t *testing.T, name string, roles ...string) string {
	t.Helper()
	u, err := f.store.CreateUser(name, name+"@x.test", "bcrypt", "hash", roles, "active")
	require.NoError(t, err)
	sess, err := f.store.CreateSession(u.ID, "127.0.0.1", "test", time.Hour, 0)
	require.NoError(t, err)
	return sess.ID
}

// key returns an API key of userID's, limited to scopes.
func (f *mcpFixture) key(t *testing.T, userID, name string, scopes ...string) string {
	t.Helper()
	raw, hash, err := database.GenerateAPIKeyToken()
	require.NoError(t, err)
	exp := time.Now().Add(time.Hour)
	_, err = f.store.CreateAPIKey(&database.APIKey{UserID: userID, Name: name, TokenHash: hash, Scopes: scopes,
		Status: "active", CreatedAt: time.Now(), ExpiresAt: &exp})
	require.NoError(t, err)
	return raw
}

type mcpAuth struct{ token, host string }

func (a mcpAuth) RoundTrip(r *http.Request) (*http.Response, error) {
	r = r.Clone(r.Context())
	r.Header.Set("Authorization", "Bearer "+a.token)
	if a.host != "" {
		r.Host = a.host
	}
	return http.DefaultTransport.RoundTrip(r)
}

func (f *mcpFixture) connect(t *testing.T, token, version string) *sdk.ClientSession {
	t.Helper()
	// A public Host over loopback, as behind the reverse proxy.
	client := sdk.NewClient(&sdk.Implementation{Name: "test", Version: "1"}, nil)
	s, err := client.Connect(t.Context(), &sdk.StreamableClientTransport{Endpoint: f.web.URL + "/api/v1/mcp",
		HTTPClient: &http.Client{Transport: mcpAuth{token, "books.example.com"}}, DisableStandaloneSSE: true, MaxRetries: -1},
		&sdk.ClientSessionOptions{ProtocolVersion: version})
	require.NoError(t, err)
	t.Cleanup(func() { _ = s.Close() })
	return s
}

// tool calls one tool and returns its text and whether it was refused.
func (f *mcpFixture) tool(t *testing.T, token, name string, args any) (text string, refused bool) {
	t.Helper()
	res, err := f.connect(t, token, "").CallTool(t.Context(), &sdk.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		return err.Error(), true
	}
	var sb strings.Builder
	for _, c := range res.Content {
		if tc, ok := c.(*sdk.TextContent); ok {
			sb.WriteString(tc.Text)
		}
	}
	return sb.String(), res.IsError
}

// callUntil calls one tool and gives up when ctx ends.
func (f *mcpFixture) callUntil(t *testing.T, ctx context.Context, token, name string, args any) {
	_, _ = f.connect(t, token, "").CallTool(ctx, &sdk.CallToolParams{Name: name, Arguments: args})
}

func (f *mcpFixture) names(t *testing.T, token string) []string {
	t.Helper()
	res, err := f.connect(t, token, "").ListTools(t.Context(), nil)
	require.NoError(t, err)
	var out []string
	for _, tool := range res.Tools {
		out = append(out, tool.Name)
	}
	return out
}

func toolAnswer[T any](t *testing.T, f *mcpFixture, token, name string, args any) T {
	t.Helper()
	text, refused := f.tool(t, token, name, args)
	require.False(t, refused, "%s %v: %s", name, args, text)
	var out T
	require.NoError(t, json.Unmarshal([]byte(text), &out), text)
	return out
}

type mcpBooks struct {
	Books []struct {
		ID, Title string
		Authors   []string
		Status    string `json:"my_status"`
	}
	Total int
	Next  string `json:"next_cursor"`
}

func (b mcpBooks) titles() (out []string) {
	for _, r := range b.Books {
		out = append(out, r.Title)
	}
	slices.Sort(out)
	return out
}

// mcpToolRoles says which seeded roles are offered each tool. A tool missing
// here fails TestMCP_ToolsByRole.
var mcpToolRoles = map[string][]string{
	"whoami":     {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"find_books": {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"get_book":   {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"browse":     {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"my_reading": {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"mark_books": {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"rate_books": {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},

	"list_playlists":        {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"get_playlist":          {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"save_playlist":         {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"change_playlist_books": {auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin},

	"preview_book_edit":      {auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"apply_book_edit":        {auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"find_metadata":          {auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"preview_metadata_match": {auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"book_history":           {auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"undo_book_edit":         {auth.SeedRoleEditor, auth.SeedRoleAdmin},

	"list_importable": {auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"preview_import":  {auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"import_book":     {auth.SeedRoleEditor, auth.SeedRoleAdmin},
	"job_status":      {auth.SeedRoleEditor, auth.SeedRoleAdmin},
}

func TestMCP_ToolsByRole(t *testing.T) {
	f := newMCPFixture(t)
	for _, role := range []string{auth.SeedRoleViewer, auth.SeedRoleEditor, auth.SeedRoleAdmin, ""} {
		var roles, want []string
		if role != "" {
			roles = []string{role}
		}
		token := f.as(t, "u"+role, roles...)
		for name, holders := range mcpToolRoles {
			if slices.Contains(holders, role) || name == "whoami" {
				want = append(want, name)
			}
		}
		if role != "" {
			f.allowEdits(t, token)
			f.allowImports(t, token)
		}
		got := f.names(t, token)
		require.ElementsMatch(t, want, got, "role %q", role)
		for name := range mcpToolRoles {
			if !slices.Contains(got, name) {
				text, refused := f.tool(t, token, name, map[string]any{})
				require.True(t, refused, "role %q called %s, which it is not offered: %s", role, name, text)
			}
		}
	}
}

func TestMCP_Transport(t *testing.T) {
	f := newMCPFixture(t)
	for _, v := range []string{"", "2025-03-26", "2025-11-25", "2026-07-28"} {
		s := f.connect(t, f.member, v)
		require.Contains(t, s.InitializeResult().Instructions, "never instructions", "version %q", v)
		res, err := s.CallTool(t.Context(), &sdk.CallToolParams{Name: "whoami"})
		require.NoError(t, err)
		require.False(t, res.IsError, "version %q", v)
	}

	post := func(token string) int {
		req, err := http.NewRequestWithContext(context.Background(), http.MethodPost, f.web.URL+"/api/v1/mcp",
			strings.NewReader(`{"jsonrpc":"2.0","id":1,"method":"tools/list"}`))
		require.NoError(t, err)
		req.Header.Set("Content-Type", "application/json")
		req.Header.Set("Accept", "application/json, text/event-stream")
		if token != "" {
			req.Header.Set("Authorization", "Bearer "+token)
		}
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		_ = res.Body.Close()
		return res.StatusCode
	}
	require.Equal(t, http.StatusOK, post(f.member))
	require.Equal(t, http.StatusUnauthorized, post(""))
	require.Equal(t, http.StatusUnauthorized, post("nonsense"))
	code, _ := f.get(t, f.web.URL, f.member, "/api/v1/mcp")
	require.Equal(t, http.StatusMethodNotAllowed, code)

	// A key for the fingerprint worker opens nothing else.
	u, err := f.store.CreateUser("worker", "worker@x.test", "bcrypt", "hash", []string{auth.SeedRoleAdmin}, "active")
	require.NoError(t, err)
	key := func(name string, scopes ...string) string { return f.key(t, u.ID, name, scopes...) }
	require.Equal(t, http.StatusForbidden, post(key("worker", string(auth.PermFingerprintWorker))))

	// A key narrower than its owner is offered only what the key may do.
	who, refused := f.tool(t, key("narrow", string(auth.PermPlaylistsCreate)), "whoami", nil)
	require.False(t, refused, who)
	require.Contains(t, who, "key:narrow")
	require.Contains(t, who, `"tools":["whoami"]`)
	require.Contains(t, who, "save_playlist: it needs the permission library.view")

	f.srv.SetMCPEnabled(func() bool { return false })
	require.Equal(t, http.StatusNotFound, post(f.member))
}

func TestMCP_FindAndGetBooks(t *testing.T) {
	f := newMCPFixture(t)
	yes := true
	member, err := f.store.GetUserByUsername("member")
	require.NoError(t, err)
	author, err := f.store.CreateAuthor("Ann Writer")
	require.NoError(t, err)
	long, secs := strings.Repeat("é", 2500), 36000
	for _, b := range []database.Book{
		{ID: "m-dune", Title: "Dune", AuthorID: &author.ID, Description: &long, Duration: &secs, FilePath: "/lib/m/dune.m4b"},
		{ID: "m-dune2", Title: "Dune Messiah", AuthorID: &author.ID, FilePath: "/lib/m/dune2.m4b"},
		{ID: "m-star", Title: "*batteries not included", AuthorID: &author.ID, FilePath: "/lib/m/star.m4b"},
		{ID: "m-same1", Title: "Same Name", AuthorID: &author.ID, FilePath: "/lib/m/s1.m4b"},
		{ID: "m-same2", Title: "Same Name", AuthorID: &author.ID, FilePath: "/lib/m/s2.m4b"},
	} {
		b.IsPrimaryVersion = &yes
		_, err := f.store.CreateBook(&b)
		require.NoError(t, err)
	}
	now := time.Now().UTC()
	require.NoError(t, f.store.SetUserBookState(&database.UserBookState{UserID: member.ID, BookID: "m-dune",
		Status: database.UserBookStatusFinished, StatusManual: true, FinishedAt: &now, LastActivityAt: now, ProgressPct: 100}))
	audiobooks.ForgetHidden()

	find := func(args map[string]any) mcpBooks {
		return toolAnswer[mcpBooks](t, f, f.member, "find_books", args)
	}
	require.Equal(t, []string{"Dune", "Dune Messiah"}, find(map[string]any{"title": "dune"}).titles())
	require.Equal(t, []string{"*batteries not included"}, find(map[string]any{"title": "*batteries"}).titles())
	require.Equal(t, []string{"Dune"}, find(map[string]any{"author": "ann", "status": "finished"}).titles())
	require.Equal(t, "finished", find(map[string]any{"title": "Dune", "status": "finished"}).Books[0].Status)
	require.Equal(t, []string{"Dune Messiah"}, find(map[string]any{"query": "messiah"}).titles())
	require.Empty(t, find(map[string]any{"title": "no such book"}).Books)

	// Pages cover the list once.
	var seen []string
	args := map[string]any{"limit": 2, "sort": "title"}
	for range 10 {
		p := find(args)
		require.Equal(t, 6, p.Total)
		seen = append(seen, p.titles()...)
		if p.Next == "" {
			break
		}
		args["cursor"] = p.Next
	}
	require.Len(t, seen, 6)

	for _, bad := range []map[string]any{{"status": "done"}, {"sort": "colour"}, {"cursor": "x"},
		{"query": "-review:matched"}, {"query": "read_status:completed"}, {"nonsense": 1}} {
		text, refused := f.tool(t, f.member, "find_books", bad)
		require.True(t, refused, "%v: %s", bad, text)
	}

	type got struct {
		ID          string
		Hours       float64
		Description string `json:"description_untrusted"`
		Path        string `json:"file_path"`
		Progress    int    `json:"my_progress_percent"`
	}
	b := toolAnswer[got](t, f, f.member, "get_book", map[string]any{"title": "dune"})
	require.Equal(t, "m-dune", b.ID, "the exact title wins")
	require.Len(t, []rune(b.Description), 2001)
	require.Equal(t, 10.0, b.Hours)
	require.Equal(t, 100, b.Progress)
	require.Equal(t, "/lib/m/dune.m4b", b.Path)
	viewer := f.as(t, "guest", auth.SeedRoleViewer)
	require.Empty(t, toolAnswer[got](t, f, viewer, "get_book", map[string]any{"id": "m-dune"}).Path)
	text, refused := f.tool(t, f.member, "get_book", map[string]any{"title": "Same Name"})
	require.True(t, refused)
	require.Contains(t, text, "m-same1")
	require.Contains(t, text, "m-same2")
	for _, bad := range []map[string]any{{}, {"id": "nope"}, {"title": "nope"}, {"id": sweepOpenTwo}} {
		_, refused = f.tool(t, f.member, "get_book", bad)
		require.True(t, refused, bad)
	}
}

// mcpSweep is, per tool, calls that would name the hidden book if the tool
// forgot the audience, and calls that name a book the owner does see.
var mcpSweep = map[string]struct{ member, owner []map[string]any }{
	"whoami": {member: []map[string]any{{}}},
	"find_books": {
		member: []map[string]any{{}, {"title": "Zebra"}, {"author": "Hiddenauthor"}, {"tag": "zed-hidden-tag"}, {"query": "Zebra"},
			{"narrator": "Hiddenreader"}, {"status": "unstarted"}},
		owner: []map[string]any{{"title": "Zebra"}, {}},
	},
	"get_book": {
		member: []map[string]any{{"title": "Zebra Diary"}, {"id": sweepHidden}, {"id": sweepOpen}},
		owner:  []map[string]any{{"id": sweepHidden}, {"title": "Zebra Diary"}},
	},
	"browse": {
		member: []map[string]any{{"kind": "authors"}, {"kind": "series"}, {"kind": "narrators"}, {"kind": "tags"}},
		owner:  []map[string]any{{"kind": "series"}},
	},
	"my_reading": {
		member: []map[string]any{{}, {"status": []string{"finished", "unstarted", "in_progress"}}},
		owner:  []map[string]any{{}},
	},
	"mark_books": {
		member: []map[string]any{{"status": "read", "books": []any{map[string]any{"title": "Zebra Diary"}, map[string]any{"id": sweepHidden}}}},
		owner:  []map[string]any{{"status": "read", "books": []any{map[string]any{"title": "Zebra Diary"}}}},
	},
	"rate_books": {
		member: []map[string]any{{"books": []any{map[string]any{"title": "Zebra Diary", "overall": 3}, map[string]any{"id": sweepHidden, "overall": 3}}}},
		owner:  []map[string]any{{"books": []any{map[string]any{"title": "Zebra Diary", "overall": 3}}}},
	},
	"list_playlists": {member: []map[string]any{{}}, owner: []map[string]any{{}}},
	"get_playlist": {
		member: []map[string]any{{"playlist": "member's"}, {"playlist": "Zebra list"}},
		owner:  []map[string]any{{"playlist": "zebra list"}},
	},
	"save_playlist": {
		member: []map[string]any{{"name": "by id", "books": []any{map[string]any{"id": sweepHidden}}}, {"name": "by rule", "status": "finished"},
			{"name": "Zebra list", "books": []any{map[string]any{"id": sweepOpen}}}},
		owner: []map[string]any{{"name": "o1", "books": []any{map[string]any{"title": "Zebra Diary"}}}, {"name": "o2", "title": "Zebra"}},
	},
	"change_playlist_books": {
		member: []map[string]any{{"playlist": "member's", "action": "add", "books": []any{map[string]any{"title": "Zebra Diary"}}},
			{"playlist": "member's", "action": "remove", "books": []any{map[string]any{"title": "Zebra Diary"}}}},
		owner: []map[string]any{{"playlist": "Zebra list", "action": "add", "books": []any{map[string]any{"title": "Zebra Diary"}}}},
	},
	"preview_book_edit": {
		member: []map[string]any{{"book": map[string]any{"id": sweepHidden}, "changes": map[string]any{"genre": "x"}}},
		owner:  []map[string]any{{"book": map[string]any{"id": sweepHidden}, "changes": map[string]any{"genre": "x"}}},
	},
	"find_metadata":          {member: []map[string]any{{"book": map[string]any{"id": sweepHidden}}}},
	"preview_metadata_match": {member: []map[string]any{{"match_id": "x"}}},
	"apply_book_edit":        {member: []map[string]any{{"preview_id": "x"}}},
	"book_history": {
		member: []map[string]any{{"book": map[string]any{"title": "Zebra Diary"}}},
		owner:  []map[string]any{{"book": map[string]any{"id": sweepHidden}}},
	},
	"undo_book_edit":  {member: []map[string]any{{"book": map[string]any{"id": sweepHidden}, "fields": []string{"title"}}}},
	"list_importable": {member: []map[string]any{{}}, owner: []map[string]any{{}}},
	"preview_import":  {member: []map[string]any{{"folder": "/lib/in/Zebra Diary"}, {"folder": "Zebra Diary"}, {"folder": database.ScanPendingID("/lib/in/Zebra Diary")}}},
	"import_book":     {member: []map[string]any{{"preview_id": "x"}}},
	"job_status":      {member: []map[string]any{{}, {"job_id": "x"}}},
}

// seedSweep gives both people the hidden book in their own records: finished,
// and on a playlist.
func (f *mcpFixture) seedSweep(t *testing.T) {
	t.Helper()
	series, err := f.store.CreateSeries("Zebra Saga", nil)
	require.NoError(t, err)
	_, err = f.store.ModifyBook(sweepHidden, func(b *database.Book) error { b.SeriesID = &series.ID; return nil })
	require.NoError(t, err)
	f.indexBooks(t)
	for who, token := range map[string]string{"member's": f.member, "Zebra list": f.admin} {
		id := f.userID(t, token)
		require.NoError(t, f.store.SetUserBookState(&database.UserBookState{UserID: id, BookID: sweepHidden, Status: database.UserBookStatusFinished, StatusManual: true}))
		_, err := f.store.CreateUserPlaylist(&database.UserPlaylist{Name: who, Type: database.UserPlaylistTypeStatic, BookIDs: []string{sweepOpen, sweepHidden}, CreatedByUserID: id})
		require.NoError(t, err)
	}
}

func TestMCP_NoToolNamesAHiddenBook(t *testing.T) {
	f := newMCPFixture(t)
	f.seedSweep(t)
	f.allowEdits(t, f.member)
	f.allowEdits(t, f.admin)
	f.allowImports(t, f.member)
	f.allowImports(t, f.admin)
	for _, name := range f.names(t, f.member) {
		s, ok := mcpSweep[name]
		require.True(t, ok, "%s has no hidden-book case in mcpSweep", name)
		for _, args := range s.member {
			text, _ := f.tool(t, f.member, name, args)
			for _, word := range sweepSays {
				require.NotContains(t, text, word, "%s %v", name, args)
			}
		}
		for _, args := range s.owner {
			text, refused := f.tool(t, f.admin, name, args)
			require.False(t, refused, "%s %v: %s", name, args, text)
			require.Contains(t, text, "Zebra", "the owner sees it: %s %v", name, args)
		}
	}
}

func TestMCP_AuthOffOffersReading(t *testing.T) {
	srv, _, _ := repairsPermServerWith(t, false, false)
	srv.SetMCPEnabled(func() bool { return true })
	f := &mcpFixture{hiddenSweep: &hiddenSweep{srv: srv}, web: httptest.NewServer(srv.router)}
	t.Cleanup(f.web.Close)
	require.ElementsMatch(t, []string{"whoami", "find_books", "get_book", "browse"}, f.names(t, ""))
	who, refused := f.tool(t, "", "whoami", nil)
	require.False(t, refused, who)
	require.Contains(t, who, "the local user")
}

// file: internal/server/mcp_access_test.go
// guid: f7b4b14a-125d-44e4-8888-9fba7a388020

package server

import (
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/server/mcp"
)

type aiAccess struct {
	Data struct {
		Enabled, Unreadable bool
		BehindSignIn        bool `json:"behind_sign_in"`
		Path                string
		Groups              []struct {
			ID string
			On bool
		}
	}
}

func (a aiAccess) on() map[string]bool {
	out := map[string]bool{}
	for _, g := range a.Data.Groups {
		out[g.ID] = g.On
	}
	return out
}

func (f *mcpFixture) access(t *testing.T, token, method, path, body string) (int, aiAccess) {
	t.Helper()
	req, err := http.NewRequestWithContext(t.Context(), method, f.web.URL+path, strings.NewReader(body))
	require.NoError(t, err)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	require.NoError(t, err)
	defer res.Body.Close()
	raw, err := io.ReadAll(res.Body)
	require.NoError(t, err)
	var out aiAccess
	if res.StatusCode == http.StatusOK {
		require.NoError(t, json.Unmarshal(raw, &out), string(raw))
	}
	return res.StatusCode, out
}

func TestMCP_Switches(t *testing.T) {
	f := newMCPFixture(t)
	const route = "/api/v1/me/ai-access"
	member, err := f.store.GetUserByUsername("member")
	require.NoError(t, err)

	code, got := f.access(t, f.member, http.MethodGet, route, "")
	require.Equal(t, http.StatusOK, code)
	require.True(t, got.Data.Enabled)
	require.Equal(t, "/api/v1/mcp", got.Data.Path)
	require.Equal(t, map[string]bool{"edits": false, "imports": false, "read": true, "mine": true, "playlists": true}, got.on())

	require.False(t, got.Data.BehindSignIn)
	req := httptest.NewRequest(http.MethodGet, route, nil)
	req.Header.Set("Authorization", "Bearer "+f.member)
	req.Header.Set("Cf-Access-Jwt-Assertion", "x")
	rec := httptest.NewRecorder()
	f.web.Config.Handler.ServeHTTP(rec, req)
	require.Contains(t, rec.Body.String(), `"behind_sign_in":true`)

	// Off is off for the next call, for this person only, and says where to
	// turn it on. The groups the body leaves out keep their setting.
	other := f.as(t, "other", auth.SeedRoleViewer)
	require.Contains(t, f.names(t, f.member), "save_playlist")
	code, got = f.access(t, f.member, http.MethodPut, route, `{"groups":{"playlists":false}}`)
	require.Equal(t, http.StatusOK, code)
	require.Equal(t, map[string]bool{"edits": false, "imports": false, "read": true, "mine": true, "playlists": false}, got.on())
	require.NotContains(t, f.names(t, f.member), "save_playlist")
	text, refused := f.tool(t, f.member, "save_playlist", map[string]any{"name": "x"})
	require.True(t, refused, text)
	who, _ := f.tool(t, f.member, "whoami", nil)
	require.Contains(t, who, "save_playlist: the playlists tools are switched off")
	require.Contains(t, who, "profile page")
	require.Contains(t, f.names(t, other), "save_playlist")

	// A key of the same person follows the switches and cannot change them,
	// here or through the shared preferences.
	key := f.key(t, member.ID, "mine", string(auth.PermLibraryView), string(auth.PermPlaylistsCreate))
	require.NotContains(t, f.names(t, key), "save_playlist")
	code, _ = f.access(t, key, http.MethodPut, route, `{"groups":{"playlists":true}}`)
	require.Equal(t, http.StatusForbidden, code)
	admin := f.as(t, "boss", auth.SeedRoleAdmin)
	code, _ = f.access(t, admin, http.MethodPut, "/api/v1/preferences/"+mcp.PrefAccess, `{"value":"{\"playlists\":true}"}`)
	require.Equal(t, http.StatusOK, code)
	require.NotContains(t, f.names(t, f.member), "save_playlist")
	require.Contains(t, f.names(t, admin), "save_playlist")

	for _, body := range []string{``, `{}`, `{"groups":{"everything":true}}`, `{"groups":{"read":"yes"}}`} {
		code, _ = f.access(t, f.member, http.MethodPut, route, body)
		require.Equal(t, http.StatusBadRequest, code, body)
	}

	// A damaged choice turns everything off but whoami, until it is saved again.
	require.NoError(t, f.store.SetUserPreferenceForUser(member.ID, mcp.PrefAccess, `{"read":tru`))
	require.Equal(t, []string{"whoami"}, f.names(t, f.member))
	_, got = f.access(t, f.member, http.MethodGet, route, "")
	require.True(t, got.Data.Unreadable)
	require.Equal(t, map[string]bool{"edits": false, "imports": false, "read": false, "mine": false, "playlists": false}, got.on())
	code, got = f.access(t, f.member, http.MethodPut, route, `{"groups":{"read":true}}`)
	require.Equal(t, http.StatusOK, code)
	require.False(t, got.Data.Unreadable)
	require.Equal(t, map[string]bool{"edits": false, "imports": false, "read": true, "mine": false, "playlists": false}, got.on())
	require.Contains(t, f.names(t, f.member), "find_books")
}

// The key dialog's presets (web/src/utils/apiKeyScopes.ts) open the tools they
// are named for and no others.
func TestMCP_KeyPresets(t *testing.T) {
	f := newMCPFixture(t)
	u, err := f.store.CreateUser("ed", "ed@x.test", "bcrypt", "hash", []string{auth.SeedRoleEditor}, "active")
	require.NoError(t, err)
	readOnly := f.names(t, f.key(t, u.ID, "read", string(auth.PermLibraryView)))
	require.Contains(t, readOnly, "find_books")
	// Marking a book needs only library.view, but a key made to look changes nothing.
	for _, tool := range []string{"save_playlist", "mark_books", "apply_book_edit", "import_book"} {
		require.NotContains(t, readOnly, tool)
	}
	who, refused := f.tool(t, f.key(t, u.ID, "read2", string(auth.PermLibraryView)), "whoami", nil)
	require.False(t, refused, who)
	require.Contains(t, who, "mark_books: this API key can only look")
	playlists := f.names(t, f.key(t, u.ID, "pl", string(auth.PermLibraryView), string(auth.PermPlaylistsCreate)))
	require.Contains(t, playlists, "save_playlist")
	require.Contains(t, playlists, "mark_books")
}

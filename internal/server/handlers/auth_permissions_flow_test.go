// file: internal/server/handlers/auth_permissions_flow_test.go
// guid: 7b1d3a5e-92c4-4f06-8e1a-5c0d6f2a9b34

package handlers_test

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
)

// TestAuthPermissions_RealMiddlewareFlow runs /auth/me through the real
// RequireAuth middleware over a real store: a session reports its roles' set, and
// an API key's scopes are shown to narrow it.
func TestAuthPermissions_RealMiddlewareFlow(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, err := database.NewPebbleStore(filepath.Join(t.TempDir(), "db"))
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	_, _, err = auth.SeedRoles(store)
	require.NoError(t, err)
	_, err = store.CreateRole(&database.Role{
		ID: "curator", Name: "curator",
		Permissions: []string{auth.PermLibraryView, auth.PermCollectionsManage},
	})
	require.NoError(t, err)

	curator, err := store.CreateUser("curator-user", "c@example.test", "bcrypt", "h", []string{"curator"}, "active")
	require.NoError(t, err)
	viewer, err := store.CreateUser("viewer-user", "v@example.test", "bcrypt", "h", []string{auth.SeedRoleViewer}, "active")
	require.NoError(t, err)

	h := handlers.NewAuthHandler(store, true)
	r := gin.New()
	r.GET("/auth/me", servermiddleware.RequireAuth(store), h.Me)

	me := func(set func(*http.Request)) []string {
		req := httptest.NewRequest(http.MethodGet, "/auth/me", nil)
		set(req)
		w := httptest.NewRecorder()
		r.ServeHTTP(w, req)
		require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		return decodePerms(t, w)
	}

	session := func(u *database.User) func(*http.Request) {
		sess, err := store.CreateSession(u.ID, "127.0.0.1", "test", time.Hour, u.CredentialEpoch)
		require.NoError(t, err)
		return func(req *http.Request) {
			req.AddCookie(&http.Cookie{Name: servermiddleware.SessionCookieName, Value: sess.ID})
		}
	}
	assert.ElementsMatch(t, []string{auth.PermLibraryView, auth.PermCollectionsManage}, me(session(curator)))
	assert.NotContains(t, me(session(viewer)), auth.PermCollectionsManage)

	// An API key for the curator, scoped to library.view only: the role holds
	// collections.manage but this request cannot use it.
	raw, keyHash, err := database.GenerateAPIKeyToken()
	require.NoError(t, err)
	exp := time.Now().Add(time.Hour)
	_, err = store.CreateAPIKey(&database.APIKey{
		UserID: curator.ID, Name: "scoped", TokenHash: keyHash,
		Scopes: []string{auth.PermLibraryView}, Status: "active", ExpiresAt: &exp,
	})
	require.NoError(t, err)
	scoped := me(func(req *http.Request) { req.Header.Set("Authorization", "Bearer "+raw) })
	assert.Equal(t, []string{auth.PermLibraryView}, scoped)
}

func decodePerms(t *testing.T, w *httptest.ResponseRecorder) []string {
	t.Helper()
	var resp struct {
		Data struct {
			User struct {
				Permissions []string `json:"permissions"`
			} `json:"user"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp), w.Body.String())
	return resp.Data.User.Permissions
}

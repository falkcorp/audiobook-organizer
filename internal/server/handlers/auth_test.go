// file: internal/server/handlers/auth_test.go
// guid: d5e6f7a8-b9c0-1234-5678-90abcdef0123

package handlers_test

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	handlersmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/mocks"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func newAuthCtx(method, path string, body any) (*gin.Context, *httptest.ResponseRecorder) {
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	var b []byte
	if body != nil {
		b, _ = json.Marshal(body)
	}
	req := httptest.NewRequest(method, path, bytes.NewReader(b))
	req.Header.Set("Content-Type", "application/json")
	c, _ := gin.CreateTestContext(w)
	c.Request = req
	return c, w
}

// setAuthUser makes c a request from user's own signed-in session: the user
// on the gin context and MethodSession on the request context, as RequireAuth
// records them. Tests of another auth method override the method (asCaller).
func setAuthUser(c *gin.Context, user *database.User) {
	c.Set("auth_user", user)
	if c.Request != nil {
		c.Request = c.Request.WithContext(auth.WithMethod(c.Request.Context(), auth.MethodSession))
	}
}

func TestAuthHandler_GetStatus_NoUsers(t *testing.T) {
	store := handlersmocks.NewMockAuthStore(t)
	store.EXPECT().CountUsers().Return(0, nil)

	h := handlers.NewAuthHandler(store, true)
	c, w := newAuthCtx("GET", "/auth/status", nil)
	h.GetStatus(c)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	data := resp["data"].(map[string]any)
	assert.Equal(t, false, data["has_users"])
	assert.Equal(t, true, data["bootstrap_ready"])
	assert.Equal(t, false, data["requires_auth"])
}

func TestAuthHandler_GetStatus_HasUsers(t *testing.T) {
	store := handlersmocks.NewMockAuthStore(t)
	store.EXPECT().CountUsers().Return(3, nil)

	h := handlers.NewAuthHandler(store, true)
	c, w := newAuthCtx("GET", "/auth/status", nil)
	h.GetStatus(c)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	data := resp["data"].(map[string]any)
	assert.Equal(t, true, data["has_users"])
	assert.Equal(t, true, data["requires_auth"])
	assert.Equal(t, false, data["bootstrap_ready"])
}

func TestAuthHandler_GetStatus_AuthDisabled(t *testing.T) {
	store := handlersmocks.NewMockAuthStore(t)
	store.EXPECT().CountUsers().Return(5, nil)

	h := handlers.NewAuthHandler(store, false) // enableAuth=false
	c, w := newAuthCtx("GET", "/auth/status", nil)
	h.GetStatus(c)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	data := resp["data"].(map[string]any)
	assert.Equal(t, false, data["requires_auth"]) // auth disabled → no auth required
}

func TestAuthHandler_Me_NotAuthenticated(t *testing.T) {
	store := handlersmocks.NewMockAuthStore(t)

	h := handlers.NewAuthHandler(store, true)
	c, w := newAuthCtx("GET", "/auth/me", nil)
	// no user set in context
	h.Me(c)

	assert.Equal(t, http.StatusUnauthorized, w.Code)
}

func TestAuthHandler_Me_Authenticated(t *testing.T) {
	user := &database.User{
		ID:       "user-1",
		Username: "alice",
		Roles:    []string{"user"},
		Status:   "active",
	}
	store := handlersmocks.NewMockAuthStore(t)

	h := handlers.NewAuthHandler(store, true)
	c, w := newAuthCtx("GET", "/auth/me", nil)
	setAuthUser(c, user)
	h.Me(c)

	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	data := resp["data"].(map[string]any)
	userField := data["user"].(map[string]any)
	assert.Equal(t, "alice", userField["username"])
}

// ── permissions on login and /auth/me (07-F5a) ──────────────────────────────

// authUserPermissions decodes data.user.permissions; present reports whether the
// key was in the body at all.
func authUserPermissions(t *testing.T, w *httptest.ResponseRecorder) (perms []string, present bool, raw string) {
	t.Helper()
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	var resp struct {
		Data struct {
			User map[string]json.RawMessage `json:"user"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	rawPerms, ok := resp.Data.User["permissions"]
	if ok {
		require.NoError(t, json.Unmarshal(rawPerms, &perms))
	}
	return perms, ok, w.Body.String()
}

// TestAuthHandler_Me_PermissionsAreTheRequestsEffectiveSet reads the request
// context, not the roles. The mock store has no GetRoleByID expectation, so a
// handler that re-walked the roles would fail the strict mock outright.
func TestAuthHandler_Me_PermissionsAreTheRequestsEffectiveSet(t *testing.T) {
	user := &database.User{ID: "user-1", Username: "pat", Roles: []string{"curator"}, Status: "active"}
	meWith := func(t *testing.T, perms []auth.Permission) *httptest.ResponseRecorder {
		store := handlersmocks.NewMockAuthStore(t)
		h := handlers.NewAuthHandler(store, true)
		c, w := newAuthCtx("GET", "/auth/me", nil)
		setAuthUser(c, user)
		c.Request = c.Request.WithContext(auth.WithPermissions(c.Request.Context(), perms))
		h.Me(c)
		return w
	}

	t.Run("curator sees collections.manage", func(t *testing.T) {
		perms, present, body := authUserPermissions(t,
			meWith(t, []auth.Permission{auth.PermLibraryView, auth.PermCollectionsManage}))
		require.True(t, present, "body: %s", body)
		assert.Equal(t, []string{auth.PermCollectionsManage, auth.PermLibraryView}, perms)
	})

	t.Run("plain user does not", func(t *testing.T) {
		perms, _, _ := authUserPermissions(t, meWith(t, []auth.Permission{auth.PermLibraryView}))
		assert.Equal(t, []string{auth.PermLibraryView}, perms)
		assert.NotContains(t, perms, auth.PermCollectionsManage)
	})

	// An API key's scopes narrow the set the middleware binds. The user's role
	// still holds collections.manage, but this request cannot use it, so /auth/me
	// must not advertise it.
	t.Run("key-scoped request is narrowed", func(t *testing.T) {
		scoped := []auth.Permission{auth.PermLibraryView} // what the middleware left after intersecting
		perms, _, _ := authUserPermissions(t, meWith(t, scoped))
		assert.NotContains(t, perms, auth.PermCollectionsManage)
	})

	t.Run("no bound permissions leaves the key out, which a client reads as none", func(t *testing.T) {
		perms, present, _ := authUserPermissions(t, meWith(t, nil))
		assert.False(t, present)
		assert.Empty(t, perms)
	})
}

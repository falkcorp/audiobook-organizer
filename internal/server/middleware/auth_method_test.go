// file: internal/server/middleware/auth_method_test.go
// guid: 5e2b7c19-0d4a-4f86-b3e1-9a6c8d2f7041

package middleware

import (
	"context"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// authMethodStore serves one session per origin ("sess-<origin>", and
// "sess-" with no origin) and one API key.
func authMethodStore() *database.MockStore {
	return &database.MockStore{
		CountUsersFunc: func() (int, error) { return 1, nil },
		GetSessionFunc: func(id string) (*database.Session, error) {
			origin := id[len("sess-"):]
			return &database.Session{ID: id, UserID: "owner", ExpiresAt: time.Now().Add(time.Hour), Origin: origin}, nil
		},
		GetUserByIDFunc: func(id string) (*database.User, error) {
			return &database.User{ID: id, Username: id, Status: "active", Roles: []string{"admin"}}, nil
		},
		GetAPIKeyByHashFunc: func(string) (*database.APIKey, error) {
			exp := time.Now().Add(time.Hour)
			return &database.APIKey{ID: "k1", UserID: "owner", Status: "active", ExpiresAt: &exp}, nil
		},
		TouchAPIKeyLastUsedFunc: func(string, time.Time, string) error { return nil },
	}
}

// TestRequireAuth_RecordsAuthMethod: the method is the verifier that bound
// the user, not the transport, and only a session from the user's own
// sign-in is interactive. An API key presented any way (Bearer, cookie) is an
// API key; a temp-login or invite session, or one with no recorded origin,
// is delegated.
func TestRequireAuth_RecordsAuthMethod(t *testing.T) {
	t.Parallel()
	cookie := func(v string) func(*http.Request) {
		return func(r *http.Request) { r.AddCookie(&http.Cookie{Name: SessionCookieName, Value: v}) }
	}
	bearer := func(v string) func(*http.Request) {
		return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+v) }
	}
	cases := []struct {
		name        string
		set         func(*http.Request)
		want        auth.Method
		interactive bool
	}{
		{"password session cookie", cookie("sess-password"), auth.MethodSession, true},
		{"oauth session bearer", bearer("sess-oauth"), auth.MethodSession, true},
		{"session without origin", cookie("sess-"), auth.MethodSessionDelegated, false},
		{"temp-login session", cookie("sess-temp_login"), auth.MethodSessionDelegated, false},
		{"invite session", cookie("sess-invite"), auth.MethodSessionDelegated, false},
		{"api key bearer", bearer("abk_secret"), auth.MethodAPIKey, false},
		{"api key in cookie", cookie("abk_secret"), auth.MethodAPIKey, false},
		{"api key bearer beside a password session cookie", func(r *http.Request) {
			bearer("abk_secret")(r)
			cookie("sess-password")(r)
		}, auth.MethodAPIKey, false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			t.Parallel()
			req := httptest.NewRequest(http.MethodGet, "/protected", nil)
			tc.set(req)
			resp, hit, c := executeAuthMiddleware(t, RequireAuth(authMethodStore()), req)
			require.True(t, hit, "status %d", resp.Code)
			got := CurrentAuthMethod(c)
			assert.Equal(t, tc.want, got)
			assert.Equal(t, tc.interactive, got.Interactive())
		})
	}
}

// TestRequireAuth_BootstrapModeIsNotInteractive: with no users the request
// passes unauthenticated, and no method is recorded.
func TestRequireAuth_BootstrapModeIsNotInteractive(t *testing.T) {
	t.Parallel()
	store := authMethodStore()
	store.CountUsersFunc = func() (int, error) { return 0, nil }
	_, hit, c := executeAuthMiddleware(t, RequireAuth(store), httptest.NewRequest(http.MethodGet, "/protected", nil))
	require.True(t, hit)
	assert.Equal(t, auth.MethodNone, CurrentAuthMethod(c))
	assert.False(t, CurrentAuthMethod(c).Interactive())
}

func TestAuthMethod_Interactive(t *testing.T) {
	t.Parallel()
	assert.True(t, auth.MethodSession.Interactive())
	assert.True(t, auth.MethodCFAccess.Interactive())
	assert.False(t, auth.MethodSessionDelegated.Interactive())
	assert.False(t, auth.MethodAPIKey.Interactive())
	assert.False(t, auth.MethodABS.Interactive())
	assert.False(t, auth.MethodNone.Interactive())
	assert.False(t, auth.Method("forged").Interactive())
}

// TestWithMethod_DowngradeOnly: once recorded, a method can be replaced only
// by a non-interactive one, so no later stage can turn an API-key request
// into a session.
func TestWithMethod_DowngradeOnly(t *testing.T) {
	t.Parallel()
	ctx := auth.WithMethod(context.Background(), auth.MethodAPIKey)
	assert.Equal(t, auth.MethodAPIKey, auth.MethodFromContext(auth.WithMethod(ctx, auth.MethodSession)))
	assert.Equal(t, auth.MethodAPIKey, auth.MethodFromContext(auth.WithMethod(ctx, auth.MethodCFAccess)))
	ctx = auth.WithMethod(context.Background(), auth.MethodCFAccess)
	assert.Equal(t, auth.MethodABS, auth.MethodFromContext(auth.WithMethod(ctx, auth.MethodABS)))
	assert.Equal(t, auth.MethodCFAccess, auth.MethodFromContext(auth.WithMethod(ctx, auth.MethodNone)))
}

// TestABSBind_IsNeverInteractive: every identity the ABS surface binds is
// recorded as abs, never as an interactive login.
func TestABSBind_IsNeverInteractive(t *testing.T) {
	t.Parallel()
	gin.SetMode(gin.TestMode)
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/me", nil)
	(&ABSIdentityResolver{}).Bind(c, &ABSIdentity{User: activeUser("owner", "owner"), Mode: ABSModeJWT, SessionID: "s1"})
	assert.Equal(t, auth.MethodABS, CurrentAuthMethod(c))
	assert.False(t, CurrentAuthMethod(c).Interactive())
}

// TestRequireAuth_APIKeyWithoutExpiryRefused: /api/v1 refuses a key with no
// (or a zero) expiry instead of treating it as never expiring — the
// 2026-10-07 review's fail-open on a nil time.
func TestRequireAuth_APIKeyWithoutExpiryRefused(t *testing.T) {
	gin.SetMode(gin.TestMode)
	var zero time.Time
	for name, exp := range map[string]*time.Time{"nil": nil, "zero": &zero} {
		t.Run(name, func(t *testing.T) {
			store := authMethodStore()
			store.GetAPIKeyByHashFunc = func(string) (*database.APIKey, error) {
				return &database.APIKey{ID: "k1", UserID: "owner", Status: "active", ExpiresAt: exp}, nil
			}
			r := gin.New()
			r.Use(RequireAuth(store))
			r.GET("/x", func(c *gin.Context) { c.Status(http.StatusOK) })
			req := httptest.NewRequest(http.MethodGet, "/x", nil)
			req.Header.Set("Authorization", "Bearer abk_secret")
			w := httptest.NewRecorder()
			r.ServeHTTP(w, req)
			assert.Equal(t, http.StatusUnauthorized, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), "no expiry")
		})
	}
}

// TestOwnerProof_OnlyAVerifiedAccessEmail: the owner check reads the e-mail of
// the Access sign-in a verifying stage recorded, for that method only.
func TestOwnerProof_OnlyAVerifiedAccessEmail(t *testing.T) {
	t.Parallel()
	why := func(m auth.Method, accessEmail, owner string) string {
		ctx := auth.WithAccessEmail(auth.WithMethod(context.Background(), m), accessEmail)
		return auth.OwnerProofWhyNot(ctx, owner, "books.example.com")
	}
	const owner = "owner@example.com"
	assert.Empty(t, why(auth.MethodCFAccess, owner, owner), "the owner's Access sign-in")
	assert.NotEmpty(t, why(auth.MethodCFAccess, "other@example.com", owner), "another person's Access sign-in")
	assert.NotEmpty(t, why(auth.MethodSession, owner, owner), "a password session")
	assert.NotEmpty(t, why(auth.MethodAPIKey, owner, owner), "an API key")
	assert.NotEmpty(t, why(auth.MethodCFAccess, "", owner), "no verified address")

	// 2026-10-07 review: strings.EqualFold folded U+212A KELVIN SIGN onto "k",
	// so another account passed as the owner.
	assert.Empty(t, why(auth.MethodCFAccess, "Kate@example.com", "kate@example.com"))
	assert.NotEmpty(t, why(auth.MethodCFAccess, "\u212Aate@example.com", "kate@example.com"), "a Kelvin-sign lookalike")
}

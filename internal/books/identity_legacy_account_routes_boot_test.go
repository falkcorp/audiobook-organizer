// file: internal/books/identity_legacy_account_routes_boot_test.go
// guid: 02d03265-45b4-49cc-8f59-3a4bd73dc4b8

package books

import (
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

// HEAD's account routes, which core's replaced. Each answers 410 and names
// core's route, whatever the caller holds; none may admit, sign anyone in or
// change an account. This pins the answers, and shows each account is untouched
// afterwards: the passwords still work at core's login and the accounts stay
// active. The routes that had a guard keep it, so a caller with no session is
// refused before it learns where the route went.
func TestIdentityBoot_LegacyAccountRoutesAreGoneAndChangeNothing(t *testing.T) {
	r, fx := bootFootprint(t)
	seed := seedFootprint(t, r, fx)
	h := r.app.Handler()

	admin := loginAs(t, r, "lucius.fox", fpPass)
	viewer := loginAs(t, r, "alfred.pennyworth", fpPass)

	gone := func(t *testing.T, method, path string, body any, ck *http.Cookie, use string) {
		t.Helper()
		rec := doJSON(t, h, method, path, body, ck)
		require.Equal(t, http.StatusGone, rec.Code, "%s %s: %s", method, path, rec.Body.String())
		require.Contains(t, rec.Body.String(), use, "%s %s names core's route", method, path)
		for _, c := range rec.Result().Cookies() {
			require.Empty(t, c.Value, "%s %s sets no session: %v", method, path, c)
		}
	}
	newPass := "a-different-batarang-77"

	for _, rt := range []struct{ method, path, use string }{
		{http.MethodPost, "/api/v1/auth/login", "POST /api/core/v1/auth/login"},
		{http.MethodPost, "/api/v1/auth/setup", "/api/core/v1/"},
		{http.MethodPost, "/api/v1/auth/bootstrap", "POST /api/core/v1/auth/bootstrap"},
		{http.MethodPost, "/api/v1/auth/accept-invite", "POST /api/core/v1/auth/invites/accept"},
		{http.MethodGet, "/api/v1/auth/invite/batsignal", "POST /api/core/v1/auth/invites/lookup"},
		{http.MethodGet, "/api/v1/auth/oauth-providers", "/api/core/v1/"},
	} {
		gone(t, rt.method, rt.path, map[string]string{"username": "lucius.fox", "password": fpPass}, nil, rt.use)
	}

	gone(t, http.MethodPost, "/api/v1/auth/logout", nil, viewer, "POST /api/core/v1/auth/logout")
	gone(t, http.MethodPatch, "/api/v1/auth/me", map[string]string{"email": "oracle@example.test"}, viewer, "PATCH /api/core/v1/me")
	gone(t, http.MethodPut, "/api/v1/auth/me/password", map[string]string{"current_password": fpPass, "new_password": newPass}, viewer, "PUT /api/core/v1/me/password")
	gone(t, http.MethodPut, "/api/v1/auth/me/password", map[string]string{"user_id": seed.target, "new_password": newPass}, admin, "PUT /api/core/v1/me/password")
	gone(t, http.MethodGet, "/api/v1/auth/sessions", nil, viewer, "GET /api/core/v1/me/sessions")
	gone(t, http.MethodDelete, "/api/v1/auth/sessions/0123456789abcdef", nil, viewer, "DELETE /api/core/v1/me/sessions/")
	gone(t, http.MethodPost, "/api/v1/users/"+seed.target+"/reset-password", nil, admin, "POST /api/core/v1/users/")
	gone(t, http.MethodPost, "/api/v1/users/"+seed.target+"/deactivate", nil, admin, "POST /api/core/v1/users/")
	gone(t, http.MethodPost, "/api/v1/users/"+seed.viewer+"/reactivate", nil, admin, "POST /api/core/v1/users/")

	for _, rt := range []struct{ method, path string }{
		{http.MethodPatch, "/api/v1/auth/me"},
		{http.MethodPut, "/api/v1/auth/me/password"},
		{http.MethodGet, "/api/v1/auth/sessions"},
		{http.MethodDelete, "/api/v1/auth/sessions/0123456789abcdef"},
		{http.MethodPost, "/api/v1/users/" + seed.target + "/deactivate"},
	} {
		// Another client's address: the calls above spent this one's allowance.
		req := httptest.NewRequest(rt.method, rt.path, nil)
		req.RemoteAddr = "192.0.2.78:41000"
		rec := httptest.NewRecorder()
		h.ServeHTTP(rec, req)
		require.Equal(t, http.StatusUnauthorized, rec.Code, "%s %s with no session: %s", rt.method, rt.path, rec.Body.String())
	}

	// Nothing changed: every password still signs in at core, and every account
	// is active (core's login refuses a disabled one).
	loginAs(t, r, "lucius.fox", fpPass)
	loginAs(t, r, "alfred.pennyworth", fpPass)
	loginAs(t, r, seed.targetName, fpPass)
	me := doJSON(t, h, http.MethodGet, "/api/v1/auth/me", nil, viewer)
	require.Equal(t, http.StatusOK, me.Code, "the caller's session still works: %s", me.Body.String())
}

// file: internal/books/identity_abs_login_boot_test.go
// guid: 1c4925c2-5ba0-40f4-b6b8-156cc33cc5cb

package books

import (
	"bytes"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strconv"
	"testing"

	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/stretchr/testify/require"
)

// absTokens is what an Audiobookshelf app holds after signing in.
type absTokens struct{ access, refresh string }

func absRequest(r *runningApp, method, path, body string, headers map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, bytes.NewReader([]byte(body)))
	req.RemoteAddr = "192.0.2.77:41000"
	req.Header.Set("Content-Type", "application/json")
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	rec := httptest.NewRecorder()
	r.app.Handler().ServeHTTP(rec, req)
	return rec
}

func readABSTokens(t *testing.T, rec *httptest.ResponseRecorder) absTokens {
	t.Helper()
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var body struct {
		User struct {
			AccessToken  string `json:"accessToken"`
			RefreshToken string `json:"refreshToken"`
		} `json:"user"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
	require.NotEmpty(t, body.User.AccessToken)
	require.NotEmpty(t, body.User.RefreshToken)
	return absTokens{body.User.AccessToken, body.User.RefreshToken}
}

func absSignIn(r *runningApp, name, password string) *httptest.ResponseRecorder {
	raw, _ := json.Marshal(map[string]string{"username": name, "password": password})
	return absRequest(r, http.MethodPost, "/login", string(raw), map[string]string{"x-return-tokens": "true"})
}

func absMeStatus(r *runningApp, tok absTokens) int {
	return absRequest(r, http.MethodGet, "/api/me", "", map[string]string{"Authorization": "Bearer " + tok.access}).Code
}

func absRefresh(r *runningApp, tok absTokens) *httptest.ResponseRecorder {
	return absRequest(r, http.MethodPost, "/auth/refresh", "", map[string]string{"x-refresh-token": tok.refresh})
}

// TestIdentityBoot_ABSAppSignInLifecycle drives the frozen Audiobookshelf
// sign-in contract on the composed app: a core account signs in by username or
// by email, its token reads /api/me, a refresh rotates it, and a password change
// or a disable through core's routes ends every session the apps hold.
func TestIdentityBoot_ABSAppSignInLifecycle(t *testing.T) {
	r, fx := bootFootprint(t)
	seed := seedFootprint(t, r, fx)
	h := r.app.Handler()

	wrong := absSignIn(r, "alfred.pennyworth", "not-the-password")
	require.Equal(t, http.StatusUnauthorized, wrong.Code, wrong.Body.String())
	require.Equal(t, http.StatusUnauthorized, absMeStatus(r, absTokens{access: "not-a-token"}))

	byName := readABSTokens(t, absSignIn(r, "alfred.pennyworth", fpPass))
	byEmail := readABSTokens(t, absSignIn(r, "alfred.pennyworth@wayne-enterprises.example.test", fpPass))
	require.Equal(t, http.StatusOK, absMeStatus(r, byName))
	require.Equal(t, http.StatusOK, absMeStatus(r, byEmail))

	rotated := readABSTokens(t, absRefresh(r, byName))
	require.Equal(t, http.StatusOK, absMeStatus(r, rotated))

	const newPass = "a-different-batarang-77"
	viewer := loginAs(t, r, "alfred.pennyworth", fpPass)
	changed := doJSON(t, h, http.MethodPut, "/api/core/v1/me/password",
		map[string]string{"current": fpPass, "new": newPass}, viewer)
	require.Less(t, changed.Code, 300, changed.Body.String())
	for name, tok := range map[string]absTokens{"signed in by name": rotated, "signed in by email": byEmail} {
		require.Equal(t, http.StatusUnauthorized, absMeStatus(r, tok), "%s: the token outlived a password change", name)
		require.Equal(t, http.StatusUnauthorized, absRefresh(r, tok).Code, "%s: the refresh outlived a password change", name)
	}
	require.Equal(t, http.StatusUnauthorized, absSignIn(r, "alfred.pennyworth", fpPass).Code, "the old password still signs in")

	again := readABSTokens(t, absSignIn(r, "alfred.pennyworth", newPass))
	require.Equal(t, http.StatusOK, absMeStatus(r, again))

	admin := loginAs(t, r, "lucius.fox", fpPass)
	off := doJSON(t, h, http.MethodPost, "/api/core/v1/users/"+seed.viewer+"/disable", nil, admin)
	require.Less(t, off.Code, 300, off.Body.String())
	// The Audiobookshelf surface answers 403 for an account that is not active.
	require.Equal(t, http.StatusForbidden, absMeStatus(r, again), "the token outlived the account's disable")
	require.Equal(t, http.StatusForbidden, absRefresh(r, again).Code, "the refresh outlived the account's disable")
	require.Equal(t, http.StatusForbidden, absSignIn(r, "alfred.pennyworth", newPass).Code, "a disabled account signs in")
}

// TestIdentityBoot_ABSThrottleKeysTunnelVisitors: behind a configured tunnel
// connector the Audiobookshelf failure throttle charges the visitor the
// connector names, so one visitor's dead refreshes lock out nobody else, and a
// peer that is not a connector cannot pick its bucket with a header.
func TestIdentityBoot_ABSThrottleKeysTunnelVisitors(t *testing.T) {
	fx := newIdentityFixture(t)
	fx.env = append(fx.env, `ABO_CORE_HTTP_TRUSTED_PROXIES=["192.0.2.45"]`)
	r := bootIdentityStore(t, fx)
	deadRefresh := func(peer, visitor string) int {
		req := httptest.NewRequest(http.MethodPost, "/auth/refresh", nil)
		req.RemoteAddr = peer + ":4000"
		req.Header.Set("CF-Connecting-IP", visitor)
		rec := httptest.NewRecorder()
		r.app.Handler().ServeHTTP(rec, req)
		return rec.Code
	}
	for _, c := range []struct{ name, peer, second string }{
		{"a connector's visitors", "192.0.2.45", "401"},
		{"a peer that is not a connector", "192.0.2.99", "429"},
	} {
		for i := range coreauth.DefaultMaxFailuresPerSource {
			require.Equal(t, http.StatusUnauthorized, deadRefresh(c.peer, "198.51.100.7"), "%s: failure %d", c.name, i+1)
		}
		require.Equal(t, http.StatusTooManyRequests, deadRefresh(c.peer, "198.51.100.7"), "%s: past the budget", c.name)
		require.Equal(t, c.second, strconv.Itoa(deadRefresh(c.peer, "198.51.100.8")), "%s: another claimed visitor", c.name)
	}
}

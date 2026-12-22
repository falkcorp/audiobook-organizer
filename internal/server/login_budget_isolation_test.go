// file: internal/server/login_budget_isolation_test.go
// guid: 4d59a407-dbd7-4beb-9b1b-344f246c9fbd

package server

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/server/absauth"
	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/stretchr/testify/require"
)

// budgetFixture is the real server (production router and middleware order) with
// the ABS API on, behind no tunnel connector, so the visitor key is the peer's.
func budgetFixture(t *testing.T) *credGuardFixture {
	t.Helper()
	setTunnelConnectors(t, "")
	fx := setupCredGuardServerWith(t, func(c *config.Config) {
		c.ABSAPIEnabled = true
		c.ABSJWTSecret = "synthetic-throttle-test-secret-0123456789abcdef"
	})
	return fx
}

func budgetUser(t *testing.T, fx *credGuardFixture, name, pw string) {
	t.Helper()
	algo, hash, err := absauth.Passwords.Hash(pw)
	require.NoError(t, err)
	_, err = fx.store.CreateUser(name, name+"@example.test", algo, hash, []string{auth.SeedRoleAdmin}, "active")
	require.NoError(t, err)
}

func budgetPost(fx *credGuardFixture, path, remote string, hdr map[string]string, body any) *httptest.ResponseRecorder {
	var rd io.Reader
	if body != nil {
		b, _ := json.Marshal(body)
		rd = bytes.NewReader(b)
	}
	req := httptest.NewRequest(http.MethodPost, path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = remote
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	fx.srv.router.ServeHTTP(w, req)
	return w
}

func budgetLogin(fx *credGuardFixture, path, remote, user, pw string) int {
	return budgetPost(fx, path, remote, nil, map[string]string{"username": user, "password": pw}).Code
}

func budgetRefresh(fx *credGuardFixture, remote string, n int) int {
	return budgetPost(fx, "/auth/refresh", remote, map[string]string{"x-refresh-token": fmt.Sprintf("dead-token-%d", n)}, nil).Code
}

// S1: an exhausted refresh budget refuses the refresh endpoint only. Neither
// password login (ABS or web) reads it, so a client with a stale token can
// still sign in to obtain a fresh one.
func TestLoginBudget_SpentRefreshBudgetRefusesRefreshOnly(t *testing.T) {
	fx := budgetFixture(t)
	budgetUser(t, fx, "budget-eve", "eve-pw")
	const v = "192.0.2.92:4000"
	for i := range coreauth.DefaultMaxFailuresPerSource {
		budgetRefresh(fx, v, i)
	}
	require.Equal(t, http.StatusTooManyRequests, budgetRefresh(fx, v, 99), "the refresh budget is really spent")
	require.Equal(t, http.StatusOK, budgetLogin(fx, "/login", v, "budget-eve", "eve-pw"), "ABS login is not refused for a spent refresh budget")
	require.Equal(t, http.StatusOK, budgetLogin(fx, "/login", "192.0.2.93:4000", "budget-eve", "eve-pw"))
}

// file: internal/books/identity_status_boot_test.go
// guid: 8a4d1c73-2f95-4b60-9e18-c6b07d3a52e4

package books

import (
	"encoding/json"
	"maps"
	"net/http"
	"net/http/httptest"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// The three checks the 2026-11-24 prod-copy rehearsal (F4-08 at 69260476d)
// failed, through a real boot whose accounts are core's: auth_status_same,
// counts_same:/api/v1/users and f408_c2_no_p4d_failure. The accounts are created
// on a fresh install through core's routes (seedIdentity).

// coreUserNames is the username and status of every account core lists, read
// as admin through GET /api/core/v1/users.
func coreUserNames(t *testing.T, admin *coreAdmin) map[string]string {
	t.Helper()
	rec := admin.get("/api/core/v1/users")
	require.Equal(t, http.StatusOK, rec.Code, bodyOf(rec))
	var body struct {
		Items []struct {
			Username, Status string
		} `json:"items"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), bodyOf(rec))
	require.NotEmpty(t, body.Items, bodyOf(rec))
	out := map[string]string{}
	for _, u := range body.Items {
		out[u.Username] = u.Status
	}
	return out
}

// legacyGet is one GET through the root handler, with raw as the bearer
// credential when it is not empty.
func legacyGet(r *runningApp, path, raw string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = "192.0.2.10:41000"
	if raw != "" {
		req.Header.Set("Authorization", "Bearer "+raw)
	}
	rec := httptest.NewRecorder()
	r.app.Handler().ServeHTTP(rec, req)
	return rec
}

// TestIdentityBoot_LegacyStatusAndUserListAreCores: with the accounts in core,
// GET /api/v1/auth/status answers what HEAD answered over the same users
// (has_users, sign-in required, no setup offered), and GET /api/v1/users, with a
// key holding users.manage as the rehearsal's bootstrap key did, lists every
// account core holds, so its count and length are core's. Both read books'
// store at 69260476d and answered a fresh install and an empty list.
func TestIdentityBoot_LegacyStatusAndUserListAreCores(t *testing.T) {
	fx := newIdentityFixture(t)
	r := bootIdentityStore(t, fx)
	keys := seedIdentity(t, r, fx.stateDir)

	rec := legacyGet(r, "/api/v1/auth/status", "")
	require.Equal(t, http.StatusOK, rec.Code, bodyOf(rec))
	var status struct {
		Data map[string]any `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &status), bodyOf(rec))
	// HEAD's GetStatus over the same users (enable_auth on): count > 0.
	assert.Equal(t, map[string]any{"auth_enabled": true, "bootstrap_ready": false, "has_users": true, "requires_auth": true}, status.Data,
		"the status is not HEAD's over the same users")

	admin := loginCoreAdmin(t, r, wayne, keys.password)
	core := coreUserNames(t, admin)
	raw, _ := admin.mintKey("oracle-users", []string{"core:users.manage", "core:roles.view"})
	rec = legacyGet(r, "/api/v1/users", raw)
	require.Equal(t, http.StatusOK, rec.Code, bodyOf(rec))
	var list struct {
		Data struct {
			Users []struct {
				ID, Username, Status string
			} `json:"users"`
			Count int `json:"count"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &list), bodyOf(rec))
	assert.Equal(t, len(core), list.Data.Count, "count is not core's over the same users")
	assert.Len(t, list.Data.Users, len(core), "the list's length is not core's over the same users")
	var names []string
	for _, u := range list.Data.Users {
		names = append(names, u.Username)
	}
	assert.ElementsMatch(t, slices.Collect(maps.Keys(core)), names)
	assert.Subset(t, names, []string{keys.bootAdmin, wayne, "lucius.fox", "harvey.dent"})
	for _, u := range list.Data.Users {
		if u.Username == "harvey.dent" {
			assert.Equal(t, "inactive", u.Status, "the disabled viewer, in HEAD's status word")
		}
	}
}

// TestIdentityBoot_NoLegacySeedWarnings (rehearsal checks f408_c2_no_p4d_failure
// and f408_no_retired_claim_write): a fresh install's boot, with accounts created
// on it, and a second boot of the same store, each log neither "seed system
// user" nor "seed roles" at WARN (both seeds wrote into claims M3 retired and
// were refused on every start), no P4d failure, and no line at all naming a
// write refused "in a retired claim of" books, from any start-up writer: the
// seeds, the API-key expiry stamp, or anything else the boot runs. (HEAD's startup read-only key writer is pinned by the server
// cell TestSeedRolesAndTokens_WritesNoRetiredRowUnderCoreIdentity: the flag
// that drives it is core's after M6, so no composed boot turns it on.) Each capture is taken once the server logs "start-up credentials
// settled", the line after the last of those writers, so a writer the capture
// missed cannot pass the cell by running late.
//
// The same boots answer the two count-gated public routes as core identity
// does: POST /api/v1/auth/setup is gone (410, core's
// POST /api/core/v1/auth/setup creates the first account), and a protected route refuses an
// anonymous caller (401) rather than taking HEAD's no-users bypass.
func TestIdentityBoot_NoLegacySeedWarnings(t *testing.T) {
	fx := newIdentityFixture(t)
	r := bootIdentityStore(t, fx)
	seedIdentity(t, r, fx.stateDir)
	assertCleanStart(t, "the first boot", r)
	assertCountGatesClosed(t, r)
	require.NoError(t, r.stop())

	r = bootIdentityStore(t, fx)
	assertCleanStart(t, "the second boot of the store", r)
	assertCountGatesClosed(t, r)
}

// assertCleanStart waits for the server's last start-up writer and asserts the
// captured start output holds no legacy seed WARN, no P4d failure and no write
// refused in a retired claim.
func assertCleanStart(t *testing.T, boot string, r *runningApp) {
	t.Helper()
	var logged string
	require.Eventuallyf(t, func() bool {
		logged = r.newLog.String()
		return strings.Contains(logged, "start-up credentials settled")
	}, time.Minute, 50*time.Millisecond, "%s: the capture never held the server's start output: the cell would be blind", boot)
	for _, line := range strings.Split(logged, "\n") {
		warn := strings.Contains(line, "level=WARN") || strings.Contains(line, "level=ERROR") ||
			strings.Contains(line, `"level":"WARN"`) || strings.Contains(line, `"level":"ERROR"`)
		for _, msg := range []string{"seed system user", "seed roles"} {
			assert.Falsef(t, warn && strings.Contains(line, msg), "%s: a legacy seed was attempted under core identity: %s", boot, line)
		}
		assert.NotContainsf(t, line, "kernel: P4d identity restore steps failed", "%s", boot)
		assert.NotContainsf(t, line, "in a retired claim of", "%s: a start-up write into a retired claim: %s", boot, line)
	}
}

// assertCountGatesClosed: the public setup route is gone and an anonymous
// caller is refused on a protected route.
func assertCountGatesClosed(t *testing.T, r *runningApp) {
	t.Helper()
	req := httptest.NewRequest(http.MethodPost, "/api/v1/auth/setup",
		strings.NewReader(`{"username":"joker","password":"hahahahaha","email":"joker@example.test"}`))
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.10:41000"
	rec := httptest.NewRecorder()
	r.app.Handler().ServeHTTP(rec, req)
	assert.Equal(t, http.StatusGone, rec.Code, "POST /api/v1/auth/setup: %s", bodyOf(rec))

	rec = legacyGet(r, "/api/v1/users", "")
	assert.Equal(t, http.StatusUnauthorized, rec.Code, "anonymous GET /api/v1/users: %s", bodyOf(rec))
}

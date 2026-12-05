// file: internal/books/identity_owner_protect_secret_test.go
// version: 1.0.0
// guid: 0d8f3a62-b1e7-4c59-8a04-7e5c2f9d1b36
// last-edited: 2026-11-29

package books

import (
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"testing"

	"github.com/stretchr/testify/require"
)

const opGithubSecret = "core.auth.oidc.github.client_secret"

// secretSetOnSurface reports whether the settings surface says the provider
// secret holds a value (it never shows the value).
func (w *opWorld) secretSetOnSurface(t *testing.T) bool {
	t.Helper()
	rec := opReq(t, w.r, http.MethodGet, opSettings, nil, w.session)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var all map[string]struct {
		Protection string `json:"protection"`
		Secret     *struct {
			Set bool `json:"set"`
		} `json:"secret"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &all), rec.Body.String())
	ks, ok := all[opGithubSecret]
	require.True(t, ok, "%s is not on the settings surface", opGithubSecret)
	require.Equal(t, "owner", ks.Protection, "the provider secret is not ProtectOwner")
	require.NotNil(t, ks.Secret)
	return ks.Secret.Set
}

// TestOwnerProtectBoot_ProviderSecretIsOwnerOnlyOnTheCoreRoute: a provider's client
// secret is owner-only on core's PATCH route as it is on the legacy PUT route
// (where setting or clearing one claims the owner-protected provider list). Once
// an owner is set, an admin who is not the owner (a password session, an
// unverified address, an Access-verified person who is someone else, an API key
// with the admin scope) is refused for the set and for the clear on both routes
// with nothing written, and the verified owner succeeds at both.
func TestOwnerProtectBoot_ProviderSecretIsOwnerOnlyOnTheCoreRoute(t *testing.T) {
	w := bootOwnerWorld(t)
	rec := w.patch(t, w.owner, "core.auth.oidc.providers", `[{"id":"github","kind":"github","issuer":"","client_id":"robin-github","scopes":[],"allowed_emails":["`+opOwnerEmail+`"],"allowed_domains":[],"default_role":"viewer","link_existing_by_email":false}]`)
	require.Equal(t, http.StatusOK, rec.Code, "the owner sets one provider: %s", rec.Body.String())
	require.False(t, w.secretSetOnSurface(t))

	unset := func(as func(*http.Request)) *httptest.ResponseRecorder {
		return opReq(t, w.r, http.MethodPatch, opSettings, map[string]any{"unset": []string{opGithubSecret}}, as)
	}
	nonOwners := []struct {
		name string
		as   func(*http.Request)
	}{
		{"session admin", w.session},
		{"admin with an unverified owner address", w.unverifiedMatch},
		{"Access-verified admin who is not the owner", w.accessAdmin},
		{"API key with the admin scope", w.apiKey},
	}
	for _, c := range nonOwners {
		rec = w.patch(t, c.as, opGithubSecret, `"arkham-synthetic-secret"`)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s sets the secret on the core route: %s", c.name, rec.Body.String())
		require.Contains(t, rec.Body.String(), opProtection, c.name)
		require.False(t, w.secretSetOnSurface(t), "%s: a refused set wrote the secret", c.name)
		rec = w.legacyPut(t, c.as, map[string]any{"oauth_github_client_secret": "arkham-synthetic-secret"})
		require.Equal(t, http.StatusForbidden, rec.Code, "%s sets the secret on the legacy route: %s", c.name, rec.Body.String())
		require.False(t, w.secretSetOnSurface(t), "%s: a refused legacy set wrote the secret", c.name)
	}

	rec = w.patch(t, w.owner, opGithubSecret, `"gotham-synthetic-secret"`)
	require.Equal(t, http.StatusOK, rec.Code, "the owner sets the secret on the core route: %s", rec.Body.String())
	require.True(t, w.secretSetOnSurface(t))
	updates := w.settingsUpdates(t)

	for _, c := range nonOwners {
		rec = w.patch(t, c.as, opGithubSecret, `"batcave-synthetic-secret"`)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s replaces the secret on the core route: %s", c.name, rec.Body.String())
		rec = unset(c.as)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s clears the secret on the core route: %s", c.name, rec.Body.String())
		require.Contains(t, rec.Body.String(), opProtection, c.name)
		rec = w.legacyPut(t, c.as, map[string]any{"oauth_github_client_secret": ""})
		require.Equal(t, http.StatusForbidden, rec.Code, "%s clears the secret on the legacy route: %s", c.name, rec.Body.String())
		require.True(t, w.secretSetOnSurface(t), "%s: a refused clear removed the secret", c.name)
		require.Equal(t, updates, w.settingsUpdates(t), "%s: a refused write recorded a core.settings.update", c.name)
	}

	rec = unset(w.owner)
	require.Equal(t, http.StatusOK, rec.Code, "the owner clears the secret on the core route: %s", rec.Body.String())
	require.False(t, w.secretSetOnSurface(t))
}

// TestOwnerProtectBoot_AnEmptyProviderSecretInAFormSaveIsNotAnOwnerWrite: a form
// that resends the client secret field empty on every save, while no secret is
// stored, clears nothing. An admin who is not the owner may still make that save
// (here with one ordinary setting changed beside it), and the secret key, which
// is owner-only, is not part of what is written.
func TestOwnerProtectBoot_AnEmptyProviderSecretInAFormSaveIsNotAnOwnerWrite(t *testing.T) {
	w := bootOwnerWorld(t)
	rec := w.patch(t, w.owner, "core.auth.oidc.providers", `[{"id":"github","kind":"github","issuer":"","client_id":"robin-github","scopes":[],"allowed_emails":["`+opOwnerEmail+`"],"allowed_domains":[],"default_role":"viewer","link_existing_by_email":false}]`)
	require.Equal(t, http.StatusOK, rec.Code, "the owner sets one provider: %s", rec.Body.String())
	require.False(t, w.secretSetOnSurface(t))
	before := viewValue(t, "enable_rate_limit")

	for _, c := range []struct {
		name string
		as   func(*http.Request)
	}{{"session admin", w.session}, {"Access-verified admin who is not the owner", w.accessAdmin}} {
		flipped := `false`
		if before == `false` {
			flipped = `true`
		}
		rec = w.legacyPut(t, c.as, map[string]any{"enable_rate_limit": json.RawMessage(flipped), "oauth_github_client_secret": ""})
		require.Equal(t, http.StatusOK, rec.Code, "%s: a form save with the empty secret field: %s", c.name, rec.Body.String())
		require.Equal(t, flipped, viewValue(t, "enable_rate_limit"), "%s: the ordinary setting did not change", c.name)
		require.False(t, w.secretSetOnSurface(t), c.name)
		before = flipped
	}
}

// TestOwnerProtectBoot_ProviderSecretIsOperatorOnlyWhileNoOwnerIsSet: with no
// owner set, a provider entry that an operator layer supplies has a client
// secret key that no caller can set or clear through either route: the core
// route and the legacy route both refuse a password admin, an Access-verified
// admin and an admin API key, naming the operator layers, with nothing written.
func TestOwnerProtectBoot_ProviderSecretIsOperatorOnlyWhileNoOwnerIsSet(t *testing.T) {
	t.Setenv("ABO_CORE_AUTH_OIDC_PROVIDERS", `[{"id":"github","kind":"github","issuer":"","client_id":"robin-github","scopes":[],"allowed_emails":[],"allowed_domains":[],"default_role":"viewer","link_existing_by_email":false}]`)
	w := bootUnownedWorld(t)
	require.False(t, w.secretSetOnSurface(t))
	updates := w.settingsUpdates(t)

	for _, c := range []struct {
		name string
		as   func(*http.Request)
	}{
		{"password admin", w.session},
		{"Access-verified admin", w.accessAdmin},
		{"API key with the admin scope", w.apiKey},
	} {
		rec := w.patch(t, c.as, opGithubSecret, `"arkham-synthetic-secret"`)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s sets the secret on the core route: %s", c.name, rec.Body.String())
		require.Contains(t, rec.Body.String(), opProtection, c.name)
		require.Contains(t, rec.Body.String(), "no owner is set", c.name)
		require.Contains(t, rec.Body.String(), "operator layers", c.name)
		rec = opReq(t, w.r, http.MethodPatch, opSettings, map[string]any{"unset": []string{opGithubSecret}}, c.as)
		require.Equal(t, http.StatusForbidden, rec.Code, "%s clears the secret on the core route: %s", c.name, rec.Body.String())
		require.Contains(t, rec.Body.String(), "operator layers", c.name)
		rec = w.legacyPut(t, c.as, map[string]any{"oauth_github_client_secret": "arkham-synthetic-secret"})
		require.Equal(t, http.StatusForbidden, rec.Code, "%s sets the secret on the legacy route: %s", c.name, rec.Body.String())
		require.False(t, w.secretSetOnSurface(t), "%s: a refused write stored the secret", c.name)
		require.Equal(t, updates, w.settingsUpdates(t), "%s: a refused write recorded a core.settings.update", c.name)
	}
}

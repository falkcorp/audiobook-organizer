// file: internal/books/identity_owner_protect_message_test.go
// version: 1.0.0
// guid: 0e4a9c61-d3b7-4f28-8a15-6c2f7b9e1d43
// last-edited: 2026-11-29

package books

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"
)

// TestOwnerProtectBoot_LegacyRouteRefusalNamesTheRightReason: an owner-only key
// refused on PUT /api/v1/config says why the caller is not the owner, and the
// reason is the one core identity decided on, not the legacy request context's
// (which is never filled on this build and so called every caller a stranger to
// Cloudflare Access):
//
//   - an Access-verified admin who is not the owner is told this is not the
//     owner's sign-in, not to sign in through Access;
//   - a password session is told to sign in through Access.
//
// (An API key is refused earlier, for the admin permission, with a different
// message; it does not reach the owner words.)
func TestOwnerProtectBoot_LegacyRouteRefusalNamesTheRightReason(t *testing.T) {
	w := bootOwnerWorld(t)
	// A provider, so a sign-in field has something to change.
	rec := w.patch(t, w.owner, "core.auth.oidc.providers", `[{"id":"github","kind":"github","issuer":"","client_id":"robin-github","scopes":[],"allowed_emails":[],"allowed_domains":[],"default_role":"viewer","link_existing_by_email":false}]`)
	require.Equal(t, http.StatusOK, rec.Code, "the owner sets one provider: %s", rec.Body.String())

	const (
		notOwnersAccess = "this request is signed in as an unknown identity"
		needsAccess     = "Owner actions need you to sign in through Cloudflare Access"
	)
	for _, c := range []struct {
		name string
		as   func(*http.Request)
		want string
		not  string
	}{
		{"an Access-verified admin who is not the owner", w.accessAdmin, notOwnersAccess, needsAccess},
		{"a password session", w.session, needsAccess, notOwnersAccess},
	} {
		t.Run(c.name, func(t *testing.T) {
			rec := w.legacyPut(t, c.as, map[string]any{"oauth_default_role": "editor"})
			require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
			var body struct {
				Error string `json:"error"`
			}
			require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &body), rec.Body.String())
			require.Contains(t, body.Error, c.want)
			require.NotContains(t, body.Error, c.not)
			require.Contains(t, body.Error, "(oauth_default_role)", "the refusal names the key")
		})
	}
}

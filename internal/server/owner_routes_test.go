// file: internal/server/owner_routes_test.go
// guid: 7b2d9e41-6c85-4f30-a1e7-4c9f2b8d6a15

// Router-level coverage for the owner gate on the iTunes library (2026-10-07):
// every route that removes, overwrites or repoints iTunes tracks, or turns off
// the library's safety checks, answers only a verified Cloudflare Access
// sign-in as owner_email. The real router is driven with the sign-in bound as
// the verifying stage would bind it. Synthetic users and emails only.

package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/legacyoauth"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
)

const (
	ownerRouteEmail = "kowner@example.test"
	// The owner's address with U+212A KELVIN SIGN: a different IdP account
	// that strings.EqualFold (and the sign-in allowlist's ToLower) folds
	// onto the owner.
	ownerLookalikeEmail = "Kowner@example.test"
	otherAdminEmail     = "target@example.test"
)

// fakeAccessVerifier accepts the assertions it maps to claims. An assertion
// mapped to nil is a service token: valid, but it names no person
// (cfaccess.ErrNonIdentityAssertion, as the real verifier reports one).
type fakeAccessVerifier map[string]*legacyoauth.IdentityClaims

func (f fakeAccessVerifier) Verify(_ context.Context, raw string) (*legacyoauth.IdentityClaims, error) {
	if c, ok := f[raw]; ok {
		if c == nil {
			return nil, cfaccess.ErrNonIdentityAssertion
		}
		cp := *c
		return &cp, nil
	}
	return nil, errors.New("fake access verifier: unknown token")
}

type ownerRouteFixture struct {
	*credGuardFixture
}

func setupOwnerRouteServer(t *testing.T) *ownerRouteFixture {
	t.Helper()
	return setupOwnerRouteServerAuth(t, true)
}

// setupOwnerRouteServerAuth is setupOwnerRouteServer with local auth on or
// off. An Access sign-in is bound either way.
func setupOwnerRouteServerAuth(t *testing.T, authOn bool) *ownerRouteFixture {
	t.Helper()
	people := fakeAccessVerifier{
		"jwt-owner":     {Provider: legacyoauth.ProviderCFAccess, Subject: "sub-owner", Email: ownerRouteEmail, EmailVerified: true},
		"jwt-other":     {Provider: legacyoauth.ProviderCFAccess, Subject: "sub-other", Email: otherAdminEmail, EmailVerified: true},
		"jwt-lookalike": {Provider: legacyoauth.ProviderCFAccess, Subject: "sub-lookalike", Email: ownerLookalikeEmail, EmailVerified: true},
	}
	// Bind the person an assertion names, as the stage that verified it would.
	var bind gin.HandlerFunc
	apiGroupHookForTest = func(c *gin.Context) { bind(c) }
	t.Cleanup(func() { apiGroupHookForTest = nil })
	f := setupCredGuardServerWith(t, func(c *config.Config) {
		c.OwnerEmail = ownerRouteEmail
		c.OAuthAllowedEmails = ownerRouteEmail + "," + otherAdminEmail
		c.OAuthDefaultRole = auth.SeedRoleAdmin
		c.EnableAuth = authOn
	})
	// The owner's local account: an admin, so only the owner proof differs
	// between it and the password-session admin.
	_, err := f.store.CreateUser("synthetic-owner", ownerRouteEmail, "bcrypt", "x", []string{auth.SeedRoleAdmin}, "active")
	require.NoError(t, err)
	admin, err := f.store.GetUserByID(f.adminID)
	require.NoError(t, err)
	bind = func(c *gin.Context) {
		claims, err := people.Verify(c.Request.Context(), c.GetHeader(cfaccess.CFAccessHeader))
		if err != nil {
			return
		}
		// Every person here is an admin, so only the owner proof differs.
		user := *admin
		servermiddleware.BindCurrentUser(c, &user)
		ctx := auth.WithUser(c.Request.Context(), &user)
		ctx = auth.WithPermissions(ctx, servermiddleware.EffectivePermissionsFor(f.store, &user))
		ctx = auth.WithMethod(ctx, auth.MethodCFAccess)
		c.Request = c.Request.WithContext(auth.WithAccessEmail(ctx, claims.Email))
	}
	return &ownerRouteFixture{f}
}

// requestBody sends a request with a JSON body.
func (f *ownerRouteFixture) requestBody(method, path, body string, hdr map[string]string) *httptest.ResponseRecorder {
	req := httptest.NewRequest(method, path, strings.NewReader(body))
	req.Header.Set("Content-Type", "application/json")
	for k, v := range hdr {
		req.Header.Set(k, v)
	}
	w := httptest.NewRecorder()
	f.srv.router.ServeHTTP(w, req)
	return w
}

// ownerRefused reports whether w is the owner gate's refusal (every
// auth.OwnerProofWhyNot reason starts "Owner actions").
func ownerRefused(w *httptest.ResponseRecorder) bool {
	return w.Code == http.StatusForbidden && strings.Contains(w.Body.String(), "Owner actions")
}

// putOwnerEmail sends PUT /api/v1/config {"set":{"owner_email": email}}.
func (f *ownerRouteFixture) putOwnerEmail(email string, hdr map[string]string) *httptest.ResponseRecorder {
	return f.requestBody(http.MethodPut, "/api/v1/config", `{"set":{"owner_email":"`+email+`"}}`, hdr)
}

// TestOwnerTrustRoot_ConfigThroughTheRouter is the second review's BLOCKER
// end to end: once an owner is set, only the owner may change owner_email (or
// cf_access_*, enable_auth, oauth_allowed_emails); while none is set nobody
// may through the API, the would-be owner included (set OWNER_EMAIL on the
// host). Auth on and off.
func TestOwnerTrustRoot_ConfigThroughTheRouter(t *testing.T) {
	for _, authOn := range []bool{true, false} {
		name := "auth on"
		if !authOn {
			name = "auth off"
		}
		t.Run(name, func(t *testing.T) {
			f := setupOwnerRouteServerAuth(t, authOn)
			refused := map[string]map[string]string{
				"another admin's Access sign-in": {cfaccess.CFAccessHeader: "jwt-other"},
				"a look-alike Access sign-in":    {cfaccess.CFAccessHeader: "jwt-lookalike"},
				"password session":               {"Authorization": "Bearer " + f.sessionToken},
				"API key":                        {"Authorization": "Bearer " + f.apiKey},
			}
			if !authOn {
				refused["no sign-in"] = nil
			}
			for caller, hdr := range refused {
				w := f.putOwnerEmail(otherAdminEmail, hdr)
				assert.Equal(t, http.StatusForbidden, w.Code, "%s: %s", caller, w.Body.String())
				assert.Contains(t, w.Body.String(), "Owner actions need", caller)
				assert.Equal(t, ownerRouteEmail, config.Snapshot().OwnerEmail, "%s changed owner_email", caller)
				w = f.requestBody(http.MethodPut, "/api/v1/config", `{"set":{"cf_access_team_domain":"attacker.example.test"}}`, hdr)
				assert.Equal(t, http.StatusForbidden, w.Code, "%s cf_access_team_domain: %s", caller, w.Body.String())
				assert.Contains(t, w.Body.String(), "Owner actions need", caller)
			}
			// The owner may hand ownership on.
			w := f.putOwnerEmail(otherAdminEmail, map[string]string{cfaccess.CFAccessHeader: "jwt-owner"})
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
			assert.Equal(t, otherAdminEmail, config.Snapshot().OwnerEmail)

			// No owner: nobody sets the trust root through the API, the
			// would-be owner's own Access sign-in included (host only).
			config.SetForTest(func(c *config.Config) { c.OwnerEmail = "" })
			noOwner := map[string]map[string]string{
				"that person's Access sign-in":    {cfaccess.CFAccessHeader: "jwt-owner"},
				"another person's Access sign-in": {cfaccess.CFAccessHeader: "jwt-other"},
				"password session":                {"Authorization": "Bearer " + f.sessionToken},
				"API key":                         {"Authorization": "Bearer " + f.apiKey},
			}
			if !authOn {
				noOwner["no sign-in"] = nil
			}
			for caller, hdr := range noOwner {
				w := f.putOwnerEmail(ownerRouteEmail, hdr)
				assert.Equal(t, http.StatusForbidden, w.Code, "set owner_email by %s: %s", caller, w.Body.String())
				assert.Contains(t, w.Body.String(), "only on the server", caller)
				assert.Empty(t, config.Snapshot().OwnerEmail)
				w = f.requestBody(http.MethodPut, "/api/v1/config", `{"set":{"cf_access_team_domain":"attacker.example.test"}}`, hdr)
				assert.Equal(t, http.StatusForbidden, w.Code, "repoint cf_access by %s: %s", caller, w.Body.String())
				assert.Contains(t, w.Body.String(), "only on the server", caller)
			}
		})
	}
}

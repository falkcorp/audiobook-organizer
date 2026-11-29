// file: internal/books/identity_owner_protect_boot_test.go
// version: 1.0.0
// guid: a2954e09-7e6d-4e04-bcc6-1437ece5292e
// last-edited: 2026-11-29

package books

import (
	"bufio"
	"cmp"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreconfig "github.com/falkcorp/mediacore/config"
)

// Owner-only settings under core identity. Core's own rule for a ProtectOwner
// key is "owner-only once an owner is set"; it holds only while the app tells
// config whether an owner is set (app.Options.OwnerSet). These cells boot the
// real composition (core's kernel, books' declarations and Access extension,
// the real PATCH /api/core/v1/settings handler) and drive every owner-only key
// the surface exposes as the owner and as admins who are not.

const (
	opOwnerEmail = "alfred@example.test" // the Access person the fake verifier knows, owner_email below
	opAuditList  = "/api/core/v1/audit/export?action=core.settings.update&outcome=success"
	opSettings   = "/api/core/v1/settings"
	opProtection = "protection_required"
)

// ownerKeys are the seven owner-only keys the settings surface exposes, each
// with a value that differs from what the boot holds.
var ownerKeys = []struct {
	path  string
	value string
	// locked: the boot's environment supplies the key, so the owner's write
	// passes protection and is then refused by the operator lock (409).
	locked bool
}{
	{path: "core.auth.mode", value: `"disabled"`},
	{path: "core.auth.owner.required", value: `true`},
	{path: "core.auth.oidc.providers", value: `[{"id":"arkham","kind":"oidc","issuer":"https://id.example.com","client_id":"asylum","scopes":[],"allowed_emails":[],"allowed_domains":[],"default_role":"viewer","link_existing_by_email":false}]`},
	{path: "modules.books.identity.cf_access_aud", value: `"cf-aud-arkham"`},
	{path: "modules.books.identity.cf_access_team_domain", value: `"arkham.example.test"`},
	{path: "modules.books.cfaccess.allowed_emails", value: `"alfred@example.test,jason@example.test"`, locked: true},
	// Last: it changes who the owner is.
	{path: "modules.books.identity.owner_email", value: `"bruce@example.test"`},
}

var opAddr atomic.Int64

// opReq is one request through the root handler from an address of its own.
func opReq(t *testing.T, r *runningApp, method, path string, body any, decorate func(*http.Request)) *httptest.ResponseRecorder {
	t.Helper()
	n := opAddr.Add(1)
	rec := credJSON(t, r, method, path, body, func(req *http.Request) {
		req.RemoteAddr = fmt.Sprintf("192.0.2.%d:%d", 100+n%150, 43000+n)
		if decorate != nil {
			decorate(req)
		}
	})
	require.NotEqual(t, http.StatusTooManyRequests, rec.Code, "%s %s was rate limited; the cell proves nothing", method, path)
	return rec
}

func asCookie(ck *http.Cookie) func(*http.Request) { return func(r *http.Request) { r.AddCookie(ck) } }

func asAccess(assertion string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set(cfaccess.CFAccessHeader, assertion) }
}

// opWorld is a boot with three admins and an owner set.
//
//   - owner: alfred, an Access-verified person holding the admin role, whose
//     address is owner_email (verified: Cloudflare signed it).
//   - session: the bootstrap admin, a password session with another address.
//   - unverifiedMatch: an admin whose own e-mail is owner_email but was set by
//     the account itself, never verified. Only a verified address proves
//     ownership: this account is not the owner.
type opWorld struct {
	r               *runningApp
	admin           *coreAdmin
	owner           func(*http.Request)
	session         func(*http.Request)
	unverifiedMatch func(*http.Request)
}

// bootOwnerWorld boots the flip with the allow-list in the environment (Access
// admission needs it) and every other settings key under test free.
func bootOwnerWorld(t *testing.T) *opWorld {
	t.Helper()
	fake := newFakeAccessVerifier()
	t.Setenv("ABS_OIDC_REDIRECT_URIS", "")
	t.Setenv("ABO_BOOKS_ABS_AUTH_MODES", "cf,jwt")
	t.Setenv("ABO_BOOKS_CFACCESS_ALLOWED_EMAILS", opOwnerEmail)
	prev := config.Snapshot().OwnerEmail
	t.Cleanup(func() { config.Mutate(func(c *config.Config) { c.OwnerEmail = prev }) })
	r := runComposedWith(t, func(c *config.Config) {
		c.EnableAuth = true
		c.ABSAPIEnabled = true
		c.ABSJWTSecret = "synthetic-composed-app-secret-0123456789abcdef"
		c.ABSAuthModes = "cf,jwt"
		c.OAuthAllowedEmails = opOwnerEmail
	}, nil, nil, func(c *composed) { require.NoError(t, c.mod.idw.verifier.Bind(fake)) })
	w := &opWorld{r: r, admin: newCoreAdmin(t, r)}
	w.session = asCookie(w.admin.cookie)

	// The unverified match: an invited admin who sets their own e-mail to the
	// owner's address before the owner's first sign-in.
	_, jason := ownerInvitee(t, r, w.admin, "jason-todd", "admin")
	rec := opReq(t, r, http.MethodPatch, "/api/core/v1/me", map[string]string{"email": opOwnerEmail}, asCookie(jason))
	require.Equal(t, http.StatusOK, rec.Code, "the account sets its own e-mail: %s", rec.Body.String())
	w.unverifiedMatch = asCookie(jason)

	// The owner: alfred signs in through Access, then holds the admin role.
	rec = opReq(t, r, http.MethodGet, "/api/core/v1/me", nil, asAccess(accessAlfred))
	require.Equal(t, http.StatusOK, rec.Code, "the Access sign-in: %s", rec.Body.String())
	var me struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
		ID string `json:"id"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &me), rec.Body.String())
	id := cmp.Or(me.User.ID, me.ID)
	require.NotEmpty(t, id, rec.Body.String())
	rec = opReq(t, r, http.MethodPut, "/api/core/v1/users/"+id+"/roles", map[string]any{"roles": []string{"admin"}}, w.session)
	require.Equal(t, http.StatusOK, rec.Code, "granting the Access person the admin role: %s", rec.Body.String())
	w.owner = asAccess(accessAlfred)

	config.Mutate(func(c *config.Config) { c.OwnerEmail = opOwnerEmail })
	require.True(t, ownerRequiredNow(), "owner_email is set")
	return w
}

// keyState is one key as GET /api/core/v1/settings shows it.
type keyState struct {
	Effective  json.RawMessage `json:"effective"`
	Source     string          `json:"source"`
	LockedBy   string          `json:"locked_by"`
	Protection string          `json:"protection"`
	Pending    bool            `json:"pending"`
}

func (w *opWorld) states(t *testing.T) map[string]keyState {
	t.Helper()
	rec := opReq(t, w.r, http.MethodGet, opSettings, nil, w.session)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var all map[string]keyState
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &all), rec.Body.String())
	out := map[string]keyState{}
	for _, k := range ownerKeys {
		ks, ok := all[k.path]
		require.True(t, ok, "%s is not on the settings surface", k.path)
		out[k.path] = ks
	}
	return out
}

// settingsUpdates counts the successful core.settings.update audit records.
func (w *opWorld) settingsUpdates(t *testing.T) int {
	t.Helper()
	rec := opReq(t, w.r, http.MethodGet, opAuditList, nil, w.session)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	n := 0
	sc := bufio.NewScanner(rec.Body)
	sc.Buffer(nil, 1<<20)
	for sc.Scan() {
		if line := strings.TrimSpace(sc.Text()); line != "" {
			require.NotContains(t, line, "export_incomplete")
			n++
		}
	}
	require.NoError(t, sc.Err())
	return n
}

func (w *opWorld) patch(t *testing.T, as func(*http.Request), path, value string) *httptest.ResponseRecorder {
	t.Helper()
	return opReq(t, w.r, http.MethodPatch, opSettings, map[string]any{"set": map[string]json.RawMessage{path: json.RawMessage(value)}}, as)
}

// TestOwnerProtectBoot_OwnerOnlyKeysRefuseEveryAdminButTheOwner: each of the
// seven keys, once an owner is set, is refused with protection_required to an
// admin who is not the owner (a password session, and an admin whose e-mail
// equals owner_email without being verified) with nothing written, and is
// accepted from the owner.
func TestOwnerProtectBoot_OwnerOnlyKeysRefuseEveryAdminButTheOwner(t *testing.T) {
	w := bootOwnerWorld(t)
	before := w.states(t)
	for _, k := range ownerKeys {
		require.Equal(t, "owner", before[k.path].Protection, "%s is not declared ProtectOwner", k.path)
	}
	updates := w.settingsUpdates(t)

	callers := []struct {
		name string
		as   func(*http.Request)
	}{{"session admin", w.session}, {"admin with an unverified owner address", w.unverifiedMatch}}
	for _, k := range ownerKeys {
		for _, c := range callers {
			rec := w.patch(t, c.as, k.path, k.value)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s as %s: %s", k.path, c.name, rec.Body.String())
			require.Contains(t, rec.Body.String(), opProtection, "%s as %s", k.path, c.name)
		}
	}
	require.Equal(t, before, w.states(t), "a refused write changed a key")
	require.Equal(t, updates, w.settingsUpdates(t), "a refused write recorded a core.settings.update")

	for _, k := range ownerKeys {
		rec := w.patch(t, w.owner, k.path, k.value)
		if k.locked {
			require.Equal(t, http.StatusConflict, rec.Code, "%s as the owner: %s", k.path, rec.Body.String())
			require.Contains(t, rec.Body.String(), "locked", k.path)
			continue
		}
		require.Equal(t, http.StatusOK, rec.Code, "%s as the owner: %s", k.path, rec.Body.String())
		after := w.states(t)[k.path]
		require.NotEqual(t, before[k.path], after, "%s: the owner's accepted write left no trace", k.path)
		updates++
		require.Equal(t, updates, w.settingsUpdates(t), "%s: the owner's write recorded no core.settings.update", k.path)
	}
}

// TestOwnerProtectBoot_FlippedRuleAgreesWithHEADOnWhoIsTheOwner: HEAD's owner
// trust-root rule (appconfig ownerRootRefusal, reached through the installed
// Facade's Update with the Actor HEAD's handler builds) and the flipped rule
// (the settings route: OwnerSet and the principal's owner assurance) are asked
// the same question for the same store and callers.
func TestOwnerProtectBoot_FlippedRuleAgreesWithHEADOnWhoIsTheOwner(t *testing.T) {
	w := bootOwnerWorld(t)
	const key, head = "modules.books.identity.cf_access_aud", "cf_access_aud"
	var n atomic.Int64
	next := func() string { return fmt.Sprintf("\"cf-aud-%d\"", n.Add(1)) }

	// headRefused asks HEAD's rule: Actor.Owner is auth.OwnerProofWhyNot == ""
	// for the request's method and verified Access address.
	headRefused := func(method auth.Method, accessEmail string) bool {
		ctx := auth.WithAccessEmail(auth.WithMethod(context.Background(), method), accessEmail)
		owner := auth.OwnerProofWhyNot(ctx, config.Snapshot().OwnerEmail, "") == ""
		a := config.Actor{Subject: "u-head", Interactive: true, Owner: owner, Can: func(string) bool { return true }}
		_, err := config.Current().Update(context.Background(), a, config.Update{Set: map[string]json.RawMessage{head: json.RawMessage(next())}})
		if err == nil {
			return false
		}
		require.ErrorIs(t, err, coreconfig.ErrForbidden, "HEAD's refusal")
		return true
	}
	flippedRefused := func(as func(*http.Request)) bool {
		rec := w.patch(t, as, key, next())
		switch rec.Code {
		case http.StatusOK:
			return false
		case http.StatusForbidden:
			require.Contains(t, rec.Body.String(), opProtection)
			return true
		}
		t.Fatalf("flipped verdict: %d %s", rec.Code, rec.Body.String())
		return false
	}

	require.True(t, strings.EqualFold(config.Snapshot().OwnerEmail, opOwnerEmail))
	// A: the verified owner. B: an admin whose own address is the owner's but
	// unverified: both rules read the proof from the verified Access sign-in,
	// never from an account's address, so a password session is no owner. C:
	// an admin with another address.
	for _, c := range []struct {
		name         string
		as           func(*http.Request)
		method       auth.Method
		accessEmail  string
		wantRefusals bool
	}{
		{"A verified owner", w.owner, auth.MethodCFAccess, opOwnerEmail, false},
		{"B unverified match", w.unverifiedMatch, auth.MethodSession, "", true},
		{"C other address", w.session, auth.MethodSession, "", true},
	} {
		head, flipped := headRefused(c.method, c.accessEmail), flippedRefused(c.as)
		require.Equal(t, c.wantRefusals, head, "%s: HEAD's rule refused=%v", c.name, head)
		require.Equal(t, head, flipped, "%s: HEAD refused=%v, the flipped rule refused=%v", c.name, head, flipped)
	}

	// No owner set. The two rules differ here, and this cell states each as it
	// is: HEAD refuses these keys to everyone (the owner is named on the host,
	// never through a web session: appconfig/ownerroot.go), the flipped rule
	// leaves an ownerless deployment's owner-only keys to any interactive admin
	// (core ProtectOwner with OwnerSet false, the rule HEAD's ownerGateWhenOwnerSet
	// route gate shares). Which one the flip is to carry is the owner's call.
	config.Mutate(func(c *config.Config) { c.OwnerEmail = "" })
	require.False(t, ownerRequiredNow())
	require.True(t, headRefused(auth.MethodSession, ""), "HEAD, no owner: refused to an admin")
	require.True(t, headRefused(auth.MethodCFAccess, opOwnerEmail), "HEAD, no owner: refused even to the Access person")
	require.False(t, flippedRefused(w.session), "flipped, no owner: an interactive admin may write")
}

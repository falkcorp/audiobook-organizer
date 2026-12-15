// file: internal/books/identity_owner_protect_boot_test.go
// guid: a2954e09-7e6d-4e04-bcc6-1437ece5292e

package books

import (
	"bufio"
	"cmp"
	"encoding/json"
	"fmt"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	coreconfig "github.com/falkcorp/mediacore/config"
)

// Owner-only settings under core identity. Core's rule for a ProtectOwner key
// is "owner-only once an owner is set"; it holds only while config is told
// whether an owner is set (the kernel derives that from the Access extension's
// OwnerSet), and before an owner exists the app chooses between an admin
// being able to set it and nobody setting it through the API
// (app.Options.OwnerKeysOperatorOnlyUntilOwnerSet, which books turns on, as HEAD
// sets the owner only on the server). These cells boot the real composition
// (core's kernel, books' declarations and Access extension, the real handlers of
// both settings routes) and drive every owner-only key the surface exposes, in a
// world with an owner and in one without, as the owner and as callers who are
// not.

const (
	opOwnerEmail = "alfred@example.test" // the Access person the fake verifier knows, owner_email below
	opJokerEmail = "joker@example.test"  // a second Access person, admitted but never the owner
	opAuditList  = "/api/core/v1/audit/export?action=core.settings.update&outcome=success"
	opSettings   = "/api/core/v1/settings"
	opProtection = "protection_required"
)

// ownerKeys are the seven owner-only keys the settings surface exposes, each
// with a value that differs from what the boot holds. A provider's client secret
// is owner-only too but is a key per provider entry, and no entry exists at boot:
// it is covered by TestOwnerProtectBoot_ProviderSecret* (identity_owner_protect_secret_test.go).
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
	// The operator names the owner (env ABO_BOOKS_IDENTITY_OWNER_EMAIL), the one
	// way a fresh install past the R3 floor has one. Last: it would change who
	// the owner is.
	{path: "modules.books.identity.owner_email", value: `"bruce@example.test"`, locked: true},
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
//   - accessAdmin: joker, an Access-verified admin whose address is not
//     owner_email: signed in the owner's way, still not the owner.
//   - apiKey: a key with the admin scope, minted by the bootstrap admin.
type opWorld struct {
	r               *runningApp
	admin           *coreAdmin
	owner           func(*http.Request)
	session         func(*http.Request)
	unverifiedMatch func(*http.Request)
	accessAdmin     func(*http.Request)
	apiKey          func(*http.Request)
}

// bootOwnerWorld boots the flip with an owner set: alfred, whose address the
// operator names (never an admin's request).
func bootOwnerWorld(t *testing.T) *opWorld { return bootWorld(t, true, true) }

// bootUnownedWorld boots the flip with no owner set: owner_email is never
// given, so every owner-only key can be set on the operator layers only.
func bootUnownedWorld(t *testing.T) *opWorld { return bootWorld(t, false, false) }

// bootWorld boots the flip with the allow-list in the environment (Access
// admission needs it) and every other settings key under test free.
func bootWorld(t *testing.T, ownerSet, onDisk bool, wrap ...func(module.Module) module.Module) *opWorld {
	t.Helper()
	fake := newFakeAccessVerifier()
	t.Setenv("ABS_OIDC_REDIRECT_URIS", "")
	t.Setenv("ABO_BOOKS_ABS_AUTH_MODES", "cf,jwt")
	t.Setenv("ABO_BOOKS_CFACCESS_ALLOWED_EMAILS", opOwnerEmail+","+opJokerEmail)
	edit := func(c *config.Config) {
		c.EnableAuth = true
		c.ABSAPIEnabled = true
		c.ABSJWTSecret = "synthetic-composed-app-secret-0123456789abcdef"
		c.ABSAuthModes = "cf,jwt"
		c.OAuthAllowedEmails = opOwnerEmail + "," + opJokerEmail
	}
	bind := func(c *composed) { require.NoError(t, c.mod.idw.verifier.Bind(fake)) }
	var r *runningApp
	if !ownerSet && !onDisk {
		r = runComposedWith(t, edit, nil, nil, bind, wrap...)
	} else {
		// A store on disk, which a backup of it and a restore need.
		fx := newIdentityFixture(t)
		boot := func(env ...string) *runningApp {
			r := runComposedIn(t, fx.stateDir, func(c *config.Config) {
				edit(c)
				c.DatabasePath = fx.dbPath
				libroot.SetForTest(t, fx.dbDir)
			}, nil, func(o *app.Options) {
				o.StorageFS = storage.FS{}
				o.StateDir = fx.stateDir
				o.Env = append(append(os.Environ(), storagePathEnv+"="+fx.dbPath), env...)
				require.NoError(t, os.WriteFile(database.EncryptionKeyPath(fx.stateDir), fx.key, 0o600))
			}, bind, wrap...)
			for deadline := time.Now().Add(2 * time.Minute); ; time.Sleep(50 * time.Millisecond) {
				ready, err := shapedReady(r.composed)
				require.NoError(t, err)
				if ready {
					return r
				}
				require.True(t, time.Now().Before(deadline), "/health never reported ready")
			}
		}
		if ownerSet {
			// The owner arrives the one way a fresh install has: the operator
			// names it (env ABO_BOOKS_IDENTITY_OWNER_EMAIL). An install upgraded
			// through the cutover holds it as a stored override instead, which
			// no supported write can create on a fresh install.
			r = boot("ABO_BOOKS_IDENTITY_OWNER_EMAIL=" + opOwnerEmail)
		} else {
			r = boot()
		}
	}
	w := &opWorld{r: r, admin: newCoreAdmin(t, r)}
	w.session = asCookie(w.admin.cookie)

	// The unverified match: an invited admin who sets their own e-mail to the
	// owner's address before the owner's first sign-in.
	_, jason := ownerInvitee(t, r, w.admin, "jason-todd", "admin")
	rec := opReq(t, r, http.MethodPatch, "/api/core/v1/me", map[string]string{"email": opOwnerEmail}, asCookie(jason))
	require.Equal(t, http.StatusOK, rec.Code, "the account sets its own e-mail: %s", rec.Body.String())
	w.unverifiedMatch = asCookie(jason)

	// Two Access people, each signed in and then given the admin role: alfred,
	// whose address is owner_email (the owner when one is set), and joker.
	for _, p := range []struct {
		assertion string
		as        *func(*http.Request)
	}{{accessAlfred, &w.owner}, {accessJoker, &w.accessAdmin}} {
		rec = opReq(t, r, http.MethodGet, "/api/core/v1/me", nil, asAccess(p.assertion))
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
		*p.as = asAccess(p.assertion)
	}
	raw, _ := w.admin.mintKey("lucius-fox-signal", []string{"core:admin", "core:settings.manage"})
	w.apiKey = bearer(raw)

	require.Equal(t, ownerSet, ownerRequiredNow(), "owner_email is set exactly when the world has an owner")
	require.Equal(t, ownerSet, strings.EqualFold(config.Snapshot().OwnerEmail, opOwnerEmail))
	w.requireKeyTableIsTheDeclaredOwnerKeys(t)
	return w
}

// requireKeyTableIsTheDeclaredOwnerKeys: ownerKeys is the set of ProtectOwner
// keys this boot declares, no more and no fewer. A new owner-only key reaches
// the cells below the day it is declared, instead of being missed by a list
// somebody forgot to extend.
func (w *opWorld) requireKeyTableIsTheDeclaredOwnerKeys(t *testing.T) {
	t.Helper()
	rec := opReq(t, w.r, http.MethodGet, opSettings, nil, w.session)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	var all map[string]keyState
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &all), rec.Body.String())
	var declared, table []string
	for path, ks := range all {
		// A provider entry's client secret (core.auth.oidc.<id>.client_secret) is
		// ProtectOwner too, but it exists once per entry and the entry list is
		// empty at boot, so it has no row in the table; the cells over it are in
		// identity_owner_protect_secret_test.go. A boot that does carry an entry
		// (an operator-supplied provider list) is compared without them.
		if ks.Protection == "owner" && !oidcEntrySecretPath(path) {
			declared = append(declared, path)
		}
	}
	for _, k := range ownerKeys {
		table = append(table, k.path)
	}
	slices.Sort(declared)
	slices.Sort(table)
	require.Equal(t, table, declared, "the ProtectOwner keys of this boot differ from ownerKeys: extend the table, with a value that differs from the boot's")
}

// oidcEntrySecretPath is core.auth.oidc.<id>.client_secret, the secret key of one
// provider entry.
func oidcEntrySecretPath(path string) bool {
	rest, ok := strings.CutPrefix(path, "core.auth.oidc.")
	id, leaf, cut := strings.Cut(rest, ".")
	return ok && cut && leaf == "client_secret" && id != "" && id != "providers" && !strings.Contains(id, ".")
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
	}{
		{"session admin", w.session},
		{"admin with an unverified owner address", w.unverifiedMatch},
		{"Access-verified admin who is not the owner", w.accessAdmin},
		{"API key with the admin scope", w.apiKey},
	}
	for _, k := range ownerKeys {
		for _, c := range callers {
			rec := w.patch(t, c.as, k.path, k.value)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s as %s: %s", k.path, c.name, rec.Body.String())
			require.Contains(t, rec.Body.String(), opProtection, "%s as %s", k.path, c.name)
			require.NotContains(t, rec.Body.String(), "no owner is set", "%s as %s: an owner is set", k.path, c.name)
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

// legacyPut is PUT /api/v1/config, HEAD's own settings route, over the same
// composed app and callers as the core route.
func (w *opWorld) legacyPut(t *testing.T, as func(*http.Request), set map[string]any) *httptest.ResponseRecorder {
	t.Helper()
	return opReq(t, w.r, http.MethodPut, "/api/v1/config", map[string]any{"set": set}, as)
}

// TestOwnerProtectBoot_LegacyRouteAgreesWithCoreRouteOnWhoIsTheOwner: the same
// owner-only key is written through HEAD's PUT /api/v1/config and through core's
// PATCH /api/core/v1/settings by the same callers, and the two answer alike:
// the verified owner passes, an admin who is not the owner (a password session,
// an unverified address, a verified Access person who is someone else, an API
// key) is refused. Both routes are the real handlers of the composed app.
func TestOwnerProtectBoot_LegacyRouteAgreesWithCoreRouteOnWhoIsTheOwner(t *testing.T) {
	w := bootOwnerWorld(t)
	var n atomic.Int64
	next := func() string { return fmt.Sprintf("cf-aud-%d", n.Add(1)) }

	// refused is the route's verdict: a 200 wrote the key, a 403 refused it.
	refused := func(rec *httptest.ResponseRecorder, what string) bool {
		switch rec.Code {
		case http.StatusOK:
			return false
		case http.StatusForbidden:
			return true
		}
		t.Fatalf("%s: %d %s", what, rec.Code, rec.Body.String())
		return false
	}
	require.True(t, strings.EqualFold(config.Snapshot().OwnerEmail, opOwnerEmail))
	for _, c := range []struct {
		name         string
		as           func(*http.Request)
		wantRefusals bool
	}{
		{"verified owner", w.owner, false},
		{"unverified owner address", w.unverifiedMatch, true},
		{"password admin", w.session, true},
		{"Access-verified admin who is not the owner", w.accessAdmin, true},
		{"API key with the admin scope", w.apiKey, true},
	} {
		legacy := refused(w.legacyPut(t, c.as, map[string]any{"cf_access_aud": next()}), c.name+" on the legacy route")
		core := refused(w.patch(t, c.as, "modules.books.identity.cf_access_aud", fmt.Sprintf("%q", next())), c.name+" on the core route")
		require.Equal(t, c.wantRefusals, legacy, "%s: the legacy route refused=%v", c.name, legacy)
		require.Equal(t, legacy, core, "%s: legacy refused=%v, core refused=%v", c.name, legacy, core)
	}
}

// viewValue is one key's value as HEAD's settings view (the installed Facade)
// shows it, JSON-encoded.
func viewValue(t *testing.T, head string) string {
	t.Helper()
	for _, k := range config.Current().View().Keys {
		if k.Name == head {
			return string(k.Value)
		}
	}
	t.Fatalf("%s is not in the settings view", head)
	return ""
}

// TestOwnerProtectBoot_LegacyRouteOAuthFieldsAreOwnerOnlyAndSavesStillWork: the
// legacy sign-in fields that fold into core.auth.oidc.providers (one ProtectOwner
// key) are owner-only through HEAD's PUT /api/v1/config: the verified owner is
// let in; a session admin, an Access-verified admin who is not the owner and an
// API key are refused; a whole-form save that resends those fields unchanged
// beside one ordinary admin key goes through for the session admin; and the
// owner can name a new owner through the legacy route.
func TestOwnerProtectBoot_LegacyRouteOAuthFieldsAreOwnerOnlyAndSavesStillWork(t *testing.T) {
	w := bootOwnerWorld(t)
	const role = "oauth_default_role"
	// One sign-in provider, set by the owner through core's own route (the
	// legacy fields read and write the entry of that list).
	rec := w.patch(t, w.owner, "core.auth.oidc.providers", fmt.Sprintf(
		`[{"id":"github","kind":"github","issuer":"","client_id":"robin-github","scopes":[],"allowed_emails":[%q],"allowed_domains":[],"default_role":"viewer","link_existing_by_email":false}]`,
		opOwnerEmail))
	require.Equal(t, http.StatusOK, rec.Code, "the owner sets one provider: %s", rec.Body.String())
	require.Contains(t, viewValue(t, role), "viewer")
	require.Contains(t, viewValue(t, "oauth_github_client_id"), "robin-github")

	// A form save: the oauth fields as they are, plus one ordinary admin key.
	// Nothing about sign-in changes, so an admin who is not the owner may make it.
	save := map[string]any{"enable_rate_limit": false}
	// The other owner-only keys go back as they are too.
	// owner_email is left out: the operator sets it, and a client leaves a
	// locked key out of its form (TestOwnerProtectBoot_LockedOwnerKeyIsNotDroppedAsUnchanged).
	for _, head := range []string{"oauth_default_role", "oauth_enabled", "oauth_github_client_id", "oauth_google_client_id",
		"cf_access_aud", "cf_access_team_domain"} {
		save[head] = json.RawMessage(viewValue(t, head))
	}
	rec = w.legacyPut(t, w.session, save)
	require.Equal(t, http.StatusOK, rec.Code, "a session admin's form save with unchanged oauth fields: %s", rec.Body.String())
	require.Equal(t, "false", viewValue(t, "enable_rate_limit"))

	// Changing a sign-in field is the owner's: refused to every admin who is
	// not, with the value unchanged, and taken from the verified owner.
	for _, c := range []struct {
		name string
		as   func(*http.Request)
	}{
		{"a session admin", w.session},
		{"an Access-verified admin who is not the owner", w.accessAdmin},
		{"an API key", w.apiKey},
	} {
		rec = w.legacyPut(t, c.as, map[string]any{role: "editor"})
		require.Equal(t, http.StatusForbidden, rec.Code, "%s changes the default role: %s", c.name, rec.Body.String())
		require.Contains(t, viewValue(t, role), "viewer", "a refused write changed the role")
	}
	rec = w.legacyPut(t, w.owner, map[string]any{role: "editor"})
	require.Equal(t, http.StatusOK, rec.Code, "the verified owner changes the default role: %s", rec.Body.String())
	require.Contains(t, viewValue(t, role), "editor", "the owner's write did not take")

	// A provider's client secret belongs to the list: the owner stores one, and
	// an admin who is not the owner can neither replace it nor clear it, though
	// the list itself is unchanged by either.
	rec = w.legacyPut(t, w.owner, map[string]any{"oauth_github_client_secret": "gotham-synthetic-secret"})
	require.Equal(t, http.StatusOK, rec.Code, "the verified owner stores the client secret: %s", rec.Body.String())
	for _, c := range []struct {
		name string
		as   func(*http.Request)
	}{
		{"a session admin", w.session},
		{"an Access-verified admin who is not the owner", w.accessAdmin},
		{"an API key", w.apiKey},
	} {
		for what, value := range map[string]string{"replaces": "arkham-synthetic-secret", "clears": ""} {
			rec = w.legacyPut(t, c.as, map[string]any{"oauth_github_client_secret": value})
			require.Equal(t, http.StatusForbidden, rec.Code, "%s %s the client secret: %s", c.name, what, rec.Body.String())
		}
	}

	// Naming a new owner is the operator's: even the verified owner meets the lock.
	rec = w.legacyPut(t, w.owner, map[string]any{"owner_email": "bruce@example.test"})
	require.Equal(t, http.StatusConflict, rec.Code, "the verified owner names a new owner through the legacy route: %s", rec.Body.String())
	require.Equal(t, opOwnerEmail, config.Snapshot().OwnerEmail)
}

// bearer authenticates a request as an API key.
func bearer(raw string) func(*http.Request) {
	return func(r *http.Request) { r.Header.Set("Authorization", "Bearer "+raw) }
}

// TestOwnerProtectBoot_NoOwnerSetEveryKeyRefusesEveryCaller: with owner_email
// unset, each of the seven keys is refused with protection_required to an
// interactive password admin and to an API key holding the admin scope, with
// nothing written and no core.settings.update recorded. The refusal says that
// no owner is set and the key is for the operator layers, not that a stronger
// credential would do. HEAD's Facade refuses the same callers the HEAD
// counterpart of each key that has one, so the two builds agree.
func TestOwnerProtectBoot_NoOwnerSetEveryKeyRefusesEveryCaller(t *testing.T) {
	w := bootUnownedWorld(t)
	before := w.states(t)
	updates := w.settingsUpdates(t)

	callers := []struct {
		name string
		as   func(*http.Request)
	}{
		{"password admin", w.session},
		{"Access-verified admin", w.accessAdmin},
		{"API key with the admin scope", w.apiKey},
	}
	for _, k := range ownerKeys {
		for _, c := range callers {
			rec := w.patch(t, c.as, k.path, k.value)
			require.Equal(t, http.StatusForbidden, rec.Code, "%s as %s: %s", k.path, c.name, rec.Body.String())
			require.Contains(t, rec.Body.String(), opProtection, "%s as %s", k.path, c.name)
			require.Contains(t, rec.Body.String(), "no owner is set", "%s as %s: the refusal does not say why", k.path, c.name)
			require.Contains(t, rec.Body.String(), "operator layers", "%s as %s: the refusal does not say where the key can be set", k.path, c.name)
		}
	}
	require.Equal(t, before, w.states(t), "a refused write changed a key")
	require.Equal(t, updates, w.settingsUpdates(t), "a refused write recorded a core.settings.update")
	require.Empty(t, config.Snapshot().OwnerEmail)

	// HEAD's side: the same two callers through the installed Facade, for every
	// key that has a HEAD counterpart (core.auth.owner.required is new, and
	// core.auth.oidc.providers folds several HEAD rows).
	headKeys := []struct{ head, value string }{
		{"owner_email", `"bruce@example.test"`},
		{"cf_access_team_domain", `"arkham.example.test"`},
		{"cf_access_aud", `"cf-aud-arkham"`},
		{"enable_auth", `false`},
		{"oauth_allowed_emails", `"alfred@example.test,jason@example.test"`},
	}
	f := config.Current()
	require.NotNil(t, f)
	for _, hk := range headKeys {
		for who, a := range map[string]config.Actor{
			"password admin":               {Subject: "u-head", Interactive: true, Can: func(string) bool { return true }},
			"API key with the admin scope": {Subject: "key:head", Can: func(string) bool { return true }},
		} {
			gen := f.Generation()
			_, err := f.Update(t.Context(), a, config.Update{Set: map[string]json.RawMessage{hk.head: json.RawMessage(hk.value)}})
			require.ErrorIs(t, err, coreconfig.ErrForbidden, "HEAD, %s, %s", who, hk.head)
			require.Equal(t, gen, f.Generation(), "HEAD wrote %s for %s", hk.head, who)
		}
	}
	require.Equal(t, before, w.states(t), "HEAD's refusals changed a key")
}

// TestOwnerProtectBoot_NoOwnerSetOwnerEmailIsNotWritable: with no owner set,
// the owner setting is not writable through the API by an interactive admin.
// The write is refused, owner_email stays unset, and no owner gate opens
// afterwards: the next owner-only write from the same admin is refused too.
func TestOwnerProtectBoot_NoOwnerSetOwnerEmailIsNotWritable(t *testing.T) {
	w := bootUnownedWorld(t)
	const mine = "harvey-dent@example.test"
	rec := opReq(t, w.r, http.MethodPatch, "/api/core/v1/me", map[string]string{"email": mine}, w.session)
	require.Equal(t, http.StatusOK, rec.Code, "the account update: %s", rec.Body.String())
	updates := w.settingsUpdates(t)

	rec = w.patch(t, w.session, "modules.books.identity.owner_email", fmt.Sprintf("%q", mine))
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), opProtection)

	st := w.states(t)["modules.books.identity.owner_email"]
	require.NotEqual(t, "override", st.Source, "owner_email was written")
	require.NotContains(t, string(st.Effective), mine)
	require.Empty(t, config.Snapshot().OwnerEmail)
	require.False(t, ownerRequiredNow(), "no owner gate may open")
	require.Equal(t, updates, w.settingsUpdates(t))

	// Still no owner: another owner-only key is refused to the same admin too.
	rec = w.patch(t, w.session, "modules.books.identity.cf_access_team_domain", `"arkham.example.test"`)
	require.Equal(t, http.StatusForbidden, rec.Code, rec.Body.String())
	require.False(t, ownerRequiredNow())
}

// TestIdentityOptions_OwnerKeysAreOperatorOnlyUntilAnOwnerExists: books asks
// core for the operator-only rule, and registers the owner verifier whose
// OwnerSet the kernel derives "an owner is set" from. Without the flag the
// world above would be the admin-writable rule.
func TestIdentityOptions_OwnerKeysAreOperatorOnlyUntilAnOwnerExists(t *testing.T) {
	_, opts, _ := composedOptions(t, false, "", nil, nil)
	require.True(t, opts.OwnerKeysOperatorOnlyUntilOwnerSet)
	require.Len(t, opts.Authenticators, 1)
	require.True(t, opts.Authenticators[0].Spec.OwnerVerifier)
	require.NotNil(t, opts.Authenticators[0].OwnerSet)
}

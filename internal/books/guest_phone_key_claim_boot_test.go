// file: internal/books/guest_phone_key_claim_boot_test.go
// version: 0.1.0
// guid: 5d2f7c84-1b96-4e30-a8d7-6c0e93b1f245
// last-edited: 2026-11-22

package books

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/module"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/server"
)

// The guest's phone-app key under core identity, through the real composition
// (F4-08 B10s). The accept goes through CORE's route (core consumes the invite,
// signs the guest in, and its response carries no books secret); the claim is
// then one call to books' POST /api/v1/auth/phone-key/claim with that session.
//
// Cloudflare is faked below the clients, in the transport of the one http.Client
// the server hands its Cloudflare API clients (server.WithCloudflareHTTPClient,
// set through withCloudflareHTTP), so the production mint code runs unchanged.
// Nothing swaps http.DefaultTransport: that write is process-wide, and its restore
// at the test's end raced the server's background goroutines (the revoke on a
// disabled account), which read the global until their work has drained.

const (
	claimAccountID = "0123456789abcdef0123456789abcdef"
	claimPolicyID  = "aaaaaaaa-1111-2222-3333-bbbbbbbbbbbb"
	// claimGuestsPolicyID is the guest e-mail policy the guest-policy sync edits
	// (the service-auth policy above is the token policy).
	claimGuestsPolicyID = "eeeeeeee-1111-2222-3333-ffffffffffff"
	claimTokenID        = "cccccccc-1111-2222-3333-dddddddddddd"
	claimClientID       = "robin-client-id.access"
	claimSecret         = "SENTINEL-boot-claim-secret-0123456789abcdef"
	claimGuestPass      = "Gotham-Robin-Passw0rd-9931"
)

// cloudflareFake serves the two Cloudflare endpoints the mint uses: the service
// token create and the (stateful) Access policy, with the GET-PUT-GET verify.
type cloudflareFake struct {
	mu      sync.Mutex
	tokens  int
	deleted int
	include []any
	// guests, when set (routeGuestPolicy), answers the guests' e-mail policy.
	guests *gpCF
}

// newCloudflareFake is an empty fake. Its client reaches nothing else: a request
// to any host but Cloudflare's API fails the call instead of leaving the process.
func newCloudflareFake() *cloudflareFake { return &cloudflareFake{} }

// client is the http.Client a server sends its Cloudflare API calls through.
func (f *cloudflareFake) client() *http.Client { return &http.Client{Transport: f} }

// routeGuestPolicy makes g answer the guests' e-mail policy, so one fake serves
// both Cloudflare halves, told apart by policy id. It may be called after the
// boot: the route is read under the fake's lock on every request.
func (f *cloudflareFake) routeGuestPolicy(g *gpCF) {
	f.mu.Lock()
	defer f.mu.Unlock()
	f.guests = g
}

// withCloudflareHTTP hands the booted server hc for its Cloudflare API clients.
// It must be the FIRST module wrapper of a boot: it sets a field of books'
// own module, which a later wrapper hides, and the server is built in Register.
func withCloudflareHTTP(hc *http.Client) func(module.Module) module.Module {
	return func(m module.Module) module.Module {
		bm, err := asBooks(m)
		if err != nil {
			panic("withCloudflareHTTP must be the first module wrapper of the boot: " + err.Error())
		}
		bm.cloudflareHTTP = hc
		return m
	}
}

func (f *cloudflareFake) RoundTrip(r *http.Request) (*http.Response, error) {
	if r.URL.Host != "api.cloudflare.com" {
		return nil, fmt.Errorf("cloudflareFake: unexpected request to host %q", r.URL.Host)
	}
	f.mu.Lock()
	guests := f.guests
	f.mu.Unlock()
	if guests != nil && strings.Contains(r.URL.Path, "/access/policies/"+claimGuestsPolicyID) {
		rec := httptest.NewRecorder()
		guests.ServeHTTP(rec, r)
		res := rec.Result()
		res.Request = r
		res.Body = io.NopCloser(strings.NewReader(rec.Body.String()))
		return res, nil
	}
	f.mu.Lock()
	defer f.mu.Unlock()
	reply := func(code int, result any) (*http.Response, error) {
		raw, _ := json.Marshal(map[string]any{"success": code/100 == 2, "errors": []any{}, "result": result})
		return &http.Response{
			StatusCode: code, Status: http.StatusText(code), Proto: "HTTP/1.1", ProtoMajor: 1, ProtoMinor: 1,
			Header: http.Header{"Content-Type": {"application/json"}}, Body: io.NopCloser(bytes.NewReader(raw)), Request: r,
		}, nil
	}
	switch {
	case r.Method == http.MethodPost && strings.HasSuffix(r.URL.Path, "/access/service_tokens"):
		f.tokens++
		return reply(http.StatusOK, map[string]any{
			"id": claimTokenID, "client_id": claimClientID, "client_secret": claimSecret, "name": "aorg-guest-x",
		})
	case r.Method == http.MethodGet && strings.HasSuffix(r.URL.Path, "/access/service_tokens/"+claimTokenID):
		// The revoke reads the token back and deletes it only when it is ours.
		return reply(http.StatusOK, map[string]any{"id": claimTokenID, "client_id": claimClientID, "name": "aorg-guest-x"})
	case r.Method == http.MethodDelete && strings.HasSuffix(r.URL.Path, "/access/service_tokens/"+claimTokenID):
		f.deleted++
		return reply(http.StatusOK, map[string]any{"id": claimTokenID})
	case strings.Contains(r.URL.Path, "/access/policies/"+claimPolicyID):
		if r.Method == http.MethodPut {
			var body map[string]any
			if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
				return reply(http.StatusBadRequest, nil)
			}
			f.include, _ = body["include"].([]any)
		}
		inc := f.include
		if inc == nil {
			inc = []any{map[string]any{"email": map[string]any{"email": "bruce@wayne.example"}}}
		}
		return reply(http.StatusOK, map[string]any{"id": claimPolicyID, "name": "books", "decision": "non_identity", "include": inc})
	}
	return reply(http.StatusNotFound, nil)
}

func (f *cloudflareFake) minted() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.tokens
}

// revoked is how many times the service token was deleted at Cloudflare.
func (f *cloudflareFake) revoked() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.deleted
}

// bootGuestKeyApp boots the composition with the phone-app key feature on; wrap,
// when given, wraps the books module as runComposedWith takes it.
func bootGuestKeyApp(t *testing.T, wrap ...func(module.Module) module.Module) (*runningApp, *cloudflareFake) {
	t.Helper()
	return bootGuestKeyWithMail(t, "mail.batcave.example", "587", wrap...)
}

// bootGuestKeyMailed is bootGuestKeyApp with a mail server that really receives
// what the deployment sends, so an admin's invitation with send_email goes out
// and core's e-mailed flag is set through books' own invite route (B10t).
func bootGuestKeyMailed(t *testing.T, wrap ...func(module.Module) module.Module) (*runningApp, *cloudflareFake, *bootSMTP) {
	t.Helper()
	smtp, port := startBootSMTP(t)
	r, cf := bootGuestKeyWithMail(t, "127.0.0.1", strconv.Itoa(port), wrap...)
	return r, cf, smtp
}

func bootGuestKeyWithMail(t *testing.T, mailHost, mailPort string, wrap ...func(module.Module) module.Module) (*runningApp, *cloudflareFake) {
	t.Helper()
	// The Cloudflare settings are operator-only: their layer is the environment.
	t.Setenv("ABO_BOOKS_CFGUESTS_ACCOUNT_ID", claimAccountID)
	t.Setenv("ABO_BOOKS_CFGUESTS_POLICY_API_TOKEN", "Fox-policy-token-0902")
	t.Setenv("ABO_BOOKS_CFGUESTS_GUESTS_POLICY_ID", claimGuestsPolicyID)
	t.Setenv("ABO_BOOKS_CFGUESTS_SERVICE_AUTH_POLICY_ID", claimPolicyID)
	t.Setenv("ABO_BOOKS_CFGUESTS_GUEST_SERVICE_TOKENS", "true")
	// A key is e-mailed on an admin reissue, so the deployment must be able to
	// mail (the reissue's deployment check comes before its account check).
	t.Setenv("ABO_CORE_HTTP_PUBLIC_BASE_URL", "https://batcave.example")
	t.Setenv("ABO_INTEGRATIONS_NOTIFY_EMAIL_HOST", mailHost)
	t.Setenv("ABO_INTEGRATIONS_NOTIFY_EMAIL_PORT", mailPort)
	t.Setenv("ABO_INTEGRATIONS_NOTIFY_EMAIL_FROM", "alfred@batcave.example")
	port, _ := strconv.Atoi(mailPort)
	cf := newCloudflareFake()
	wrap = append([]func(module.Module) module.Module{withCloudflareHTTP(cf.client())}, wrap...)
	r := runComposedWith(t, func(c *config.Config) {
		c.EnableAuth = true
		c.CFAccountID = claimAccountID
		c.CFPolicyAPIToken = "Fox-policy-token-0902"
		c.CFGuestsPolicyID = claimGuestsPolicyID
		c.CFServiceAuthPolicyID = claimPolicyID
		c.CFGuestServiceTokens = true
		c.PublicBaseURL = "https://batcave.example"
		c.SMTPHost, c.SMTPPort, c.SMTPFrom = mailHost, port, "alfred@batcave.example"
	}, nil, nil, nil, wrap...)
	return r, cf
}

func doJSON(t *testing.T, h http.Handler, method, path string, body any, ck *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	var rd io.Reader
	if body != nil {
		raw, err := json.Marshal(body)
		require.NoError(t, err)
		rd = bytes.NewReader(raw)
	}
	req := httptest.NewRequest(method, path, rd)
	req.Header.Set("Content-Type", "application/json")
	req.RemoteAddr = "192.0.2.10:41000"
	if ck != nil {
		req.AddCookie(ck)
	}
	rec := httptest.NewRecorder()
	h.ServeHTTP(rec, req)
	return rec
}

func sessionCookie(t *testing.T, rec *httptest.ResponseRecorder) *http.Cookie {
	t.Helper()
	for _, ck := range rec.Result().Cookies() {
		if strings.HasSuffix(ck.Name, "session_id") && ck.Value != "" {
			return ck
		}
	}
	t.Fatalf("no session cookie: %v", rec.Result().Header["Set-Cookie"])
	return nil
}

// inviteAndAccept has the admin invite robin (an e-mailed admin invitation is
// what the hook would flag) and robin accept it through core's route. It returns
// robin's session cookie and the accepted user's id.
func inviteAndAccept(t *testing.T, r *runningApp, username, email string) (guest *http.Cookie, guestID string, admin *http.Cookie) {
	t.Helper()
	admin = bootstrapAdmin(t, r)
	guest, guestID, _ = inviteGuest(t, r, admin, username, email)
	return guest, guestID, admin
}

// inviteGuest is inviteAndAccept for an admin who is already signed in. It also
// returns the invite's public id, the handle an admin's list and the lifecycle
// payload name.
func inviteGuest(t *testing.T, r *runningApp, admin *http.Cookie, username, email string) (guest *http.Cookie, guestID, inviteID string) {
	t.Helper()
	h := r.app.Handler()
	rec := doJSON(t, h, http.MethodPost, "/api/core/v1/users/invites",
		map[string]string{"username": username, "email": email, "role": "viewer"}, admin)
	require.Equal(t, http.StatusCreated, rec.Code, rec.Body.String())
	var created struct {
		Link   string `json:"link"`
		Invite struct {
			ID string `json:"id"`
		} `json:"invite"`
	}
	require.NoError(t, json.Unmarshal(rec.Body.Bytes(), &created), rec.Body.String())
	_, token, ok := strings.Cut(created.Link, "#token=")
	require.True(t, ok, "invite link has no token fragment: %q", created.Link)

	acc := doJSON(t, h, http.MethodPost, "/api/core/v1/auth/invites/accept",
		map[string]string{"token": token, "password": claimGuestPass}, nil)
	require.Equal(t, http.StatusOK, acc.Code, acc.Body.String())
	// Core's accept answers with a session and the account; it carries no books
	// secret (it cannot: it is core's response).
	assert.NotContains(t, acc.Body.String(), claimSecret)
	assert.NotContains(t, acc.Body.String(), "client_secret")
	var opened struct {
		User struct {
			ID string `json:"id"`
		} `json:"user"`
	}
	require.NoError(t, json.Unmarshal(acc.Body.Bytes(), &opened), acc.Body.String())
	require.NotEmpty(t, opened.User.ID, acc.Body.String())
	return sessionCookie(t, acc), opened.User.ID, created.Invite.ID
}

func claimKey(t *testing.T, r *runningApp, ck *http.Cookie) *httptest.ResponseRecorder {
	t.Helper()
	return doJSON(t, r.app.Handler(), http.MethodPost, "/api/v1/auth/phone-key/claim", nil, ck)
}

func TestIdentityBoot_GuestClaimsThePhoneKeyOnceThroughCoresAccept(t *testing.T) {
	r, cf := bootGuestKeyApp(t)
	guest, guestID, _ := inviteAndAccept(t, r, "robin", "robin@wayne.example")
	srv := r.mod.srv.Load()
	require.NotNil(t, srv)

	// No entitlement was offered (the hook is S2): production refuses every claim.
	refused := claimKey(t, r, guest)
	require.Equal(t, http.StatusNotFound, refused.Code, refused.Body.String())
	assert.Contains(t, refused.Body.String(), "PHONE_KEY_CLAIM_REFUSED")
	assert.Zero(t, cf.minted())

	// The hook's trigger, as it will call it once core has committed the accept.
	require.True(t, srv.OfferGuestKeyClaim(server.GuestKeyOffer{UserID: guestID, InviteID: "inv-batcave-1", BindEmailOnAccept: true, CreatorHeldAdmin: true}))

	w := claimKey(t, r, guest)
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Contains(t, w.Header().Get("Cache-Control"), "no-store")
	assert.Contains(t, w.Body.String(), claimSecret, "the guest is shown the key once")
	assert.Contains(t, w.Body.String(), claimClientID)
	assert.Equal(t, 1, cf.minted())

	// A second claim gets nothing and mints nothing.
	again := claimKey(t, r, guest)
	require.Equal(t, http.StatusNotFound, again.Code, again.Body.String())
	assert.NotContains(t, again.Body.String(), claimSecret)
	assert.Contains(t, again.Header().Get("Cache-Control"), "no-store")
	assert.Equal(t, 1, cf.minted())

	// The secret is in no log and not in the store (only its hash).
	assert.NotContains(t, r.newLog.String(), claimSecret)
	assert.NotContains(t, r.newLog.String(), "Fox-policy-token-0902")
	assertSecretNotStored(t, r, claimSecret)
	rec, ok := database.AsCapability[database.GuestServiceTokenStore](r.store)
	require.True(t, ok)
	row, gerr := rec.GetGuestServiceToken(guestID)
	require.NoError(t, gerr)
	require.NotNil(t, row)
	assert.Equal(t, database.GuestTokenActive, row.Status)
	assert.NotEmpty(t, row.SecretHash)
}

// TestIdentityBoot_LiveServerClaimMatchesTheSPAContract (B10g checklist): the SPA's
// claim call (web/src/services/phoneKeyClaim.ts, F4-08 B8) against B10s's real
// endpoint over the running server's socket, read the way the SPA reads it: POST,
// same origin, the session cookie, no body, Accept: application/json. Only a 200
// is shown; its body carries phone_app (bare, or data.phone_app under the
// RespondWithOK envelope) with status "issued" and both halves of the key and
// their header names. Before an offer and after the one claim the answer is a
// 404, which the SPA shows nothing for.
func TestIdentityBoot_LiveServerClaimMatchesTheSPAContract(t *testing.T) {
	r, _ := bootGuestKeyApp(t)
	guest, guestID, _ := inviteAndAccept(t, r, "robin", "robin@wayne.example")
	srv := r.mod.srv.Load()
	require.NotNil(t, srv)
	origin := "http://" + r.addr.String()
	claim := func() (*http.Response, []byte) {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, origin+"/api/v1/auth/phone-key/claim", nil)
		require.NoError(t, err)
		req.Header.Set("Accept", "application/json")
		req.Header.Set("Origin", origin)
		req.AddCookie(guest)
		res, err := http.DefaultClient.Do(req)
		require.NoError(t, err)
		defer res.Body.Close()
		b, err := io.ReadAll(res.Body)
		require.NoError(t, err)
		return res, b
	}

	res, body := claim()
	require.Equal(t, http.StatusNotFound, res.StatusCode, "before an offer: %s", body)

	require.True(t, srv.OfferGuestKeyClaim(server.GuestKeyOffer{UserID: guestID, InviteID: "inv-batcave-live", BindEmailOnAccept: true, CreatorHeldAdmin: true}))
	res, body = claim()
	require.Equal(t, http.StatusOK, res.StatusCode, "%s", body)
	assert.Contains(t, res.Header.Get("Content-Type"), "application/json")
	assert.Contains(t, res.Header.Get("Cache-Control"), "no-store")
	type phoneApp struct {
		Status       string `json:"status"`
		ClientID     string `json:"client_id"`
		ClientSecret string `json:"client_secret"`
		IDHeader     string `json:"id_header"`
		SecretHeader string `json:"secret_header"`
	}
	var env struct {
		PhoneApp *phoneApp `json:"phone_app"`
		Data     *struct {
			PhoneApp *phoneApp `json:"phone_app"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &env), "%s", body)
	got := env.PhoneApp
	if got == nil && env.Data != nil {
		got = env.Data.PhoneApp
	}
	require.NotNil(t, got, "no phone_app at the top level or under data: the SPA shows nothing for %s", body)
	assert.Equal(t, "issued", got.Status)
	assert.Equal(t, claimClientID, got.ClientID)
	assert.Equal(t, claimSecret, got.ClientSecret)
	assert.NotEmpty(t, got.IDHeader, "the SPA names the client ID's header")
	assert.NotEmpty(t, got.SecretHeader, "the SPA names the secret's header")

	res, body = claim()
	require.Equal(t, http.StatusNotFound, res.StatusCode, "a second claim: %s", body)
	assert.NotContains(t, string(body), claimSecret)
}

// assertSecretNotStored scans every key and value of books' store for the secret
// in clear: only its hash may be kept.
func assertSecretNotStored(t *testing.T, r *runningApp, secret string) {
	t.Helper()
	kvs, err := r.store.ScanPrefix("")
	require.NoError(t, err)
	require.NotEmpty(t, kvs)
	for _, kv := range kvs {
		assert.NotContains(t, string(kv.Key), secret)
		assert.NotContains(t, string(kv.Value), secret, "the secret is stored in clear under %s", kv.Key)
	}
}

func TestIdentityBoot_AnotherSignedInUserCannotTakeTheGuestsKey(t *testing.T) {
	r, cf := bootGuestKeyApp(t)
	_, guestID, admin := inviteAndAccept(t, r, "robin", "robin@wayne.example")
	require.True(t, r.mod.srv.Load().OfferGuestKeyClaim(server.GuestKeyOffer{UserID: guestID, InviteID: "inv-batcave-1", BindEmailOnAccept: true, CreatorHeldAdmin: true}))

	// The admin is signed in, as a different user, and asks.
	w := claimKey(t, r, admin)
	require.Equal(t, http.StatusNotFound, w.Code, w.Body.String())
	assert.NotContains(t, w.Body.String(), claimSecret)
	assert.Zero(t, cf.minted(), "another user's claim minted a key")

	// An anonymous caller never reaches the handler.
	anon := claimKey(t, r, nil)
	assert.Contains(t, []int{http.StatusUnauthorized, http.StatusForbidden}, anon.Code, anon.Body.String())
	assert.Zero(t, cf.minted())
}

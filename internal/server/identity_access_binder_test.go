// file: internal/server/identity_access_binder_test.go
// guid: d3291f8b-8c54-40db-bca2-240dd7e9e0c5

package server

import (
	"errors"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/legacyoauth"
	"github.com/falkcorp/audiobook-organizer/internal/server/legacyauth"
)

// Cloudflare Access is judged once: core's Access extension admits a person at
// stage 12, over the one verifier the server is also given (WithAccessVerifier).
// Books' gin chain admits nobody on an assertion and never asks its store to
// resolve, link or create a user: M3 retired those families. These cells run a
// real Server built WithIdentity; the principal is bound as stage 12 binds it
// (identityServe).

const (
	binderAlfredJWT = "jwt-alfred-from-the-batcave"
	binderForgedJWT = "jwt-forged-by-the-riddler"
	binderEmail     = "alfred@example.test"
)

// errRetiredClaimWrite is the refusal a migrated store answers a write to a
// retired claim with (core/storage/db.go: a retired claim admits Delete and
// refuses Set).
var errRetiredClaimWrite = errors.New("binder test: a write to a retired claim is refused")

// accessBinderStore answers the reads and writes legacyoauth.ResolveUser makes
// (legacyoauth.UserStore) and records each call. By default it answers as a
// migrated store does: a retired claim reads empty and refuses a write. With
// admit set it answers as a store with no retired claim would: alfred's
// verified e-mail names an active books admin and every write succeeds, so
// nothing in the store holds a refusal.
type accessBinderStore struct {
	database.Store
	admit bool
	mu    sync.Mutex
	calls []string
}

// booksAlfred is the books record an admitting store resolves alfred's e-mail to.
func booksAlfred() *database.User {
	return &database.User{ID: "u-books-alfred", Username: "alfred", Email: binderEmail, Status: "active", Roles: []string{"admin"}}
}

func (s *accessBinderStore) record(m string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.calls = append(s.calls, m)
}

func (s *accessBinderStore) seen() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return append([]string(nil), s.calls...)
}

func (s *accessBinderStore) GetOAuthIdentityByProviderSubject(string, string) (*database.OAuthIdentity, error) {
	s.record("GetOAuthIdentityByProviderSubject")
	return nil, nil
}

func (s *accessBinderStore) GetUserByVerifiedEmail(string) (*database.User, error) {
	s.record("GetUserByVerifiedEmail")
	if s.admit {
		return booksAlfred(), nil
	}
	return nil, nil
}

func (s *accessBinderStore) CreateUser(string, string, string, string, []string, string) (*database.User, error) {
	s.record("CreateUser")
	if s.admit {
		return booksAlfred(), nil
	}
	return nil, errRetiredClaimWrite
}

func (s *accessBinderStore) CreateOAuthIdentity(*database.OAuthIdentity) (*database.OAuthIdentity, error) {
	s.record("CreateOAuthIdentity")
	if s.admit {
		return &database.OAuthIdentity{}, nil
	}
	return nil, errRetiredClaimWrite
}

type accessBinderFixture struct {
	srv    *Server
	store  *accessBinderStore
	alfred *database.User
}

// throttleKey is the bucket the Audiobookshelf failure throttle charges r to.
func (fx *accessBinderFixture) throttleKey(r *http.Request) string {
	return fx.srv.visitorThrottleKey()(r)
}

// newAccessBinderFixture is an identity server whose Access verifier accepts
// alfred's assertion, with alfred on books' snapshot allow-list.
func newAccessBinderFixture(t *testing.T) *accessBinderFixture {
	t.Helper()
	return newAccessBinderFixtureWith(t, false)
}

// newAccessBinderFixtureWith is newAccessBinderFixture over a store that admits
// every resolve and write when admit is set.
func newAccessBinderFixtureWith(t *testing.T, admit bool) *accessBinderFixture {
	t.Helper()
	return newAccessBinderFixtureOpts(t, accessBinderOpts{admit: admit, allowed: binderEmail})
}

// accessBinderOpts shapes an access binder fixture: whether the store admits
// (accessBinderStore.admit), books' snapshot allow-list (OAuthAllowedEmails), and
// the assertions the verifier accepts besides alfred's (nil claims: a service
// token).
type accessBinderOpts struct {
	admit   bool
	allowed string
	extra   fakeAccessVerifier
}

func newAccessBinderFixtureOpts(t *testing.T, o accessBinderOpts) *accessBinderFixture {
	t.Helper()
	gin.SetMode(gin.TestMode)
	setTunnelConnectors(t, "")
	v := fakeAccessVerifier{
		binderAlfredJWT: {Provider: legacyoauth.ProviderCFAccess, Subject: "cf|alfred", Email: binderEmail, EmailVerified: true},
	}
	for k, c := range o.extra {
		v[k] = c
	}
	orig := config.AppConfig
	t.Cleanup(func() { config.AppConfig = orig })
	libroot.SetForTest(t, t.TempDir())
	config.AppConfig = config.Config{
		DatabaseType:       "pebble",
		EnableAuth:         true,
		OAuthAllowedEmails: o.allowed,
	}
	pebble, err := database.NewPebbleStoreInMemory(t.TempDir() + "/access-binder.pebble")
	require.NoError(t, err)
	t.Cleanup(func() { pebble.Close() })
	fx := &accessBinderFixture{
		store:  &accessBinderStore{Store: pebble, admit: o.admit},
		alfred: &database.User{ID: "u-alfred", Username: "alfred", Email: binderEmail, Status: "active"},
	}
	id := adoptIdentity(t, []string{"library.view"}, nil, nil, fx.alfred)
	fx.srv = newTestServerWith(t, fx.store, WithIdentity(id), WithAccessVerifier(v))
	return fx
}

func binderRequest(path, assertion string) *http.Request {
	req := httptest.NewRequest(http.MethodGet, path, nil)
	req.RemoteAddr = "127.0.0.1:4100"
	if assertion != "" {
		req.Header.Set(cfaccess.CFAccessHeader, assertion)
	}
	return req
}

// A valid Access assertion for an allow-listed person authenticates through
// core's principal alone: the request is alfred's, and books' store is never
// asked to resolve, link or create anyone.
func TestIdentityAccessBinder_AValidAssertionBindsNoBooksUser(t *testing.T) {
	fx := newAccessBinderFixture(t)
	p, c := adoptPrincipal(legacyauth.MethodExtCFAccess, fx.alfred)
	rec := identityServe(fx.srv.router, binderRequest("/api/v1/auth/me", binderAlfredJWT), p, c)
	require.Equal(t, http.StatusOK, rec.Code, rec.Body.String())
	require.Contains(t, rec.Body.String(), `"u-alfred"`, "the request is the principal's user")
	require.Empty(t, fx.store.seen(), "books' store resolved, linked or created no one (no retired-claim write)")
}

// Without a principal the request is refused whatever assertion it carries, on
// an /api/v1 route and on an ABS route, and no store is consulted either way.
func TestIdentityAccessBinder_NoPrincipalIsStillRefused(t *testing.T) {
	fx := newAccessBinderFixture(t)
	for _, tc := range []struct {
		name      string
		assertion string
	}{
		{name: "no assertion"},
		{name: "an assertion that does not verify", assertion: binderForgedJWT},
		{name: "a valid assertion core admitted no one for", assertion: binderAlfredJWT},
	} {
		rec := identityServe(fx.srv.router, binderRequest("/api/v1/auth/me", tc.assertion), nil, nil)
		require.Equal(t, http.StatusUnauthorized, rec.Code, "/api/v1, %s: %s", tc.name, rec.Body.String())
	}
	require.Empty(t, fx.store.seen(), "books' store resolved, linked or created no one")
	requireABSRefusesAccessOnly(t)
}

// requireABSRefusesAccessOnly pins the ABS surface's answer to an Access-only
// request under core identity: 401 whatever assertion it carries. The surface
// has its own fail-closed resolver (wireABSRoutes). Its server has a plain
// Pebble store, which the surface requires.
func requireABSRefusesAccessOnly(t *testing.T) {
	t.Helper()
	s := identityABSServer(t, WithAccessVerifier(fakeAccessVerifier{
		binderAlfredJWT: {Provider: legacyoauth.ProviderCFAccess, Subject: "cf|alfred", Email: binderEmail, EmailVerified: true},
	}))
	for _, assertion := range []string{"", binderForgedJWT, binderAlfredJWT} {
		rec := identityServe(s.router, binderRequest("/api/me", assertion), nil, nil)
		require.Equal(t, http.StatusUnauthorized, rec.Code, "ABS /api/me, assertion %q: %s", assertion, rec.Body.String())
	}
}

// The refusal of an Access-only request (a valid, allow-listed assertion and no
// core principal) is an explicit check, not the storage claim: over a store
// that would resolve alfred to an active books admin and admit every write,
// /api/v1, /api/v3 and the ABS surface still answer 401, and books' store is
// never asked to resolve, link or create anyone. The check holding it is the
// bridge's principal requirement (requireAuth).
func TestIdentityAccessBinder_AccessOnlyIsRefusedByCheckNotByStorage(t *testing.T) {
	fx := newAccessBinderFixtureWith(t, true)
	for _, path := range []string{"/api/v1/auth/me", "/api/v3/ops/defs"} {
		rec := identityServe(fx.srv.router, binderRequest(path, binderAlfredJWT), nil, nil)
		require.Equal(t, http.StatusUnauthorized, rec.Code, "%s: an Access-only request with no core principal: %s", path, rec.Body.String())
	}
	require.Empty(t, fx.store.seen(), "books' store resolved, linked or created no one, though it would have admitted it")
	requireABSRefusesAccessOnly(t)
}

const (
	accessVisitor = "192.0.2.77"
	accessPeer    = "127.0.0.1"
	// accessServiceTokenJWT is a valid Access service-token assertion: it
	// verifies and names no person.
	accessServiceTokenJWT = "jwt-service-token-for-the-batsignal-relay"
	accessRobinJWT        = "jwt-robin-from-the-belfry"
	accessRobinEmail      = "robin@example.test"
)

// visitorRequest is a request from this host (a cloudflared on the same
// machine), naming accessVisitor in CF-Connecting-IP under assertion.
func visitorRequest(assertion string) *http.Request {
	req := binderRequest("/api/v1/auth/me", assertion)
	req.Header.Set("CF-Connecting-IP", accessVisitor)
	return req
}

// The verifier that admits at stage 12 is the one that decides whose word
// CF-Connecting-IP is: an assertion it accepts keys a request from this host on
// the visitor, one it rejects keys it on the peer, the stricter bucket.
func TestIdentityAccess_OnlyAVerifiedAssertionNamesTheVisitor(t *testing.T) {
	fx := newAccessBinderFixtureOpts(t, accessBinderOpts{allowed: binderEmail, extra: fakeAccessVerifier{accessServiceTokenJWT: nil}})
	for _, tc := range []struct{ name, assertion, want string }{
		{"a person's assertion", binderAlfredJWT, accessVisitor},
		{"a service token proves the request passed Access", accessServiceTokenJWT, accessVisitor},
		{"an assertion that does not verify", binderForgedJWT, accessPeer},
		{"no assertion", "", accessPeer},
	} {
		require.Equal(t, tc.want, fx.throttleKey(visitorRequest(tc.assertion)), tc.name)
	}
	rec := identityServe(fx.srv.router, visitorRequest(accessServiceTokenJWT), nil, nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code, "a service token admits no one: %s", rec.Body.String())
	require.Empty(t, fx.store.seen())
}

// An API key with a valid assertion riding along is the key's request: the
// assertion names no visitor, for core's own keys (mck_) as for the imported
// ones (abk_), in the bearer and in the session cookie. The control in the test
// above, the same request without a key, is keyed on the visitor.
func TestIdentityAccess_AnAPIKeyNeverBorrowsTheAssertion(t *testing.T) {
	fx := newAccessBinderFixture(t)
	for _, key := range []string{"abk_gcpd-rooftop-relay-key", "mck_gcpd-rooftop-relay-key"} {
		bearer := visitorRequest(binderAlfredJWT)
		bearer.Header.Set("Authorization", "Bearer "+key)
		require.Equal(t, accessPeer, fx.throttleKey(bearer), "%.4s bearer", key)

		cookie := visitorRequest(binderAlfredJWT)
		cookie.AddCookie(&http.Cookie{Name: "__Host-session_id", Value: key})
		require.Equal(t, accessPeer, fx.throttleKey(cookie), "%.4s cookie", key)
	}
	session := visitorRequest(binderAlfredJWT)
	session.Header.Set("Authorization", "Bearer mcs_an-ordinary-session")
	require.Equal(t, accessVisitor, fx.throttleKey(session), "control: a session is not a key")
}

// An address only on books' snapshot allow-list (OAuthAllowedEmails), for which
// core bound no principal, gets no admission, over a store that would admit
// anyone.
func TestIdentityAccess_BooksListOnlyAdmitsNoOne(t *testing.T) {
	fx := newAccessBinderFixtureOpts(t, accessBinderOpts{
		admit:   true,
		allowed: accessRobinEmail,
		extra: fakeAccessVerifier{
			accessRobinJWT: {Provider: legacyoauth.ProviderCFAccess, Subject: "cf|robin", Email: accessRobinEmail, EmailVerified: true},
		},
	})
	rec := identityServe(fx.srv.router, visitorRequest(accessRobinJWT), nil, nil)
	require.Equal(t, http.StatusUnauthorized, rec.Code, "books' list alone admits no one: %s", rec.Body.String())
	require.Empty(t, fx.store.seen(), "books' store resolved, linked or created no one")
}

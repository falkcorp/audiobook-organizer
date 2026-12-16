// file: internal/server/cf_recovery_test.go
// guid: b2d8f4a6-1c73-4e95-9a0b-6f3e7d2c8a15

package server

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"testing/fstest"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/legacyoauth"
	"github.com/falkcorp/mediacore/ui"
)

func TestIsCFRecoverySPAPath(t *testing.T) {
	tests := []struct {
		path string
		want bool
	}{
		{"/", true},
		{"/library", true},
		{"/library/123", true},
		{"/settings/users", true},
		{"/authors", true}, // must not be captured by "/auth/"
		{"/api/v1/auth/me", false},
		{"/api", false},
		{"/auth/openid", false},
		{"/auth/openid/browser", false},
		{"/auth/openid/callback", false},
		{"/auth/temp-login", false},
		{"/socket.io/", false},
		{"/ping", false},
		{"/status", false},
		{"/login", true}, // ABS owns POST /login only; GET is the SPA login page a locked-out browser reloads
		{"/logout", false},
		{"/public/session/x/track/1", false},
		{"/abs/x", false},
		{"/audiobookshelf/x", false},
		{"/health", false},
		{"/metrics", false},
		{"/cdn-cgi/access/logout", false},
		{"/assets/index-abc123.js", false},
		{"/favicon.ico", false},
		{"/sw.js", false},
		{"", false},
	}
	for _, tc := range tests {
		if got := isCFRecoverySPAPath(tc.path); got != tc.want {
			t.Errorf("isCFRecoverySPAPath(%q) = %v, want %v", tc.path, got, tc.want)
		}
	}
}

type recoveryTestVerifier struct{}

func (recoveryTestVerifier) Verify(_ context.Context, raw string) (*legacyoauth.IdentityClaims, error) {
	switch raw {
	case "svc":
		return nil, &cfaccess.NonIdentityAssertionError{CommonName: "abcdef0123456789.access"}
	case "person":
		return &legacyoauth.IdentityClaims{Provider: legacyoauth.ProviderCFAccess, Subject: "p", Email: "o@example.com", EmailVerified: true}, nil
	}
	return nil, errors.New("invalid")
}

// uiBundle is a shell bundle fixture as the mediacore vite preset writes it.
func uiBundle(t *testing.T) ui.Bundle {
	t.Helper()
	b, err := ui.FromFS(fstest.MapFS{
		"web/dist/index.html": {Data: []byte("<!doctype html><html><head><meta charset=\"utf-8\">" +
			`<meta name="mediacore-build" content="a1b2c3d-1767225600">` +
			`<meta name="mediacore-app" content="abo">` +
			`<meta name="mediacore-theme" content="app-theme-mode dark">` +
			"</head><body><div id=\"root\"></div></body></html>")},
		"web/dist/assets/index-abc.js": {Data: []byte("boot()")},
	}, "web/dist")
	require.NoError(t, err)
	return b
}

func setAccessTeam(t *testing.T, team string) {
	t.Helper()
	prev := config.CFAccessTeam()
	config.Mutate(func(c *config.Config) { c.CFAccessTeamDomain = team })
	t.Cleanup(func() { config.Mutate(func(c *config.Config) { c.CFAccessTeamDomain = prev }) })
}

func cspDirective(policy, name string) string {
	for d := range strings.SplitSeq(policy, ";") {
		d = strings.TrimSpace(d)
		if d == name || strings.HasPrefix(d, name+" ") {
			return d
		}
	}
	return ""
}

// I7 (F9-03): since the shell flip the recovery is the kernel ui.Handler's
// PageMiddleware (books passes UIPageMiddleware in app.Options.UIOptions), so
// it runs on page loads only: a service-token navigation to a page bounces,
// while a static asset, an API path and a probe never reach it, and it is a
// pass-through until the routes setup stored the recovery.
func TestCFRecovery_RunsOnUIPageLoadsOnly(t *testing.T) {
	s := &Server{}
	nonSPA := func(r *http.Request) bool { return isNonSPAPath(r.URL.Path) }
	h := ui.Handler(uiBundle(t), ui.Options{
		AppOptions: ui.AppOptions{PageMiddleware: s.UIPageMiddleware, ConnectSrcFrom: UIConnectSrc},
		NonSPA:     nonSPA,
	})
	do := func(path, assertion string) *httptest.ResponseRecorder {
		req := httptest.NewRequest(http.MethodGet, path, nil)
		req.Header.Set("Sec-Fetch-Mode", "navigate")
		req.Header.Set("Sec-Fetch-Dest", "document")
		req.Header.Set(cfaccess.CFAccessHeader, assertion)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, req)
		return w
	}
	bounced := func(w *httptest.ResponseRecorder) bool {
		return strings.Contains(w.Body.String(), `http-equiv="refresh"`) && strings.Contains(w.Body.String(), "cfreset=1")
	}

	if w := do("/books/library", "svc"); bounced(w) || w.Code != http.StatusOK {
		t.Fatalf("before setup the middleware must pass through, got %d %q", w.Code, w.Body.String())
	}
	mw := newCFRecoveryMiddleware(recoveryTestVerifier{})
	s.cfRecovery.Store(&mw)

	if w := do("/books/library", "svc"); !bounced(w) {
		t.Fatalf("a page navigation with a service token must bounce, got %d %q", w.Code, w.Body.String())
	}
	if w := do("/", "svc"); !bounced(w) {
		t.Fatalf("the dashboard navigation must bounce, got %d %q", w.Code, w.Body.String())
	}
	if w := do("/books/library", "person"); bounced(w) || !strings.Contains(w.Body.String(), `<div id="root">`) {
		t.Fatalf("a person navigation must get the page, got %d %q", w.Code, w.Body.String())
	}
	for _, p := range []string{"/assets/index-abc.js", "/api/v1/nope", "/ping/", "/health/"} {
		if w := do(p, "svc"); bounced(w) {
			t.Fatalf("%s must never be bounced, got %q", p, w.Body.String())
		}
	}
}

// I7 (F9-03): the configured Access team host, and only it, is in the UI
// page's connect-src, read on every page load; a malformed team adds nothing.
func TestUIConnectSrc_NamesOnlyTheConfiguredAccessTeam(t *testing.T) {
	h := ui.Handler(uiBundle(t), ui.Options{AppOptions: ui.AppOptions{ConnectSrcFrom: UIConnectSrc}})
	connect := func() string {
		w := httptest.NewRecorder()
		h.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/", nil))
		return cspDirective(w.Header().Get("Content-Security-Policy"), "connect-src")
	}
	setAccessTeam(t, "team-x.cloudflareaccess.com")
	require.Equal(t, "connect-src 'self' https://team-x.cloudflareaccess.com", connect())
	setAccessTeam(t, "  HTTPS://Other-Team.example.test/ ")
	require.Equal(t, "connect-src 'self' https://other-team.example.test", connect(), "a change takes effect on the next page load")
	for _, bad := range []string{
		"*.cloudflareaccess.com", "team.example.test; script-src *", "team.example.test other.test",
		"https://team.example.test/path", "team", "-bad.example.test", "team..example.test",
		"team.example.test:8443", "evil.test\r\nX-Injected: 1", "",
	} {
		setAccessTeam(t, bad)
		require.Equal(t, "connect-src 'self'", connect(), "%q", bad)
	}
}

// file: internal/server/shell_root_test.go
// guid: f9881963-e192-47e7-b4b4-9ac5a8826322

package server

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/ui"
)

// Since the F9-03 shell flip the kernel's ui.Handler owns "/" (kernel.go
// mountUI): books' gin mount serves no page, and every page path, the
// SPA-shared GET /login and the static assets reach the shell. The helpers
// here register the same "/" owner on a test router that stands in for the
// kernel's, so the router answers a page path as production does.

// shellBuildID is uiBundle's mediacore-build meta: stage 5's X-App-Build on
// every answer while the fixture shell owns "/" (SPAOptions.BuildID).
const shellBuildID = "a1b2c3d-1767225600"

// shellAppOptions are books' contributions to the kernel's ui.Handler
// (internal/books/ui.go uiOptions) that live in this package: the Cloudflare
// service-token recovery on page loads and the Access team's connect-src.
// Books' ABS web-client redirects sit in front of them there and are tested
// in internal/books.
func shellAppOptions(srv *Server) ui.AppOptions {
	o := ui.AppOptions{ConnectSrcFrom: UIConnectSrc}
	if srv != nil {
		o.PageMiddleware = srv.UIPageMiddleware
	}
	return o
}

// fixtureShell is ui.Handler over the uiBundle fixture with app's options and
// the router's NonSPA predicate, as mountUI builds it. nonSPA is read per
// request, so the caller may bind it after Build, as handlerPhase does.
func fixtureShell(t *testing.T, app ui.AppOptions, nonSPA *func(*http.Request) bool) http.Handler {
	t.Helper()
	return ui.Handler(uiBundle(t), ui.Options{AppOptions: app, NonSPA: func(r *http.Request) bool { return (*nonSPA)(r) }})
}

// mountShellRoot registers h as the "/" owner of r with what mountUI passes
// besides the handler: HEAD's Basic-gate asset exemption and the bundle's
// build ID. Call it before r.Build.
func mountShellRoot(t *testing.T, r *httpapi.Router, h http.Handler) {
	t.Helper()
	require.NoError(t, r.SPA(h, httpapi.SPAOptions{BasicExemptAssets: ui.BasicExemptAssets, BuildID: shellBuildID}))
}

// mountFixtureShell is mountShellRoot with fixtureShell. The returned bind
// hands the shell the router's NonSPA predicate; call it right after Build.
func mountFixtureShell(t *testing.T, r *httpapi.Router, app ui.AppOptions) (bind func()) {
	t.Helper()
	nonSPA := func(*http.Request) bool { return false }
	mountShellRoot(t, r, fixtureShell(t, app, &nonSPA))
	return func() { nonSPA = r.NonSPA() }
}

// headPageFallback is HEAD's gin engine with its NoRoute page fallback
// restored as the shell: HEAD's static_embed.go served the SPA for a GET or
// HEAD that gin routed nowhere and that was not a server-side path
// (spaWillNotServe), and gin has no GET or HEAD route outside the server-side
// segments (LegacyTopSegments; /login has only POST). So the requests it
// sends to page are exactly the ones HEAD answered with the SPA, and a parity
// test compares the perimeter around the same page answer on both stacks.
// HEAD's Basic gate was a gin middleware that ran ahead of NoRoute too, so a
// request withHeadBasicGate marked meets the frozen gate here first, with no
// route exemption (no route matched).
func headPageFallback(engine, page http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if (r.Method == http.MethodGet || r.Method == http.MethodHead) && !isNonSPAPath(r.URL.Path) {
			if r.Context().Value(headGateKey{}) != nil && headBasicGateRefuses(r, func() bool { return false }) {
				w.Header().Set("WWW-Authenticate", headBasicChallenge)
				w.WriteHeader(http.StatusUnauthorized)
				return
			}
			page.ServeHTTP(w, r)
			return
		}
		engine.ServeHTTP(w, r)
	})
}

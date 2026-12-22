// file: internal/server/cf_recovery.go
// guid: 7a4c2e91-5b3d-4f08-a6e2-1d9c0b8f3e57

package server

import (
	"net/http"
	"path"
	"regexp"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/config"

	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
)

// cfRecoveryExcludedPrefixes are path prefixes the web-UI service-token recovery
// must NEVER act on, on top of everything isNonSPAPath keeps off the web UI
// (/api, /auth/, /socket.io/). Since the F9 shell flip the recovery runs as
// ui.Handler's PageMiddleware, on index.html responses only, so these paths
// mostly never reach it; the list stays as a second fence. Two groups:
//
//   - the Audiobookshelf-compatible surface and its machine clients (/ping,
//     /status, /logout, /public/, /abs/, /audiobookshelf/): AudioBooth, Absorb
//     and ShelfPlayer carry service tokens there on purpose, and /auth/openid
//     and /auth/openid/callback are covered by /auth/;
//   - operational endpoints and Cloudflare's own paths (/health, /metrics,
//     /cdn-cgi/).
//
// /auth/openid/browser (SSO hop 2) is in /auth/ and has its own recovery in
// handlers/abs/openid.go.
//
// /login is deliberately NOT excluded, although the ABS surface owns it: ABS
// registers only POST /login, so a GET navigation to /login is unmatched and is
// the SPA's login page. That page is exactly where a locked-out browser sits
// (the SPA sends every unauthenticated visit there), and a reload of it must be
// recoverable. POST /login is the ABS route on the gin mount and never reaches
// the UI handler this runs on.
var cfRecoveryExcludedPrefixes = []string{
	"/ping", "/status", "/logout", "/public/", "/abs/", "/audiobookshelf/",
	"/health", "/metrics", "/cdn-cgi/",
}

// isCFRecoverySPAPath reports whether p is a web-UI PAGE route: not a
// server-side path, not on the ABS surface, and not a static asset.
func isCFRecoverySPAPath(p string) bool {
	if p == "" || isNonSPAPath(p) {
		return false
	}
	for _, prefix := range cfRecoveryExcludedPrefixes {
		if strings.HasPrefix(p, prefix) || p == strings.TrimSuffix(prefix, "/") {
			return false
		}
	}
	// Static assets: anything under /assets/, or whose last segment has a file
	// extension (favicon.ico, manifest.webmanifest, sw.js, ...). SPA routes in
	// this app have none.
	if strings.HasPrefix(p, "/assets/") || path.Ext(p) != "" {
		return false
	}
	return true
}

// newCFRecoveryMiddleware is the web-UI service-token browser recovery on v, the
// verifier core's Access extension uses. See middleware/cfbounce.go for the failure
// it recovers and the rules for what it may touch.
func newCFRecoveryMiddleware(v cfaccess.CFAssertionVerifier) func(http.Handler) http.Handler {
	return cfaccess.CFServiceTokenRecovery(cfaccess.NewCFServiceTokenBouncer(v, servermiddleware.KeyPresented), isCFRecoverySPAPath)
}

// UIPageMiddleware is books' ui.AppOptions.PageMiddleware: the kernel's
// ui.Handler runs it on every index.html response (a page load). It applies
// the Cloudflare service-token recovery the routes setup built, read per
// request, so it is a pass-through before setup and without Cloudflare Access.
func (s *Server) UIPageMiddleware(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if p := s.cfRecovery.Load(); p != nil && *p != nil {
			(*p)(next).ServeHTTP(w, r)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// UIConnectSrc is books' ui.AppOptions.ConnectSrcFrom: the configured
// Cloudflare Access team host, so an expired Access session's redirect of an
// /api fetch to the team login is visible to apiFetch instead of being
// blocked by connect-src (assertNotAuthRedirect). Read from config on every
// page load, so a changed team takes effect with no restart; nil when unset
// or not a plain hostname. Only this deployment's team is named, never a
// wildcard over cloudflareaccess.com.
func UIConnectSrc() []string {
	if h := cspAccessTeam(config.CFAccessTeam()); h != "" {
		return []string{h}
	}
	return nil
}

// accessTeamHostRE is what a team domain must look like to go into the policy:
// a bare DNS name. Anything else (a scheme, a path, a space, a semicolon, a
// wildcard) is dropped, so a malformed setting can neither widen nor corrupt
// the header.
var accessTeamHostRE = regexp.MustCompile(`^[a-z0-9]([a-z0-9-]*[a-z0-9])?(\.[a-z0-9]([a-z0-9-]*[a-z0-9])?)+$`)

// cspAccessTeam returns the configured Access team host: trimmed, lowercased,
// with a leading https:// and trailing slash tolerated, "" when unset or not a
// plain hostname.
func cspAccessTeam(raw string) string {
	h := strings.ToLower(strings.TrimSpace(raw))
	h = strings.TrimPrefix(h, "https://")
	h = strings.TrimSuffix(h, "/")
	if !accessTeamHostRE.MatchString(h) {
		return ""
	}
	return h
}

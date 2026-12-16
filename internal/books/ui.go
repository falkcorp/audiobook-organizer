// file: internal/books/ui.go
// guid: 213e1a66-34b2-4ee6-89ba-5023cc9e0698

package books

import (
	"net/http"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/server"
	"github.com/falkcorp/mediacore/ui"
)

// absRedirects are Audiobookshelf web-client URLs that users reach from ABS
// apps and docs, mapped to the equivalent shell page. Only paths with an
// obvious equivalent belong here; anything else is the shell's NotFound.
// /config/users is deliberately absent: the Security tab is not a user
// manager. The /audiobookshelf rows are ABS behind its router base
// (ROUTER_BASE_PATH=/audiobookshelf), which its docs and bookmarks commonly
// use. They were client routes before the F9 shell flip (web
// utils/absRedirects.ts); the shell has no place for an app's top-level
// redirect, so the UI handler's page middleware answers them. ABO's own
// former page paths are redirected too (ui_redirects.go).
var absRedirects = map[string]string{
	"/config":                         "/settings",
	"/config/api-keys":                "/settings/books.api-keys",
	"/audiobookshelf":                 "/",
	"/audiobookshelf/config":          "/settings",
	"/audiobookshelf/config/api-keys": "/settings/books.api-keys",
}

// absRedirectTarget returns the page an ABS web-client path redirects to; a
// trailing slash and letter case are ignored. ok is false for any other path.
func absRedirectTarget(p string) (string, bool) {
	p = strings.ToLower(p)
	if len(p) > 1 {
		p = strings.TrimRight(p, "/")
	}
	to, ok := absRedirects[p]
	return to, ok
}

// uiOptions are books' contributions to the kernel's ui.Handler (07 §7.6.3):
//
//   - PageMiddleware, on index.html responses (page loads) only: the ABS
//     web-client redirects and the former page addresses, then the Cloudflare service-token recovery
//     (server.UIPageMiddleware). The server is built in Register, after
//     Options returns, so the middleware reads m.srv per request and passes
//     through until it is set (FE4-5);
//   - ConnectSrcFrom: the configured Cloudflare Access team host
//     (server.UIConnectSrc), read on every page load.
func (m *booksModule) uiOptions() ui.AppOptions {
	return ui.AppOptions{
		PageMiddleware: func(next http.Handler) http.Handler {
			return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				if r.Method == http.MethodGet || r.Method == http.MethodHead {
					if to, ok := absRedirectTarget(r.URL.Path); ok {
						http.Redirect(w, r, to, http.StatusFound)
						return
					}
					if to, ok := formerPageTarget(r.URL.Path, r.URL.RawQuery); ok {
						http.Redirect(w, r, to, http.StatusFound)
						return
					}
				}
				if srv := m.srv.Load(); srv != nil {
					srv.UIPageMiddleware(next).ServeHTTP(w, r)
					return
				}
				next.ServeHTTP(w, r)
			})
		},
		ConnectSrcFrom: server.UIConnectSrc,
	}
}

// file: internal/cfaccess/bounce.go
// guid: 3b7e1d52-9c04-4a68-b1f3-5d2a8e60c9b7

package cfaccess

import (
	"errors"
	"html"
	"io"
	"net/http"
	"net/url"
	"strings"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	logging "github.com/falkcorp/mediacore/log"
)

// Service-token browser recovery.
//
// # The failure this exists for
//
// The Cloudflare organization runs with strict_service_token_auth=false, so a
// request admitted on a service token is handed a CF_Authorization app-session
// cookie. AudioBooth's SSO opens an ASWebAuthenticationSession, which SHARES
// Safari's cookie jar and carries the app's service-token headers on its first
// load. The result: Safari's CF_Authorization cookie for the host is overwritten
// by a service-token session, which names no person. From then on every Safari
// load is admitted by Access on that cookie, the web UI sees an assertion with no
// email (so /api/v1/auth/me is 401 and the user is shown the login page), and the
// SSO browser hop cannot ever see a person.
//
// # The recovery
//
// A top-level browser NAVIGATION that arrives with a service-token assertion is
// answered with a tiny static page that (1) expires the CF_Authorization cookie
// when that cookie is itself the service-token session, and (2) meta-refreshes to
// the same URL plus a one-shot marker. The refresh is a fresh navigation WITHOUT
// the custom service-token headers, so Cloudflare sends it through its identity
// login (whichever IdPs Access is configured with) and back with a person cookie.
//
// # What must never happen
//
// Only a navigation (GET, Sec-Fetch-Mode: navigate, Sec-Fetch-Dest: document) with
// no API key is ever bounced. AudioBooth's URLSession, AppleCoreMedia streaming,
// the Watch app and the SPA's own fetch/XHR carry service tokens legitimately and
// must be left strictly alone. A service token is never mapped to a user.

const (
	// CFAuthorizationCookie is the name Cloudflare Access gives its app-session
	// cookie. It is host-only, which is why the expiry below sets no Domain.
	CFAuthorizationCookie = "CF_Authorization"

	// CFResetParam is the one-shot loop-guard marker added to the bounced URL.
	CFResetParam = "cfreset"

	// cfRecoveryCSP matches the SSO browser hop (openid.go oidcBrowserHeaders):
	// no script, no network, inline style only. A meta refresh is not governed by
	// CSP, so the bounce works under it.
	cfRecoveryCSP = "default-src 'none'; style-src 'unsafe-inline'; base-uri 'none'; frame-ancestors 'none'"

	// cfExpireCookie deletes CF_Authorization. Deliberately no Domain attribute.
	cfExpireCookie = CFAuthorizationCookie + "=; Path=/; Max-Age=0; Expires=Thu, 01 Jan 1970 00:00:00 GMT; Secure; HttpOnly"

	cfRecoveryPageStyle = "body{font:16px system-ui,sans-serif;margin:3rem 1.5rem;text-align:center}"
)

var cfBounceLog = logger.New("cfaccess")

// CFNavKind classifies a request for service-token browser recovery.
type CFNavKind int

const (
	// CFNavSkip: not a candidate -- not a browser navigation, carries an API key,
	// has no assertion header, or the assertion did not verify. Leave it alone.
	CFNavSkip CFNavKind = iota
	// CFNavServiceToken: a browser navigation whose assertion verifies but names no
	// person.
	CFNavServiceToken
	// CFNavPerson: a browser navigation whose assertion verifies and names a person.
	CFNavPerson
)

// CFNavInspection is the result of CFServiceTokenBouncer.Inspect.
type CFNavInspection struct {
	Kind CFNavKind
	// CommonName is the service token's common_name (a credential id, never an
	// identity). Only set for CFNavServiceToken. Log CFLogName(CommonName), not it.
	CommonName string
	// CookiePoisoned: the CF_Authorization COOKIE value itself verifies as a
	// non-identity (service-token) session. Only set for CFNavServiceToken.
	CookiePoisoned bool
	// CookieIsPerson: the CF_Authorization cookie verifies as a PERSON. Only set
	// for CFNavServiceToken. Such a cookie is never deleted.
	CookieIsPerson bool
	// SecFetchMode and SecFetchDest are the request's Sec-Fetch-Mode/-Dest values
	// ("" when absent), sanitized for logging. Set whenever Kind is not CFNavSkip,
	// and on a SkippedNoSecFetch skip.
	SecFetchMode, SecFetchDest string
	// SkippedNoSecFetch: a navigation-LOOKING request (GET, Accept text/html) that
	// carries a service-token assertion was passed through only because it has no
	// Sec-Fetch headers. Only ever set by Inspect, never InspectBrowserHop.
	SkippedNoSecFetch bool
}

// CFServiceTokenBouncer holds the verifier the recovery decisions run on. A nil
// bouncer never matches anything.
type CFServiceTokenBouncer struct {
	verifier     CFAssertionVerifier
	keyPresented func(*http.Request) bool
}

// NewCFServiceTokenBouncer returns a bouncer on v, or nil when v or
// keyPresented is nil: a bouncer that cannot tell a key-bearing request from
// a browser one could bounce an API client, so it bounces nothing. keyPresented
// is Hooks.KeyPresented: a request carrying an API key is authenticated by the
// key and never bounced.
func NewCFServiceTokenBouncer(v CFAssertionVerifier, keyPresented func(*http.Request) bool) *CFServiceTokenBouncer {
	if v == nil || keyPresented == nil {
		return nil
	}
	return &CFServiceTokenBouncer{verifier: v, keyPresented: keyPresented}
}

// IsBrowserNavigation reports a top-level document navigation: GET with
// Sec-Fetch-Mode: navigate and Sec-Fetch-Dest: document. A request without
// Sec-Fetch headers (curl, URLSession, AVPlayer, old clients) is NOT one, and
// neither is anything identifying itself as AppleCoreMedia.
func IsBrowserNavigation(r *http.Request) bool {
	if r == nil || r.Method != http.MethodGet {
		return false
	}
	if strings.Contains(r.UserAgent(), "AppleCoreMedia") {
		return false
	}
	return strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Mode")), "navigate") &&
		strings.EqualFold(strings.TrimSpace(r.Header.Get("Sec-Fetch-Dest")), "document")
}

// Inspect classifies the request for the WEB UI, which shares paths with fetch
// and XHR and therefore requires browser-navigation Sec-Fetch headers. It never
// mutates the request or response.
func (b *CFServiceTokenBouncer) Inspect(r *http.Request) CFNavInspection {
	return b.inspect(r, true)
}

// InspectBrowserHop classifies a request to a route only ever opened by a browser
// (SSO hop 2, the ASWebAuthenticationSession sheet). Sec-Fetch headers are NOT
// required there: demanding them adds no safety on a browser-only route and would
// deny the first load if the sheet did not send them. The method (GET), API-key
// and AppleCoreMedia exclusions still apply, and a service-token assertion is
// still required.
func (b *CFServiceTokenBouncer) InspectBrowserHop(c *gin.Context) CFNavInspection {
	if c == nil {
		return CFNavInspection{}
	}
	return b.inspect(c.Request, false)
}

func (b *CFServiceTokenBouncer) inspect(r *http.Request, requireNav bool) CFNavInspection {
	if b == nil || b.verifier == nil || r == nil {
		return CFNavInspection{}
	}
	mode := cfSecFetchLogValue(r.Header.Get("Sec-Fetch-Mode"))
	dest := cfSecFetchLogValue(r.Header.Get("Sec-Fetch-Dest"))
	// As for every Access check: a key authenticates the request, an
	// assertion riding along with it is not considered.
	if r.Method != http.MethodGet || strings.Contains(r.UserAgent(), "AppleCoreMedia") || b.keyPresented(r) {
		return CFNavInspection{}
	}
	nav := IsBrowserNavigation(r)
	if requireNav && !nav {
		// Not bounced. If it merely LOOKS like a page load (Accept: text/html, no
		// Sec-Fetch headers at all) say so, so a device test can tell whether a
		// client that needed recovery was passed over for want of the headers.
		if mode == "" && dest == "" && strings.Contains(strings.ToLower(r.Header.Get("Accept")), "text/html") {
			if raw := strings.TrimSpace(r.Header.Get(CFAccessHeader)); raw != "" {
				if _, err := b.verifier.Verify(r.Context(), raw); errors.Is(err, ErrNonIdentityAssertion) {
					return CFNavInspection{SkippedNoSecFetch: true, CommonName: strings.TrimSpace(CFAssertionCommonName(err))}
				}
			}
		}
		return CFNavInspection{}
	}
	raw := strings.TrimSpace(r.Header.Get(CFAccessHeader))
	if raw == "" {
		return CFNavInspection{}
	}
	ctx := r.Context()
	_, err := b.verifier.Verify(ctx, raw)
	switch {
	case err == nil:
		return CFNavInspection{Kind: CFNavPerson, SecFetchMode: mode, SecFetchDest: dest}
	case !errors.Is(err, ErrNonIdentityAssertion):
		return CFNavInspection{} // forged / expired / wrong aud: not ours to recover
	}
	out := CFNavInspection{
		Kind: CFNavServiceToken, CommonName: strings.TrimSpace(CFAssertionCommonName(err)),
		SecFetchMode: mode, SecFetchDest: dest,
	}
	if ck, cerr := r.Cookie(CFAuthorizationCookie); cerr == nil && strings.TrimSpace(ck.Value) != "" {
		_, verr := b.verifier.Verify(ctx, strings.TrimSpace(ck.Value))
		out.CookiePoisoned = errors.Is(verr, ErrNonIdentityAssertion)
		out.CookieIsPerson = verr == nil
	}
	return out
}

// cfSecFetchMaxLen caps a logged Sec-Fetch value: real values are short keywords
// ("navigate", "document"), and the header is client-controlled.
const cfSecFetchMaxLen = 32

func cfSecFetchLogValue(v string) string {
	v = logger.SanitizeLogValue(strings.TrimSpace(v))
	if len(v) > cfSecFetchMaxLen {
		v = v[:cfSecFetchMaxLen]
	}
	return v
}

// CFLogHeader renders a possibly-empty header value for a log line.
func CFLogHeader(v string) string {
	if v == "" {
		return "-"
	}
	return v
}

// CFLogName is the form of a service token's common_name that is safe to log:
// a short prefix, never the whole credential id.
func CFLogName(commonName string) string {
	const n = 8
	commonName = logger.SanitizeLogValue(commonName)
	if len(commonName) > n {
		return commonName[:n] + "..."
	}
	return commonName
}

// CFRecoveryURL builds the same-origin relative URL for path/query of u with the
// loop-guard marker added (marker true) or removed (false). The query is edited
// as raw text -- the marker is appended, or only its own pair dropped -- so every
// other parameter keeps its original order and encoding. ok is false when u's
// path cannot be safely emitted as a relative URL (a leading "//" would be read
// as a scheme-relative URL to another host).
func CFRecoveryURL(u *url.URL, marker bool) (string, bool) {
	if u == nil {
		return "", false
	}
	p := u.EscapedPath()
	if p == "" {
		p = "/"
	}
	if !strings.HasPrefix(p, "/") || strings.HasPrefix(p, "//") || strings.HasPrefix(p, "/\\") || strings.ContainsAny(p, "\\\r\n") {
		return "", false
	}
	kept := make([]string, 0, 4)
	if u.RawQuery != "" {
		for pair := range strings.SplitSeq(u.RawQuery, "&") {
			key, _, _ := strings.Cut(pair, "=")
			if k, err := url.QueryUnescape(key); err == nil && k == CFResetParam {
				continue
			}
			if pair != "" {
				kept = append(kept, pair)
			}
		}
	}
	if marker {
		kept = append(kept, CFResetParam+"=1")
	}
	if len(kept) > 0 {
		p += "?" + strings.Join(kept, "&")
	}
	return p, true
}

func setCFRecoveryHeaders(h http.Header) {
	h.Set("Cache-Control", "no-store")
	h.Set("Pragma", "no-cache")
	h.Set("Referrer-Policy", "same-origin")
	h.Set("X-Frame-Options", "DENY")
	h.Set("X-Content-Type-Options", "nosniff")
	h.Set("Content-Security-Policy", cfRecoveryCSP)
}

// writeCFPage writes a recovery page: the recovery headers, then body.
func writeCFPage(w http.ResponseWriter, status int, body string) {
	h := w.Header()
	setCFRecoveryHeaders(h)
	h.Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = io.WriteString(w, body)
}

// WriteCFBouncePage answers a service-token browser navigation with the static
// bounce page: 200, no-store, a zero-delay meta refresh to target and a visible
// Continue link. No script. When expireCookie is set it also deletes the
// CF_Authorization cookie. target is escaped into the page; callers pass only
// same-origin URLs they built themselves.
func WriteCFBouncePage(c *gin.Context, target string, expireCookie bool) {
	writeCFBouncePage(c.Writer, target, expireCookie)
	c.Abort()
}

func writeCFBouncePage(w http.ResponseWriter, target string, expireCookie bool) {
	if expireCookie {
		w.Header().Add("Set-Cookie", cfExpireCookie)
	}
	esc := html.EscapeString(target)
	body := `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<meta http-equiv="refresh" content="0;url=` + esc + `"><title>Signing in</title><style>` + cfRecoveryPageStyle + `</style></head>
<body><p>Signing you in&hellip;</p><p><a href="` + esc + `">Continue</a></p></body></html>
`
	writeCFPage(w, http.StatusOK, body)
}

// cfLogoutPath is Cloudflare Access's logout path on the host the browser is
// already on. It is relative on purpose: no dependence on the Host header.
const cfLogoutPath = "/cdn-cgi/access/logout"

// WriteCFLoopErrorPage is the terminal answer when a navigation that already went
// through the one-shot bounce STILL arrives as a service token: no redirect, just
// instructions with a host-relative logout link. 403 and no-store.
func writeCFLoopErrorPage(w http.ResponseWriter) {
	esc := html.EscapeString(cfLogoutPath)
	body := `<!doctype html>
<html lang="en"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">` +
		`<title>Sign-in needs a reset</title><style>` + cfRecoveryPageStyle + `</style></head>
<body><p>Cloudflare signed this browser in with a device token instead of your account.</p>` +
		`<p>Open <a href="` + esc + `">` + esc + `</a>, then reload.</p></body></html>
`
	writeCFPage(w, http.StatusForbidden, body)
}

// cfLogPath is the request path as it may be logged here: invite-token segments
// redacted (a page navigation to /invite/<token> is an eligible recovery path, so
// a person with a Cloudflare session opening an invite link reaches these lines)
// and control characters escaped.
func cfLogPath(r *http.Request) string {
	return logger.SanitizeLogValue(logging.RedactInvitePath(r.URL.Path))
}

// CFServiceTokenRecovery is the web-UI middleware: wrap the handler that
// serves page navigations with it (since the F9 shell flip, the kernel's
// ui.Handler through app.Options.UIOptions.PageMiddleware, which runs it on
// index.html responses only). eligible decides which URL paths are page
// routes; anything it rejects -- the API, the ABS surface, static assets, the
// SSO hop -- passes through untouched. A nil bouncer is a pass-through.
func CFServiceTokenRecovery(b *CFServiceTokenBouncer, eligible func(path string) bool) func(http.Handler) http.Handler {
	return func(next http.Handler) http.Handler {
		return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if b == nil || r == nil || r.URL == nil || eligible == nil || !eligible(r.URL.Path) {
				next.ServeHTTP(w, r)
				return
			}
			ins := b.Inspect(r)
			if ins.Kind == CFNavSkip {
				if ins.SkippedNoSecFetch {
					cfBounceLog.Info("cfaccess: page-like request with a service-token assertion left alone: no Sec-Fetch headers (sec_fetch_mode=- sec_fetch_dest=-) service_token=%s path=%s",
						CFLogName(ins.CommonName), cfLogPath(r))
				}
				next.ServeHTTP(w, r)
				return
			}
			marked := r.URL.Query().Has(CFResetParam)
			switch ins.Kind {
			case CFNavPerson:
				if !marked {
					next.ServeHTTP(w, r)
					return
				}
				// Recovered: drop the one-shot marker so it never lingers in the URL
				// bar or a bookmark.
				clean, ok := CFRecoveryURL(r.URL, false)
				if !ok {
					next.ServeHTTP(w, r)
					return
				}
				http.Redirect(w, r, clean, http.StatusFound)
			case CFNavServiceToken:
				if marked {
					// The bounce already happened and Cloudflare STILL admitted this
					// navigation on a service token. Another bounce would loop.
					cfBounceLog.Warn("cfaccess: browser still presents a service-token session after recovery bounce: service_token=%s cookie_poisoned=%t path=%s",
						CFLogName(ins.CommonName), ins.CookiePoisoned, cfLogPath(r))
					writeCFLoopErrorPage(w)
					return
				}
				target, ok := CFRecoveryURL(r.URL, true)
				if !ok {
					next.ServeHTTP(w, r)
					return
				}
				cfBounceLog.Info("cfaccess: bouncing browser navigation that carries a service-token session: service_token=%s cookie_poisoned=%t sec_fetch_mode=%s sec_fetch_dest=%s path=%s",
					CFLogName(ins.CommonName), ins.CookiePoisoned, CFLogHeader(ins.SecFetchMode), CFLogHeader(ins.SecFetchDest),
					cfLogPath(r))
				writeCFBouncePage(w, target, ins.CookiePoisoned)
			default:
				next.ServeHTTP(w, r)
			}
		})
	}
}

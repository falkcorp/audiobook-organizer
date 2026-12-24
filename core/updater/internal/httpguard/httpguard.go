// file: core/updater/internal/httpguard/httpguard.go
// guid: 3768a6c5-58bc-431d-97b2-1ad6698273a5

// Package httpguard is the HTTP client policy the updater's release sources
// share (updater/github, updater/manifest): the client a source uses when
// nothing bound one, and the redirect guard that keeps a transfer on the
// schemes the source may speak (no https to http downgrade).
package httpguard

import (
	"errors"
	"fmt"
	"net/http"
	"time"
)

// SchemeOK reports whether a source may speak scheme: https always, http only
// when allowHTTP (a test against a local server; no configuration reaches it).
func SchemeOK(scheme string, allowHTTP bool) bool {
	return scheme == "https" || (allowHTTP && scheme == "http")
}

// DefaultClient is the client of a source nothing bound: no overall Timeout (a
// release binary is large, and the caller's context bounds the transfer), only
// the wait for the response headers.
func DefaultClient() *http.Client {
	t := http.DefaultTransport.(*http.Transport).Clone()
	t.ResponseHeaderTimeout = 30 * time.Second
	return &http.Client{Transport: t}
}

// Guarded returns a copy of c that refuses a redirect to a scheme the source
// may not speak (SchemeOK) before c's own redirect policy, or net/http's ten
// hops, is applied.
func Guarded(c *http.Client, allowHTTP bool) *http.Client {
	guarded := *c
	own := c.CheckRedirect
	guarded.CheckRedirect = func(req *http.Request, via []*http.Request) error {
		if !SchemeOK(req.URL.Scheme, allowHTTP) {
			return fmt.Errorf("refusing a redirect to %s://%s: only https is followed", req.URL.Scheme, req.URL.Host)
		}
		if own != nil {
			return own(req, via)
		}
		if len(via) >= 10 {
			return errors.New("stopped after 10 redirects")
		}
		return nil
	}
	return &guarded
}

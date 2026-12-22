// file: internal/server/middleware/key_presented.go
// guid: 4d7a2e91-6c03-4b58-9e1f-8a3b5c0d7e24

package middleware

import (
	"net/http"
	"strings"
)

// apiKeyPrefixes are the shapes of API key core admits: its own, and the keys
// books imported at the identity cutover.
var apiKeyPrefixes = []string{"mck_", "abk_"}

func isAPIKey(tok string) bool {
	for _, p := range apiKeyPrefixes {
		if strings.HasPrefix(tok, p) {
			return true
		}
	}
	return false
}

// KeyPresented reports whether r presents an API key where a credential is
// accepted: the Authorization bearer or the session cookie, under its plain or
// its __Host- name. Such a request is the key's: a Cloudflare Access assertion
// riding along with it names no visitor and gets no browser recovery.
func KeyPresented(r *http.Request) bool {
	if r == nil {
		return false
	}
	const bearer = "bearer "
	h := strings.TrimSpace(r.Header.Get("Authorization"))
	if len(h) >= len(bearer) && strings.EqualFold(h[:len(bearer)], bearer) && isAPIKey(strings.TrimSpace(h[len(bearer):])) {
		return true
	}
	for _, name := range []string{SessionCookieName, "__Host-" + SessionCookieName} {
		for _, ck := range r.CookiesNamed(name) {
			if isAPIKey(strings.TrimSpace(ck.Value)) {
				return true
			}
		}
	}
	return false
}

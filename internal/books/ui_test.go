// file: internal/books/ui_test.go
// guid: 7631a280-cd1d-4bee-b856-61d169de8f82

package books

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

// I6 (F9-03): each Audiobookshelf web-client row reaches its shell target
// through the UI page middleware (they were client routes before the shell
// flip), any trailing slash or case; ABO's own former page paths are not
// redirected (D13) and reach the page handler.
func TestABSRedirects_ReachTheirShellTargets(t *testing.T) {
	m := &booksModule{}
	page := m.uiOptions().PageMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("page"))
	}))
	for from, want := range map[string]string{
		"/config":                         "/settings",
		"/config/":                        "/settings",
		"/config/api-keys":                "/settings/books.api-keys",
		"/config/api-keys/":               "/settings/books.api-keys",
		"/audiobookshelf":                 "/",
		"/audiobookshelf/":                "/",
		"/Audiobookshelf/Config":          "/settings",
		"/audiobookshelf/config/api-keys": "/settings/books.api-keys",
	} {
		w := httptest.NewRecorder()
		page.ServeHTTP(w, httptest.NewRequest(http.MethodGet, from, nil))
		if w.Code != http.StatusFound || w.Header().Get("Location") != want {
			t.Errorf("GET %s = %d Location %q, want 302 %q", from, w.Code, w.Header().Get("Location"), want)
		}
	}
	for _, p := range []string{"/library", "/settings", "/config/users", "/books/library", "/"} {
		w := httptest.NewRecorder()
		page.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusOK || w.Body.String() != "page" {
			t.Errorf("GET %s = %d %q, want the page untouched", p, w.Code, w.Body.String())
		}
	}
}

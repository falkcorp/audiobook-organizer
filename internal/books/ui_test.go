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
// flip), any trailing slash or case; shell-era page paths reach the page
// handler untouched.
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
	for _, p := range []string{"/settings", "/config/users", "/books/library", "/", "/system", "/activity", "/settings/books.paths", "/libraryx", "/m2"} {
		w := httptest.NewRecorder()
		page.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusOK || w.Body.String() != "page" {
			t.Errorf("GET %s = %d %q, want the page untouched", p, w.Code, w.Body.String())
		}
	}
}

// Former page addresses redirect to their shell-era homes, query kept, so old
// bookmarks and links keep working (owner, 2026-12-16; overrides D13).
func TestFormerPageAddresses_RedirectToTheirNewHomes(t *testing.T) {
	m := &booksModule{}
	page := m.uiOptions().PageMiddleware(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		_, _ = w.Write([]byte("page"))
	}))
	for from, want := range map[string]string{
		"/library":                      "/books/library",
		"/library/":                     "/books/library",
		"/library/42?tab=files":         "/books/library/42?tab=files",
		"/Library/42":                   "/books/library/42",
		"/review?lane=authors":          "/books/review?lane=authors",
		"/versions?op=op-1&set=kept":    "/books/versions?op=op-1&set=kept",
		"/authors/7":                    "/books/authors/7",
		"/series":                       "/books/series",
		"/collections/3":                "/books/collections/3",
		"/playlists":                    "/books/playlists",
		"/works":                        "/books/works",
		"/files":                        "/books/files",
		"/fingerprints":                 "/books/fingerprints",
		"/operations":                   "/activity",
		"/diagnostics":                  "/system",
		"/m":                            "/books/m",
		"/m/library/42":                 "/books/m/library/42",
		"/settings?tab=paths":           "/settings/books.paths",
		"/settings?tab=api-keys":        "/settings/books.api-keys",
		"/dedup":                        "/books/review?lane=dupes&layer=exact",
		"/dedup?tab=authors&book=9&x=1": "/books/review?lane=authors&book=9",
		"/dedup?tab=unified":            "/books/review?lane=dupes",
		"/dedup/labels":                 "/books/review?lane=dupes&view=labels",
		"/authors/dedup?tab=series":     "/books/review?lane=authors&view=series",
		"/books/dedup":                  "/books/review?lane=dupes&layer=exact",
	} {
		w := httptest.NewRecorder()
		page.ServeHTTP(w, httptest.NewRequest(http.MethodGet, from, nil))
		if w.Code != http.StatusFound || w.Header().Get("Location") != want {
			t.Errorf("GET %s = %d Location %q, want 302 %q", from, w.Code, w.Header().Get("Location"), want)
		}
	}
	for _, p := range []string{"/settings?tab=nope", "/settings?tab=", "//library", "/operations/x"} {
		w := httptest.NewRecorder()
		page.ServeHTTP(w, httptest.NewRequest(http.MethodGet, p, nil))
		if w.Code != http.StatusOK {
			t.Errorf("GET %s = %d Location %q, want the page untouched", p, w.Code, w.Header().Get("Location"))
		}
	}
}

// file: internal/covers/covers_status_test.go
// guid: 6b0d2a57-8f1e-4c39-9a4b-2e7c5d1f8a63

package covers

import (
	"net/http"
	"net/http/httptest"
	"strconv"
	"strings"
	"testing"
)

// A non-200 from the cover host names its status, keeps the "source returned"
// wording the proxy handler maps to 502, and caches nothing.
func TestFetchAndCacheCover_NonOKStatusIsReported(t *testing.T) {
	for _, status := range []int{http.StatusNotFound, http.StatusTooManyRequests, http.StatusServiceUnavailable} {
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(status)
		}))
		dir := t.TempDir()
		path, errMsg, refusal := fetchAndCacheCoverWithClient(srv.Client(), srv.URL+"/a.jpg", dir)
		srv.Close()
		if path != "" || !strings.Contains(errMsg, "source returned") || !strings.HasSuffix(errMsg, "status "+strconv.Itoa(status)) {
			t.Errorf("status %d: path=%q errMsg=%q", status, path, errMsg)
		}
		want := SourceRefusal{Host: strings.TrimPrefix(srv.URL, "http://"), Status: status}
		if refusal == nil || *refusal != want {
			t.Errorf("status %d: refusal=%+v, want %+v", status, refusal, want)
		}
	}
}

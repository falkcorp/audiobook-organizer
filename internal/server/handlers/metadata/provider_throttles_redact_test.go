// file: internal/server/handlers/metadata/provider_throttles_redact_test.go
// guid: ee4330fb-fd4d-4ee7-9082-c3192500d1f6

package metadatahandler

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	metadatapkg "github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// A gate hold's detail can carry a credential (a URL with its key); the view
// must scrub it on the way out regardless of how it got into the hold.
func TestToThrottleView_RedactsDetail(t *testing.T) {
	now := time.Now()
	view := toThrottleView(metadatapkg.ProviderHold{
		ProviderID: "google-books",
		Reason:     "unavailable",
		Detail:     `Get "https://books.example.test/v1?key=LEAKED&q=batman": EOF`,
		Until:      now.Add(time.Hour),
		SetAt:      now,
	}, now)
	if strings.Contains(view.Detail, "LEAKED") || !strings.Contains(view.Detail, "?***") {
		t.Fatalf("detail not redacted: %q", view.Detail)
	}
}

// heldProviders is metadata.Providers with one hold and no instances.
type heldProviders struct {
	metadatapkg.Providers
	hold metadatapkg.ProviderHold
}

func (p heldProviders) Holds() []metadatapkg.ProviderHold { return []metadatapkg.ProviderHold{p.hold} }

func TestListProviderThrottles_ServesRedactedDetail(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now()
	t.Cleanup(metadatapkg.InstallProviders(heldProviders{Providers: metadatapkg.Installed(), hold: metadatapkg.ProviderHold{
		ProviderID: "google-books", Reason: "unavailable",
		Detail: `Get "https://books.example.test/v1?key=LEAKED": EOF`,
		Until:  now.Add(time.Hour), SetAt: now,
	}}))

	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/metadata/providers/throttles", nil)
	(&Handler{}).listProviderThrottlesImpl(c)

	body := w.Body.String()
	if w.Code != http.StatusOK || !strings.Contains(body, "google-books") {
		t.Fatalf("status %d body %s", w.Code, body)
	}
	if strings.Contains(body, "LEAKED") || !strings.Contains(body, "?***") {
		t.Fatalf("served body leaks or lacks redaction: %s", body)
	}
}

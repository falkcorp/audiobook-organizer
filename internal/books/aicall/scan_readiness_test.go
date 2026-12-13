// file: internal/books/aicall/scan_readiness_test.go
// guid: 8065df2c-0f91-48e8-a3b2-89266f6b1c13

package aicall_test

import (
	"errors"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall/aicalltest"
	"github.com/falkcorp/mediacore/integrations/ai"
)

// ScanReadiness admits a scan only when some endpoint serves both author
// review and author discovery, and otherwise names the capability no endpoint
// serves.
func TestScanReadiness(t *testing.T) {
	if err := (*aicall.Layer)(nil).ScanReadiness(); !errors.Is(err, ai.ErrNoCapableEndpoint) {
		t.Fatalf("nil layer: err = %v, want ErrNoCapableEndpoint", err)
	}

	none := aicalltest.New(t, aicall.Options{})
	if err := none.Layer.ScanReadiness(); !errors.Is(err, ai.ErrNoCapableEndpoint) {
		t.Fatalf("no endpoint: err = %v, want ErrNoCapableEndpoint", err)
	}

	reviewOnly := aicalltest.TextEndpoint("review-only", "http://127.0.0.1:1/v1", "m")
	reviewOnly.Settings.Capabilities = []string{"books.author_review"}
	h := aicalltest.New(t, aicall.Options{}, reviewOnly)
	err := h.Layer.ScanReadiness()
	if !errors.Is(err, ai.ErrNoCapableEndpoint) || !strings.Contains(err.Error(), "author_discovery") {
		t.Fatalf("review only: err = %v, want a refusal naming author_discovery", err)
	}

	both := aicalltest.New(t, aicall.Options{}, aicalltest.TextEndpoint("both", "http://127.0.0.1:1/v1", "m"))
	if err := both.Layer.ScanReadiness(); err != nil {
		t.Fatalf("both capabilities served: err = %v, want nil", err)
	}
}

// file: internal/audiobooks/helpers_test.go
// guid: 9d2b6f1c-4a3e-4d5f-8b2a-1c6e9f0a7d21

package audiobooks

import (
	"encoding/json"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
)

// TestIsProtectedPathCachesImportPaths verifies that repeated calls to the
// package-level isProtectedPath within the TTL window reuse the cached
// import-path list instead of re-fetching from the store every call
// (MAYDEPLOY-H7).
func TestIsProtectedPathCachesImportPaths(t *testing.T) {
	// Reset shared cache state so this test is isolated from others.
	importPathCacheForHelperMu.Lock()
	importPathCacheForHelper = nil
	importPathCacheForHelperAt = time.Time{}
	importPathCacheForHelperMu.Unlock()

	origTTL := importPathCacheTTLForHelper
	importPathCacheTTLForHelper = 20 * time.Millisecond
	t.Cleanup(func() { importPathCacheTTLForHelper = origTTL })

	roots.InstallForTest(t)
	roots.AddImportRootForTest(t, "/library/imports", "Imports")

	if !isProtectedPath("/library/imports/book.m4b") {
		t.Fatalf("expected /library/imports/book.m4b to be protected")
	}
	// A root added inside the TTL is not seen yet: the second call answers
	// from the cached list instead of listing the roots again.
	roots.AddImportRootForTest(t, "/library/downloads", "Downloads")
	if isProtectedPath("/library/downloads/book2.m4b") {
		t.Fatalf("expected the second call to reuse the cached import-root list")
	}

	time.Sleep(30 * time.Millisecond)

	if !isProtectedPath("/library/downloads/book3.m4b") {
		t.Fatalf("expected the import roots to be re-listed after TTL expiry")
	}
}

func TestDecodeRawValue(t *testing.T) {
	tests := []struct {
		name string
		raw  json.RawMessage
		want any
	}{
		{"nil raw message", nil, nil},
		{"string value", json.RawMessage(`"test"`), "test"},
		{"number value", json.RawMessage(`42`), float64(42)},
		{"boolean value", json.RawMessage(`true`), true},
		{"invalid json returns the raw text as a string", json.RawMessage(`{invalid`), "{invalid"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := decodeRawValue(tt.raw); got != tt.want {
				t.Errorf("decodeRawValue(%s) = %v, want %v", tt.raw, got, tt.want)
			}
		})
	}
}

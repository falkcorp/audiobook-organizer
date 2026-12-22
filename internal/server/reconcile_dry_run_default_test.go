// file: internal/server/reconcile_dry_run_default_test.go
// guid: 32c4f8e3-5444-45a7-9d2b-20419cf9dbc3

package server

import (
	"net/http/httptest"
	"testing"

	"github.com/gin-gonic/gin"
)

// The whole-library cleanups trash books, so only an explicit dry_run=false runs
// one for real.
func TestLegacyCleanupDryRun_OnlyFalseIsLive(t *testing.T) {
	for query, want := range map[string]bool{"": true, "?dry_run=": true, "?dry_run=true": true, "?dry_run=False": true, "?dry_run=false": false} {
		c, _ := gin.CreateTestContext(httptest.NewRecorder())
		c.Request = httptest.NewRequest("POST", "/x"+query, nil)
		if got := legacyCleanupDryRun(c); got != want {
			t.Errorf("%q: dry run = %v, want %v", query, got, want)
		}
	}
}

// file: internal/server/handlers/metadata_cache_rename_test.go
// version: 1.0.0
// guid: 91c4e7b2-6a35-4f08-b1d9-3e2a50c7d846
// last-edited: 2026-12-04

package handlers_test

import (
	"encoding/json"
	"net/http"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// holds answers like a caller whose role holds exactly perms.
func holds(perms ...auth.Permission) handlers.PermissionHolds {
	return func(_ *gin.Context, p auth.Permission) bool {
		for _, q := range perms {
			if q == p {
				return true
			}
		}
		return false
	}
}

// The cached bulk apply writes tags and, when auto_rename_on_apply is on, moves
// files. The route decides once whether this caller may rename and puts the
// answer in the op's params, because the op runs later with no caller. A caller
// who can only edit metadata gets the apply with rename:false and is told.
func TestBatchApplyFromCache_RenameDecisionReachesTheOp(t *testing.T) {
	for _, tc := range []struct {
		name       string
		holds      handlers.PermissionHolds
		policy     bool
		wantRename bool
		wantSkip   bool
	}{
		{"editor of tags, policy renames", holds(auth.PermLibraryEditMetadata), true, false, true},
		{"organizer, policy renames", holds(auth.PermLibraryEditMetadata, auth.PermLibraryOrganize), true, true, false},
		{"editor of tags, policy off", holds(auth.PermLibraryEditMetadata), false, false, false},
		{"unwired handler holds nothing", nil, true, false, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			orig := config.Snapshot()
			t.Cleanup(func() { config.ReplaceForTest(orig) })
			config.SetForTest(func(c *config.Config) { c.AutoRenameOnApply = tc.policy })

			ops := &capturingEnqueuer{}
			h := newDispatchHandler(t, ops)
			if tc.holds != nil {
				h.SetPermissionHolds(tc.holds)
			}
			c, w := batchApplyCtx(`{"book_ids":["b1"],"dry_run":false}`)
			h.BatchApplyFromCache(c)

			require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
			require.Equal(t, 1, ops.calls)
			assert.Equal(t, tc.wantRename, paramsMap(t, ops.params)["rename"], "the op's rename param")

			var body struct {
				Data map[string]any `json:"data"`
			}
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &body))
			_, skipped := body.Data["rename_skipped"]
			assert.Equal(t, tc.wantSkip, skipped, "rename_skipped in %v", body.Data)
			if tc.wantSkip {
				assert.Equal(t, "permission denied: library.organize", body.Data["rename_skipped_reason"])
			}
		})
	}
}

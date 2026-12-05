// file: internal/server/handlers/metadata/file_move_permission.go
// version: 1.0.0
// guid: c1f4a7d2-58b3-4e96-a0d7-6b2e9f13c845
// last-edited: 2026-12-04

package metadatahandler

import (
	"encoding/json"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
)

// PermissionHolds reports whether the request's caller holds p, writing no
// response: the question the route middleware asks, for a decision that is not
// a refusal of the whole request. The server passes the same semantics as its
// route middleware (auth disabled, first-run bypass, core identity).
type PermissionHolds func(c *gin.Context, p auth.Permission) bool

// SetPermissionHolds wires how the handler asks whether the caller holds a
// permission the route does not require. nil holds nothing: a handler the server
// did not wire never moves a file on a caller's say-so.
func (h *Handler) SetPermissionHolds(holds PermissionHolds) { h.permHolds = holds }

// organizeDeniedMessage is the refusal of an explicit rename, and the
// rename_skipped_reason of a write-back whose rename only the
// auto_rename_on_apply setting asked for, from a caller who may write tags
// (library.edit_metadata) but not organize.
const organizeDeniedMessage = "permission denied: " + string(auth.PermLibraryOrganize)

// mayOrganize reports whether the caller holds library.organize. The write-back
// routes require only library.edit_metadata, which "does NOT grant file-mutation
// rights" (auth/permissions.go), so anything they would do to a file's name or
// place is judged here.
func (h *Handler) mayOrganize(c *gin.Context) bool {
	return h.permHolds != nil && h.permHolds(c, auth.PermLibraryOrganize)
}

// requireFileMoveStart refuses (403, written) a start of defID that asks to
// move files when the caller lacks library.organize, and reports whether the
// start may go on. params is what the run will carry; the question of whether it
// asks for a move is opaccess.FileMoveStartPermissions', the one rule the
// generic start routes ask too, so a request through the metadata route and the
// same request through POST /operations/v2 cannot be judged differently.
func (h *Handler) requireFileMoveStart(c *gin.Context, defID string, params any) bool {
	raw, err := json.Marshal(params)
	if err != nil {
		httputil.InternalError(c, "failed to encode operation params", err)
		return false
	}
	for _, p := range opaccess.FileMoveStartPermissions(defID, raw) {
		if h.permHolds == nil || !h.permHolds(c, p) {
			httputil.RespondWithForbidden(c, "permission denied: "+string(p))
			return false
		}
	}
	return true
}

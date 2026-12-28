// file: internal/server/purge_preview_cancel.go
// guid: ad206e0f-d077-4aec-b3da-08af104ee0c5

package server

import (
	"context"
	"errors"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
)

// cancelPurgePreview handles DELETE /audiobooks/purge-soft-deleted/preview/:id:
// the dialog's cancel of a preview its user closed or replaced. A preview with
// delete_files re-checks the library on disk, so an abandoned one is wasted
// work worth stopping.
//
// The generic DELETE /operations/v2/:id needs settings.manage, which a user
// holding library.delete (the permission to preview) may not have: for them every
// cancel was a 403 the dialog swallowed and the abandoned preview ran to the end.
// This route takes the preview's own permission and narrows what it may cancel
// instead: only an operation of the manual purge, only a preview (dry_run), and
// only one the signed-in user enqueued (the row's actor). A real purge is never
// cancelled here, and neither is another user's preview.
//
// 204 cancelled (or already finished), 403 someone else's, 404 unknown or not a
// purge preview.
//
// The preview is a core run of books.library.purge-soft-deleted: the run must be
// that kind, a Preview, and started by the signed-in user. The read and the cancel
// go through the module's client as its system actor, so this route's own narrowed
// permission decides, and not the kind's Manage/Cancel requirement the generic
// cancel route needs.
func (s *Server) cancelPurgePreview(c *gin.Context) {
	id := c.Param("id")
	client := s.coreTaskClient()
	if client == nil {
		httputil.RespondWithInternalError(c, "task runner not initialized")
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 10*time.Second)
	defer cancel()
	v, err := client.Get(ctx, tasks.RunID(id))
	if errors.Is(err, tasks.ErrRunNotFound) {
		httputil.RespondWithNotFound(c, "purge preview", id)
		return
	}
	if err != nil {
		httputil.InternalError(c, "failed to read the run", err)
		return
	}
	if v.Kind != t7KindFor(purgeSoftDeletedOpID) || v.Mode != tasks.ModePreview {
		httputil.RespondWithNotFound(c, "purge preview", id)
		return
	}
	requester := ""
	if u, ok := servermiddleware.CurrentUser(c); ok && u != nil {
		requester = u.ID
	}
	if requester != v.Actor.UserID || (requester == "" && config.AppConfig.EnableAuth) {
		httputil.RespondWithForbidden(c, "only the user who started this preview can cancel it here")
		return
	}
	if v.State.Terminal() {
		httputil.RespondWithNoContent(c)
		return
	}
	// ErrRunNotFound here is a run that finished in between: nothing to cancel.
	if err := client.Cancel(ctx, tasks.RunID(id)); err != nil && !errors.Is(err, tasks.ErrRunNotFound) {
		httputil.InternalError(c, "cancel failed", err)
		return
	}
	httputil.RespondWithNoContent(c)
}

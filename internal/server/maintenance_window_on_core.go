// file: internal/server/maintenance_window_on_core.go
// version: 0.2.0
// guid: 2f8a5d3e-7b14-4c69-9e02-6a1d4b7c8f35
// last-edited: 2026-12-06

package server

import (
	"errors"
	"net/http"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/scheduler"
)

// runMaintenanceWindowOnCore is POST /api/v1/maintenance-window/run under the
// tasks flip (WithTasksOnCore). HEAD's handler asks HEAD's scheduler, which
// checks HEAD's op store for an active pass, records today's claim and enqueues
// from a background context: under the flip that store is retired and a start
// with no caller is the system actor's, which may not start a window. Here the
// window starts through the registry's forward with the request's context, so
// the admin who pressed the button is the start's actor and core's executor
// checks they hold every member's start requirement. Core's window run folds
// a second press into the running pass itself (its key), and core's clock is
// the claim. A bridge until step 5 re-points the page at core's window route.
func (s *Server) runMaintenanceWindowOnCore(c *gin.Context) {
	if s.opRegistry == nil {
		httputil.RespondWithInternalError(c, "operation registry not initialized")
		return
	}
	runID, err := s.opRegistry.EnqueueOp(c.Request.Context(), scheduler.MaintenanceWindowDefID, nil)
	if errors.Is(err, tasks.ErrNotPermitted) {
		// Core's window rule: the caller must hold every member's start
		// requirement (a settings-only key lacks books:edit for
		// dedup.author-scan). HEAD's route asked settings.manage alone.
		httputil.RespondWithForbidden(c, "this key may not start every maintenance-window task")
		return
	}
	if err != nil {
		httputil.InternalError(c, "failed to run maintenance", err)
		return
	}
	httputil.RespondWithSuccess(c, http.StatusAccepted, gin.H{
		"message": "maintenance window triggered",
		"folded":  false,
		"run_id":  runID,
		"status":  "queued",
	})
}

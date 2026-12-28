// file: internal/server/wire_operations_routes.go
// guid: f6a7b8c9-d0e1-2345-fabc-678901234567

package server

import (
	"net/http"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	operations "github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	"github.com/gin-gonic/gin"
)

// wireOperationsRoutes registers the operations domain routes
// on the protected group. Handler instantiation stays in wireHandlers.
func (s *Server) wireOperationsRoutes(
	protected *gin.RouterGroup,
	operationsH *operations.Handler,
) {
	// Operations domain (migrated from server_lifecycle.go). Paths + permission
	// guards copied verbatim. Starting, listing, cancelling and watching runs are
	// core's routes (/api/core/v1/tasks); what stays here acts on an operation's
	// journal and stored result, or is a maintenance chore.
	protected.GET("/operations/stale", s.perm(auth.PermLibraryView), operationsH.ListStaleOperations)
	protected.GET("/operations/:id/result", s.perm(auth.PermLibraryView), operationsH.GetOperationResult)
	protected.GET("/operations/:id/class-lists/:class", s.perm(auth.PermLibraryView), operationsH.GetOperationClassList)
	protected.POST("/operations/clear-stale", s.perm(auth.PermSettingsManage), operationsH.ClearStaleOperations)
	protected.POST("/operations/optimize-database", s.perm(auth.PermSettingsManage), operationsH.OptimizeDatabase)
	protected.POST("/operations/sweep-tombstones", s.perm(auth.PermSettingsManage), operationsH.SweepTombstones)
	protected.POST("/operations/set-internal-flag", s.perm(auth.PermSettingsManage), operationsH.SetInternalFlag)
	protected.GET("/operations/audit-files", s.perm(auth.PermSettingsManage), operationsH.AuditFileConsistency)
	protected.GET("/operations/:id/changes", s.perm(auth.PermLibraryView), operationsH.GetOperationChanges)
	protected.GET("/operations/:id/undo/preflight", s.perm(auth.PermLibraryView), operationsH.UndoPreflightHandler)
	protected.POST("/operations/:id/revert", s.perm(auth.PermLibraryOrganize), operationsH.RevertOperation)

	// The preview lists every run since the point (other_runs), and only the
	// restore's own caller may act on it: admin-gated like the restore, and the
	// run itself must pass the restore access check.
	// An interactive credential too, like the restore it leads to.
	const offerPath = "/restore-offers/:id"
	s.credRoute(s.adminGroup(protected, adminRouteAlwaysAuthenticated, http.MethodGet, offerPath), http.MethodGet, offerPath, func(c *gin.Context) {
		if operationsH.RequireRestoreAccess(c) {
			s.restorePreview(c)
		}
	})
	const restorePath = "/operations/:id/restore"
	s.ownerCredRoute(s.adminGroup(protected, adminRouteAlwaysAuthenticated, http.MethodPost, restorePath), http.MethodPost, restorePath, func(c *gin.Context) {
		if operationsH.RequireRestoreAccess(c) {
			s.restoreOperation(c)
		}
	})

	// The maintenance window's settings. Its run and status, like every other run
	// and schedule route, are core's (/api/core/v1/tasks).
	protected.PUT("/maintenance-window/config", s.perm(auth.PermSettingsManage), handlers.UpdateMaintenanceWindowConfig)
}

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

// wireOperationsRoutes registers operations v2 and operations domain routes
// on the protected group. Handler instantiation stays in wireHandlers.
func (s *Server) wireOperationsRoutes(
	protected *gin.RouterGroup,
	opsV2H *handlers.OperationsV2Handler,
	operationsH *operations.Handler,
	schedulerH *handlers.SchedulerHandler,
) {
	// reg registers a route unless the tasks flip deleted it: core's task
	// routes (/api/core/v1/tasks) replace it (routesDeletedAtTheTasksFlip).
	reg := func(method, path string, h ...gin.HandlerFunc) {
		if !s.deletedAtTheTasksFlip(method, "/api/v1"+path) {
			protected.Handle(method, path, h...)
		}
	}
	// Operations v2 (UOS-06)
	reg(http.MethodGet, "/operations/timeline", s.perm(auth.PermLibraryView), opsV2H.GetOperationTimeline)
	// The stream ends when the stop closes the event streams, before the
	// listener drains (endStreamsOnShutdown, R1-15).
	reg(http.MethodGet, "/operations/events", s.endStreamsOnShutdown(), s.perm(auth.PermLibraryView), opsV2H.OperationsSSE)
	reg(http.MethodGet, "/operations/v2/:id/logs/download", s.perm(auth.PermLibraryView), opsV2H.DownloadOperationLogs)
	reg(http.MethodGet, "/operations/v2/:id", s.perm(auth.PermLibraryView), opsV2H.GetOperationV2)
	reg(http.MethodDelete, "/operations/v2/:id", s.perm(auth.PermSettingsManage), opsV2H.CancelOperationV2)
	// Same guard as cancel: re-running a finished op is an operator action on
	// an existing run, not a fresh scan trigger.
	reg(http.MethodPost, "/operations/v2/:id/retry", s.perm(auth.PermSettingsManage), opsV2H.RetryOperationV2)
	// Finish without resuming = the third decision on an interrupted_ask run:
	// run its Finish over the rows already applied, leasing no more work.
	reg(http.MethodPost, "/operations/v2/:id/finish", s.perm(auth.PermSettingsManage), opsV2H.FinishOperationV2)
	// Discard = delete the persisted record of a run nothing is executing.
	// DELETE /operations/v2/:id stays "cancel"; this removes the row itself.
	reg(http.MethodDelete, "/operations/v2/:id/record", s.perm(auth.PermSettingsManage), opsV2H.DiscardOperationV2)
	reg(http.MethodPost, "/operations/v2", s.perm(auth.PermScanTrigger), opsV2H.TriggerOperationV2)

	// Operator pause: drain in-flight items, hold before dispatching new ones.
	// PermSettingsManage, the same guard as cancel and retry — acting on runs
	// that already exist rather than triggering new work. GET is view-level so
	// the UI banner can render for anyone who can see the operations list.
	reg(http.MethodPost, "/operations/pause", s.perm(auth.PermSettingsManage), operationsH.PauseOperations)
	reg(http.MethodPost, "/operations/resume", s.perm(auth.PermSettingsManage), operationsH.ResumeOperations)
	reg(http.MethodGet, "/operations/pause", s.perm(auth.PermLibraryView), operationsH.GetPauseState)
	reg(http.MethodGet, "/op-defs", s.perm(auth.PermLibraryView), opsV2H.ListOpDefs)
	reg(http.MethodGet, "/op-defs/:id", s.perm(auth.PermLibraryView), opsV2H.GetOpDef)

	// Operations domain (migrated from server_lifecycle.go). Paths + permission
	// guards copied verbatim. These share the /operations path prefix with the
	// operations_v2 routes above (timeline/events/v2/op-defs) and the survivors
	// that stay in server_lifecycle.go (active/recent/reconcile/
	// cleanup-version-groups/results/file-ops) — all distinct method+path pairs,
	// all using the identical `:id` param name, so Gin registers them cleanly.
	// RETIRED 2026-08-16: GET /operations, /operations/:id/status,
	// /operations/:id/logs.
	//
	// All three read the legacy `operations` table, which never transitions rows
	// out of `pending`: read against production 2026-08-16 it reported 183 of 200
	// rows pending, some six days old, while the v2 record for the same window
	// showed 179 completed, 13 interrupted_dropped, 6 canceled, 1 failed. The list
	// route had no caller at all; status and logs tried v2 first and fell back to
	// that table, so anything falling through got a confidently wrong answer.
	//
	// Replaced by GET /operations/timeline and GET /operations/v2/:id, the latter
	// now taking ?limit= so it covers the old ?tail= too.
	// RETIRED 2026-08-16: POST /operations/{scan,organize,transcode,optimize}.
	//
	// All four were pure shims — the handler body was a single launchOp() call
	// forwarding to registry.EnqueueOp, which is exactly what POST /operations/v2
	// does. They added no behaviour, only a second response shape, and that shape
	// was wrong: they answered 202 {"op_id":...,"id":...} unwrapped while the web
	// client read `.data.id`, so `op.id` threw, the caller's catch swallowed it,
	// and the UI said "Failed to start scan" WHILE THE SCAN WAS RUNNING.
	//
	// Callers now POST /operations/v2 {def_id: "library.scan", params: {...}}.
	// RETIRED 2026-08-17: DELETE /operations/:id.
	//
	// It differed from DELETE /operations/v2/:id in one way that mattered: it
	// resolved an AI scan by matching the id against each scan's OperationID and
	// cancelled it through the pipeline manager, which the registry cannot do.
	// That branch was ported to CancelOperationV2 FIRST — deleting this route
	// while v2 still went straight to registry.Cancel would have left the cancel
	// button answering 204 while the scan ran on.
	//
	// Its other behaviour is deliberately not carried over: on a registry miss it
	// force-marked the LEGACY row canceled, which the scheduler no longer writes
	// and nothing reads.
	// RETIRED 2026-09-11: DELETE /operations/history (SV-01).
	//
	// It deleted from the legacy `operation:` keyspace by status and answered
	// 200 {"deleted": N}. The v1 minter has been retired since 2026-08-23, so the
	// rows it counted were the stuck-pending v1 leftovers, never the v2 rows the
	// Activity page shows: the endpoint reported a successful "clear history"
	// while clearing nothing a user could see. No caller in web/src (the api.ts
	// client function had zero call sites). Not repointed at v2 — a bulk
	// finished-history delete is a new write path nobody asked for; the per-row
	// DELETE /operations/v2/:id/record above is the v2 delete.

	// ── still on the legacy handler; each needs a v2 home before it can go ──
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

	// Task-scheduler and maintenance-window routes: scheduler configuration and
	// control, not v1 operation records, so they live on their own
	// SchedulerHandler (TODO.md scheduler-config item) rather than operationsH.
	// Paths, methods, and permission guards are unchanged from before the move.
	reg(http.MethodGet, "/tasks", s.perm(auth.PermSettingsManage), schedulerH.ListTasks)
	reg(http.MethodPost, "/tasks/:name/run", s.perm(auth.PermSettingsManage), schedulerH.RunTask)
	reg(http.MethodPut, "/tasks/:name", s.perm(auth.PermSettingsManage), schedulerH.UpdateTaskConfig)
	reg(http.MethodPost, "/maintenance-window/run", s.perm(auth.PermSettingsManage), schedulerH.RunMaintenanceWindowNow)
	reg(http.MethodGet, "/maintenance-window/status", s.perm(auth.PermSettingsManage), schedulerH.GetMaintenanceWindowStatus)
	protected.PUT("/maintenance-window/config", s.perm(auth.PermSettingsManage), schedulerH.UpdateMaintenanceWindowConfig)
}

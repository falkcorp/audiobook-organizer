// file: internal/server/handlers/scheduler_admin.go
// version: 1.8.4
// guid: c8cffbf7-1356-4211-ad0e-28307563161b
// last-edited: 2026-12-12

// TODO.md scheduler-config item (was line 4563 as of commit 46628240): the
// task-scheduler endpoints (list/run/configure tasks) and the
// maintenance-window endpoints (trigger/inspect/configure) used to live on
// internal/server/handlers/operations.Handler alongside the v1
// operations-record CRUD that is being retired elsewhere in this backlog.
// Extracted into their own SchedulerHandler here so that retirement does not
// read as "delete task scheduling" -- these six routes are scheduler
// configuration/control, not operation records, and were never coupled to
// the v1 operations table.
//
// This split changes no route paths, request/response shapes, or
// permissions (auth.PermSettingsManage is used uniformly across all six,
// both before and after) -- it is purely an internal code-organization move.

package handlers

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/scheduler"
	"github.com/gin-gonic/gin"
)

// Scheduler is the narrow *scheduler.TaskScheduler subset used by the task
// and maintenance-window endpoints below. It mirrors
// operations.Scheduler (same five methods) but is declared separately here
// rather than imported: package operations already imports package handlers
// (for MaintenanceWindowConfigReq), so the dependency cannot run the other
// way without an import cycle. Go's structural typing means the same
// concrete *scheduler.TaskScheduler satisfies both declarations.
type Scheduler interface {
	ListTasks() []scheduler.TaskInfo
	RunTaskManual(name string) (*database.Operation, error)
	RunMaintenanceWindow(ctx context.Context) (scheduler.MaintenanceRunResult, error)
	IsMaintenanceRunning() bool
	GetLastMaintenanceRunDate() string
}

// SchedulerHandler hosts the task-scheduler and maintenance-window HTTP
// endpoints: list/run/configure tasks, and trigger/inspect/configure the
// nightly maintenance window.
type SchedulerHandler struct {
	// getScheduler resolves the scheduler lazily, at request time. The
	// *Server.scheduler field is assigned in Start() -- AFTER NewServer →
	// setupRoutes → wireHandlers runs -- so snapshotting it at wire time would
	// always capture nil (mirrors operations.Handler.getScheduler, which this
	// handler's routes used to share). The provider closure performs the
	// typed-nil guard so a nil *scheduler.TaskScheduler is never boxed into a
	// non-nil interface (which would defeat the in-method nil checks below).
	getScheduler func() Scheduler
}

// NewSchedulerHandler constructs a SchedulerHandler. getScheduler is a lazy
// provider (see the field doc) rather than a plain Scheduler value because
// *Server.scheduler is populated after wire time.
func NewSchedulerHandler(getScheduler func() Scheduler) *SchedulerHandler {
	return &SchedulerHandler{getScheduler: getScheduler}
}

// resolveScheduler returns the live scheduler via the lazy provider, or nil if
// no provider was supplied (e.g. some unit tests) or the provider yields nil.
func (h *SchedulerHandler) resolveScheduler() Scheduler {
	if h.getScheduler == nil {
		return nil
	}
	return h.getScheduler()
}

// --- Tasks ---

// ListTasks returns all registered tasks with their status and schedule.
// Implements GET /tasks.
func (h *SchedulerHandler) ListTasks(c *gin.Context) {
	sched := h.resolveScheduler()
	if sched == nil {
		httputil.RespondWithInternalError(c, "scheduler not initialized")
		return
	}
	httputil.RespondWithOK(c, sched.ListTasks())
}

// RunTask triggers a task by name. Implements POST /tasks/:name/run.
func (h *SchedulerHandler) RunTask(c *gin.Context) {
	sched := h.resolveScheduler()
	if sched == nil {
		httputil.RespondWithInternalError(c, "scheduler not initialized")
		return
	}
	name := c.Param("name")
	op, err := sched.RunTaskManual(name)
	if err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if op == nil {
		httputil.RespondWithSuccess(c, 202, gin.H{"message": "task triggered"})
		return
	}
	httputil.RespondWithSuccess(c, 202, op)
}

// taskConfigBinding names, for one task, the config field that each PUT
// /tasks/:name body field writes to. A nil pointer means the task has no such
// knob, and the request is rejected rather than acknowledged.
//
// The point of the table is that "which fields does this task accept" and
// "where does each field get written" are the same fact, stated once. The
// hand-written switch this replaced stated them separately: the case label
// implied acceptance while the if-bodies did the writing, and nothing tied the
// 200 response to whether an assignment had actually happened. Cases that bound
// only a subset therefore reported success for the fields they dropped.
// Measured 2026-08-16 against production: PUT /tasks/purge_deleted
// {"enabled":false} answered 200 {"message":"task config updated"} and the task
// still read back enabled=true. Same shape as the iTunes backfill done-flag — a
// write-only field that reports success.
type taskConfigBinding struct {
	enabled   *bool
	interval  *int
	onStartup *bool
	inWindow  *bool

	// hints explains, per rejected field, what to set instead. Some knobs are
	// derived rather than absent — purge_deleted's enabled is
	// PurgeSoftDeletedAfterDays > 0 — so the useful answer names the real config
	// key instead of reporting the field as merely unsupported.
	hints map[string]string

	// foldLegacy runs once on the Mutate copy before any caller write, for a task
	// whose IsEnabled ORs the per-task flag with another key. It writes the
	// OR's current value into the per-task flag, so a write that clears the other
	// key (library_scan's run_on_startup is scan_on_startup) cannot disable a
	// task the other key was keeping enabled.
	foldLegacy func(c *config.Config)
}

// accepted lists the body fields this task can actually apply, so the error
// message is derived from the same pointers that do the writing and cannot
// drift away from them.
func (b taskConfigBinding) accepted() []string {
	var out []string
	if b.enabled != nil {
		out = append(out, "enabled")
	}
	if b.interval != nil {
		out = append(out, "interval_minutes")
	}
	if b.onStartup != nil {
		out = append(out, "run_on_startup")
	}
	if b.inWindow != nil {
		out = append(out, "run_in_maintenance_window")
	}
	return out
}

// describeRejection renders one unsettable field, with its hint when there is
// one.
func (b taskConfigBinding) describeRejection(field string) string {
	if hint := b.hints[field]; hint != "" {
		return fmt.Sprintf("%s (%s)", field, hint)
	}
	return field
}

// onStartupRetiredHint answers a run_on_startup write for a task whose start
// trigger is no longer a setting. HEAD stored scheduled.<task>.on_startup; core's
// schedule value has no such field (a kind's start trigger is declared in code,
// 05-tasks 5T.8.2), so the flipped build neither stores nor reads it.
const onStartupRetiredHint = "run on start is no longer a setting: a task's start trigger is part of its definition"

// fixedScheduleHint covers tasks whose scheduler definition hardcodes
// IsEnabled/GetInterval/RunOnStart as constants rather than reading config.
const fixedScheduleHint = "this task's schedule is fixed in code"

// bindingForTask maps a task name to the config fields its schedule really
// reads, mirroring the TaskDefinition triggers in internal/scheduler/tasks.go.
// The second return is false for a task that has no configurable schedule at
// all.
//
// The pointers are into cfg, never into config.AppConfig: with the Facade
// installed, Mutate hands its callback a COPY of the settings and stores what
// differs, so a write through a pointer into the global changes nothing that is
// stored, and the request would answer 200 for it. The caller builds a binding
// on the copy it is handed (UpdateTaskConfig builds a second one inside the
// Mutate callback), and a read-only one on a snapshot to decide what to reject.
func bindingForTask(name string, cfg *config.Config) (taskConfigBinding, bool) {
	sched := &cfg.Scheduled
	maint := &cfg.Maintenance

	// full is for tasks whose TaskDefinition reads a ScheduledTaskConfig for
	// enabled/interval/on-startup plus a Maintenance flag for the window.
	full := func(t *config.ScheduledTaskConfig, window *bool) taskConfigBinding {
		return taskConfigBinding{
			enabled:  &t.Enabled,
			interval: &t.Interval,
			inWindow: window,
			hints:    map[string]string{"run_on_startup": onStartupRetiredHint},
		}
	}

	// windowOnly is for tasks whose only real knob is whether the maintenance
	// window runs them.
	windowOnly := func(window *bool, hints map[string]string) taskConfigBinding {
		return taskConfigBinding{inWindow: window, hints: hints}
	}

	switch name {
	case "dedup_refresh":
		return full(&sched.DedupRefresh, &maint.DedupRefresh), true
	case "author_split_scan":
		return full(&sched.AuthorSplit, &maint.AuthorSplit), true
	case "db_optimize":
		return full(&sched.DbOptimize, &maint.DbOptimize), true
	case "metadata_refresh":
		return full(&sched.MetadataRefresh, &maint.MetadataRefresh), true
	case "series_prune":
		return full(&sched.SeriesPrune, &maint.SeriesPrune), true
	case "library_scan_full":
		// The weekly full sweep. Deliberately NOT full(): it reads a
		// LibraryScanFullConfig, not a ScheduledTaskConfig, and only two of the
		// four knobs exist. Without an entry here the task 400s as "not
		// configurable" while ListTasks still enumerates it and the UI renders
		// an interval editor for it -- an editable field that cannot be saved.
		//
		// interval used to be the DUE-CHECK cadence, not the sweep period. It is
		// not a setting any more: core's schedule value carries the sweep period
		// (scheduled.library_scan_full.period_hours, reachable via PUT /config or
		// the env var) and nothing else, and the scheduler checks hourly. Widening
		// the UpdateTaskConfig request body to take the period is a decision about
		// the whole endpoint rather than this task.
		return taskConfigBinding{
			enabled: &sched.LibraryScanFull.Enabled,
			hints: map[string]string{
				"interval_minutes": "the due-check runs hourly; the sweep period is " +
					"scheduled.library_scan_full.period_hours, set via PUT /config",
				"run_on_startup": "the full sweep never runs on startup by design — this host " +
					"restarts several times a day and each one would trigger a full re-hash",
				"run_in_maintenance_window": "not reachable from the maintenance window; it has its " +
					"own hourly due-check driven by scheduled.library_scan_full.period_hours",
			},
		}, true
	case "library_scan":
		// enabled, interval and the window flag are real knobs. Run-on-start is
		// scan_on_startup, the one start setting core carries
		// (modules.books.scan.on_startup); scheduled.library_scan.on_startup is
		// not stored or read.
		b := full(&sched.LibraryScan, &maint.LibraryScan)
		b.onStartup = &cfg.ScanOnStartup
		delete(b.hints, "run_on_startup")
		// IsEnabled is `Enabled || ScanOnStartup` in tasks.go, kept that way on
		// purpose so nobody who only ever set scan_on_startup loses their
		// startup scan. While that key is set, writing enabled=false would land
		// and the task would still report enabled: a 200 for a change the caller
		// cannot observe. Name the key instead of answering 200.
		b.foldLegacy = func(c *config.Config) {
			if c.ScanOnStartup {
				c.Scheduled.LibraryScan.Enabled = true
			}
		}
		if cfg.ScanOnStartup {
			b.enabled = nil
			b.hints["enabled"] = "library_scan stays enabled while scan_on_startup is set; " +
				"turn run_on_startup off first, then disable the task"
		}
		return b, true
	case "reconcile_scan":
		// interval_minutes and run_on_startup are read by the task definition
		// but were not bound before, so they were dropped silently too.
		return full(&sched.Reconcile, &maint.Reconcile), true
	case "purge_deleted":
		return windowOnly(&maint.PurgeDeleted, map[string]string{
			"enabled":          "derived from purge_soft_deleted_after_days; set that key via PUT /config, 0 disables the purge",
			"interval_minutes": "fixed at 6h while purge_soft_deleted_after_days > 0",
			"run_on_startup":   "derived from purge_soft_deleted_after_days",
		}), true
	case "purge_old_logs":
		return windowOnly(&maint.PurgeOldLogs, map[string]string{
			"enabled":          "derived from log_retention_days; set that key via PUT /config, -1 disables the purge (0 means the default, 90 days)",
			"interval_minutes": "fixed at 7d",
			"run_on_startup":   fixedScheduleHint,
		}), true
	case "tombstone_cleanup":
		return windowOnly(&maint.TombstoneCleanup, map[string]string{
			"enabled":          fixedScheduleHint,
			"interval_minutes": "fixed at 24h",
			"run_on_startup":   fixedScheduleHint,
		}), true
	case "nightly_activity_compaction":
		return taskConfigBinding{
			enabled: &cfg.ActivityLogNightlyCompactionEnabled,
			hints: map[string]string{
				"interval_minutes":          "runs daily at 00:10 server-local time; the cutoff is local midnight whenever it runs",
				"run_on_startup":            fixedScheduleHint,
				"run_in_maintenance_window": "kept out of the window on purpose — a catch-up run can take 6h",
			},
		}, true
	case "metadata_upgrade":
		// Scheduled on its own interval, independent of the maintenance
		// window (owner 2026-09-27). The task is scheduled whenever the
		// interval is > 0, so interval_minutes alone turns it on (1440 =
		// nightly) and 0 turns it off; there is no enabled switch to forget
		// (see config.ScheduledTasksConfig.MetadataUpgrade).
		return taskConfigBinding{
			interval: &sched.MetadataUpgrade.Interval,
			hints: map[string]string{
				"run_on_startup": onStartupRetiredHint,
				"enabled": "metadata_upgrade is scheduled whenever interval_minutes > 0; " +
					"set interval_minutes to 0 to stop it",
				"run_in_maintenance_window": "metadata_upgrade runs on its own interval, " +
					"not in the maintenance window",
			},
		}, true
	case "asin_backfill":
		// Same gate as metadata_upgrade: scheduled whenever the interval is
		// > 0 (default 360 = 6h), 0 turns it off. It never runs on startup
		// (memdb warmup) or in the window (a full walk is hours of
		// rate-limited Audible requests), so only the interval is bound
		// (see config.ScheduledTasksConfig.ASINBackfill).
		return taskConfigBinding{
			interval: &sched.ASINBackfill.Interval,
			hints: map[string]string{
				"enabled": "asin_backfill is scheduled whenever interval_minutes > 0; " +
					"set interval_minutes to 0 to stop it",
				"run_on_startup": "asin_backfill never runs on startup: memdb warmup runs for " +
					"minutes after a restart and the interval picks it up",
				"run_in_maintenance_window": "asin_backfill runs on its own interval, " +
					"not in the maintenance window",
			},
		}, true
	case "candidate_fetch":
		// Same gate as asin_backfill: scheduled whenever the interval is > 0
		// (default 360 = 6h), 0 turns it off; never on startup or in the
		// window (see config.ScheduledTasksConfig.CandidateFetch).
		return taskConfigBinding{
			interval: &sched.CandidateFetch.Interval,
			hints: map[string]string{
				"enabled": "candidate_fetch is scheduled whenever interval_minutes > 0; " +
					"set interval_minutes to 0 to stop it",
				"run_on_startup": "candidate_fetch never runs on startup: memdb warmup runs for " +
					"minutes after a restart and the interval picks it up",
				"run_in_maintenance_window": "candidate_fetch runs on its own interval, " +
					"not in the maintenance window",
			},
		}, true
	case "catalog_harvest":
		// Same gate as candidate_fetch: scheduled whenever the interval is >
		// 0 (default 360 = 6h) and catalog.enabled, 0 turns it off; never
		// on startup or in the window (see
		// config.ScheduledTasksConfig.CatalogHarvest).
		return taskConfigBinding{
			interval: &sched.CatalogHarvest.Interval,
			hints: map[string]string{
				"enabled": "catalog_harvest is scheduled whenever interval_minutes > 0 and catalog.enabled is on; " +
					"set interval_minutes to 0 to stop it",
				"run_on_startup": "catalog_harvest never runs on startup: memdb warmup runs for " +
					"minutes after a restart and the interval picks it up",
				"run_in_maintenance_window": "catalog_harvest runs on its own interval, " +
					"not in the maintenance window",
			},
		}, true
	case "library_organize":
		return windowOnly(&maint.LibraryOrganize, map[string]string{
			"enabled":          fixedScheduleHint,
			"interval_minutes": "library_organize runs only inside the maintenance window",
			"run_on_startup":   fixedScheduleHint,
		}), true
	}
	return taskConfigBinding{}, false
}

// UpdateTaskConfig updates schedule config for a task. Implements PUT
// /tasks/:name.
//
// A field the named task cannot apply is a 400 naming what the task does
// accept, never a 200. See taskConfigBinding for why.
func (h *SchedulerHandler) UpdateTaskConfig(c *gin.Context) {
	name := c.Param("name")

	var req struct {
		Enabled                *bool `json:"enabled"`
		IntervalMinutes        *int  `json:"interval_minutes"`
		RunOnStartup           *bool `json:"run_on_startup"`
		RunInMaintenanceWindow *bool `json:"run_in_maintenance_window"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	// What the task accepts is decided on a snapshot; the writes are applied to
	// the copy Mutate hands the callback (see bindingForTask), so the same
	// request resolves its fields twice, once to validate and once to write.
	snap := config.Snapshot()
	binding, ok := bindingForTask(name, &snap)
	if !ok {
		httputil.RespondWithBadRequest(c, fmt.Sprintf("task %q config is not configurable", name))
		return
	}

	// Resolve every provided field against the binding BEFORE applying any of
	// them, so a rejected field cannot leave a half-written config behind.
	var writes []func(taskConfigBinding)
	var rejected []string
	bindBool := func(field string, v *bool, pick func(taskConfigBinding) *bool) {
		if v == nil {
			return
		}
		if pick(binding) == nil {
			rejected = append(rejected, binding.describeRejection(field))
			return
		}
		writes = append(writes, func(b taskConfigBinding) { *pick(b) = *v })
	}
	bindInt := func(field string, v *int, pick func(taskConfigBinding) *int) {
		if v == nil {
			return
		}
		if pick(binding) == nil {
			rejected = append(rejected, binding.describeRejection(field))
			return
		}
		writes = append(writes, func(b taskConfigBinding) { *pick(b) = *v })
	}

	bindBool("enabled", req.Enabled, func(b taskConfigBinding) *bool { return b.enabled })
	bindInt("interval_minutes", req.IntervalMinutes, func(b taskConfigBinding) *int { return b.interval })
	bindBool("run_on_startup", req.RunOnStartup, func(b taskConfigBinding) *bool { return b.onStartup })
	bindBool("run_in_maintenance_window", req.RunInMaintenanceWindow, func(b taskConfigBinding) *bool { return b.inWindow })

	if len(rejected) > 0 {
		accepted := "no schedule fields"
		if fields := binding.accepted(); len(fields) > 0 {
			accepted = strings.Join(fields, ", ")
		}
		httputil.RespondWithBadRequest(c, fmt.Sprintf(
			"task %q cannot set %s; it accepts %s",
			name, strings.Join(rejected, "; "), accepted))
		return
	}

	// Only once a write is actually going to land, so a rejected or empty request
	// never rewrites config as a side effect.
	//
	// The write is one call that returns an error: a refusal (the Facade turned
	// the change down) or a failed save is reported, never answered with a 200.
	// With a Facade installed the write is durable; with none it is live in
	// memory only (HEAD's blob save is gone since F3-07).
	if len(writes) > 0 {
		err := config.MutateChecked(func(cfg *config.Config) {
			b, _ := bindingForTask(name, cfg)
			if b.foldLegacy != nil {
				b.foldLegacy(cfg)
			}
			for _, write := range writes {
				write(b)
			}
		})
		if err != nil {
			slog.Error("Failed to save task config", "task", name, "err", err)
			httputil.RespondWithInternalError(c, fmt.Sprintf(
				"task %q config was not saved: %v", name, err))
			return
		}
	}

	httputil.RespondWithOK(c, gin.H{"message": "task config updated"})
}

// --- Maintenance window ---

// RunMaintenanceWindowNow triggers the full maintenance window sequence
// immediately. Implements POST /maintenance-window/run.
//
// Both outcomes answer 202, so a client that only checks the status keeps
// working, and both carry the same machine-readable fields:
//
//	folded   false when this call started a run, true when a maintenance run was
//	         already queued or running and nothing new was started
//	run_id   the new run's id, or the active run's id when folded
//
// A fold also says when the active run began: "message" names the time, "since"
// is it as RFC 3339, and since_field says whether that is its start time
// ("started_at") or, while it has not started, its queue time ("queued_at").
// Clients read folded, not the message text.
func (h *SchedulerHandler) RunMaintenanceWindowNow(c *gin.Context) {
	sched := h.resolveScheduler()
	if sched == nil {
		httputil.RespondWithInternalError(c, "scheduler not initialized")
		return
	}
	ctx := context.WithValue(c.Request.Context(), scheduler.IgnoreWindowKey, true)
	res, err := sched.RunMaintenanceWindow(ctx)
	if err != nil {
		httputil.InternalError(c, "failed to run maintenance", err)
		return
	}
	if res.Folded {
		verb := "started"
		if res.SinceField == "queued_at" {
			verb = "queued"
		}
		httputil.RespondWithSuccess(c, http.StatusAccepted, gin.H{
			"message":     fmt.Sprintf("maintenance is already running; %s at %s", verb, res.Since.Format(time.RFC3339)),
			"folded":      true,
			"run_id":      res.OpID,
			"status":      res.Status,
			"since":       res.Since.Format(time.RFC3339),
			"since_field": res.SinceField,
		})
		return
	}
	httputil.RespondWithSuccess(c, http.StatusAccepted, gin.H{
		"message": "maintenance window triggered",
		"folded":  false,
		"run_id":  res.OpID,
	})
}

// GetMaintenanceWindowStatus returns current schedule config and live running
// status. Implements GET /maintenance-window/status.
func (h *SchedulerHandler) GetMaintenanceWindowStatus(c *gin.Context) {
	sched := h.resolveScheduler()
	if sched == nil {
		httputil.RespondWithInternalError(c, "scheduler not initialized")
		return
	}
	cfg := config.AppConfig
	httputil.RespondWithOK(c, gin.H{
		"enabled":           cfg.Maintenance.Enabled,
		"window_start":      cfg.Maintenance.WindowStart,
		"window_end":        cfg.Maintenance.WindowEnd,
		"last_run_date":     sched.GetLastMaintenanceRunDate(),
		"next_run_estimate": calculateNextWindowRun(cfg.Maintenance.WindowStart),
		"currently_running": sched.IsMaintenanceRunning(),
	})
}

// calculateNextWindowRun returns the next RFC3339 timestamp when startHour
// occurs locally.
func calculateNextWindowRun(startHour int) string {
	now := time.Now()
	next := time.Date(now.Year(), now.Month(), now.Day(), startHour, 0, 0, 0, now.Location())
	if !next.After(now) {
		next = next.Add(24 * time.Hour)
	}
	return next.Format(time.RFC3339)
}

// UpdateMaintenanceWindowConfig persists maintenance window schedule settings.
// Implements PUT /maintenance-window/config.
func (h *SchedulerHandler) UpdateMaintenanceWindowConfig(c *gin.Context) {
	var req MaintenanceWindowConfigReq
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if req.WindowStart < 0 || req.WindowStart > 23 || req.WindowEnd < 0 || req.WindowEnd > 23 {
		httputil.RespondWithBadRequest(c, "window_start and window_end must be 0-23")
		return
	}
	if err := config.MutateChecked(func(c *config.Config) {
		c.Maintenance.Enabled = req.Enabled
		c.Maintenance.WindowStart = req.WindowStart
		c.Maintenance.WindowEnd = req.WindowEnd
	}); err != nil {
		httputil.InternalError(c, "failed to save maintenance window config", err)
		return
	}
	httputil.RespondWithOK(c, gin.H{"ok": true})
}

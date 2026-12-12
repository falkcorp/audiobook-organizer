// file: internal/scheduler/scheduler.go
// version: 1.22.5
// guid: 3f7a9c21-b4d8-4e05-a6f2-8c1d0e3b7a94
// last-edited: 2026-12-12

// Package scheduler implements the unified task scheduling system.
// TaskScheduler manages all registered tasks, their schedules, and manual
// triggers. It is decoupled from *server.Server via SchedulerDeps.
package scheduler

import (
	"context"
	"fmt"
	"github.com/falkcorp/mediacore/lifecycle"
	"log/slog"
	"maps"
	"slices"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/operations/state"
)

// SchedulerDeps contains the external dependencies the TaskScheduler needs.
// Pass this to NewTaskScheduler instead of a *Server pointer so the scheduler
// package does not import the server package.
// SchedulerStore is what the scheduler actually calls, measured by emptying the
// interface and reading the compiler's enumeration: FIVE methods. The field was
// func() database.Store — all 398.
//
// It said seven until 2026-08-23. CreateOperation and UpdateOperationError were
// declared here and called from nowhere in this package; re-running the probe
// after the last v1 operation minter was retired enumerated five, and dropping
// GetOperationByID with the v2 repoint of WaitForOperation (2026-08-23) left four. Note the probe
// reports only the FIRST missing method per call site, so it has to be run to
// convergence rather than once — a single pass would have stopped at seven again.
type SchedulerStore interface {
	GetSetting(key string) (*database.Setting, error)
	SetSetting(key, value, typ string, isSecret bool) error
	// DeleteSetting removes the maintenance window's once-a-day claim when a
	// failed enqueue releases a claim that replaced no earlier value.
	DeleteSetting(key string) error
	GetOperationV2(id string) (*database.OperationV2Row, error)
	ListActiveOperationsV2() ([]database.OperationV2Row, error)
}

// MaintenanceSettings is the maintenance window's configuration as Start
// needs it to decide whether to run the window checker at all. The caller
// captures it from the config once, before anything runs concurrently, so
// Start does not read the process-global config on the post-listen start's
// path (a stop that abandons that start would otherwise race a later config
// edit). The checker's own per-minute window test still reads the live config.
type MaintenanceSettings struct {
	Enabled     bool
	WindowStart int
	WindowEnd   int
}

type SchedulerDeps struct {
	// Maintenance is what Start reads of the maintenance window. The zero
	// value is a disabled window.
	Maintenance MaintenanceSettings

	// Store returns the live store. May return nil before the DB is fully
	// initialised; callers must nil-check.
	Store func() SchedulerStore

	// OpRegistry is the UOS-02 operation registry used to enqueue background
	// operations. Required; must not be nil when Start() is called.
	OpRegistry *opsregistry.Registry

	// HasDedupPlugin returns true when the dedup UOS plugin is built, which
	// needs the dedup engine AND the embedding store (dedup/register.go returns
	// a nil plugin without both, so none of its ops are registered). Used by
	// the label_refinement and dedup_llm_review IsEnabled guards. Nil means
	// false.
	HasDedupPlugin func() bool

	// HasMetadataFetchSvc returns true when a metadata fetch service is wired.
	// Used by the metadata_upgrade IsEnabled guard.
	HasMetadataFetchSvc func() bool

	// HasActivitySvc returns true when an activity service is wired. Used by
	// the cleanup_activity_log task's IsEnabled guard.
	HasActivitySvc func() bool

	// PollBatches calls the batch poller's Poll method. May be nil when no
	// batch poller is configured — the batch_poller task will no-op.
	PollBatches func(ctx context.Context) (int, error)

	// HasBatchPoller returns true when a batch poller is available.
	HasBatchPoller func() bool

	// CollectionsRefreshPending reports whether the hourly collections_refresh
	// task has anything to do: a relative-date dynamic collection exists and the
	// search index is open. The task enqueues nothing when it says false. Nil
	// means "cannot tell", and the task enqueues (the op then reports the reason).
	CollectionsRefreshPending func() (bool, error)

	// Now, Location and Tick are the clock seam (F5-14 pre-slice): the
	// schedule-parity oracle (internal/books, TestScheduleParity_AllDefinitions)
	// drives this scheduler's due rules with a fake clock. Production leaves
	// all three nil, which is time.Now, time.Local and time.NewTicker, the
	// values this package used before the seam existed.
	//
	// Now is read wherever a due rule, a clock stamp or the maintenance
	// window's hour and date read the time. Location is the zone of the
	// DailyAt timer, the maintenance window's hour and its once-a-day date,
	// and the ops.Schedule loop's DailyAt and Cron (v3Scheduler.loc).
	// Tick builds every timer Start runs (the interval, DailyAt and
	// maintenance-window checkers, and the ops.Schedule loop); each call is
	// one timer, its channel delivers the ticks, and stop releases it. A
	// fake Tick that returns an unbuffered channel lets the oracle step a
	// checker: a send returns once the checker has taken the tick, and the
	// checker takes the next one only after it has acted on this one.
	// WaitForOperation's poll keeps its own timer (waitPollInterval).
	Now      func() time.Time
	Location *time.Location
	Tick     func(d time.Duration) (c <-chan time.Time, stop func())
}

// now is SchedulerDeps.Now, or time.Now.
func (ts *TaskScheduler) now() time.Time {
	if ts.deps.Now != nil {
		return ts.deps.Now()
	}
	return time.Now()
}

// zone is SchedulerDeps.Location, or time.Local.
func (ts *TaskScheduler) zone() *time.Location {
	if ts.deps.Location != nil {
		return ts.deps.Location
	}
	return time.Local
}

// newTicker is SchedulerDeps.Tick, or a time.Ticker.
func (ts *TaskScheduler) newTicker(d time.Duration) (<-chan time.Time, func()) {
	if ts.deps.Tick != nil {
		return ts.deps.Tick(d)
	}
	t := time.NewTicker(d)
	return t.C, t.Stop
}

// TaskDefinition defines a registered task in the unified task system.
type TaskDefinition struct {
	Name        string // unique key: "library_scan", "dedup_refresh", etc.
	Description string // human-readable
	Category    string // "maintenance", "library", "sync"
	// TriggerFn creates and enqueues an operation, returning it.
	TriggerFn func(source string) (*database.Operation, error)
	// Config accessors (read from AppConfig at runtime)
	IsEnabled              func() bool
	GetInterval            func() time.Duration // 0 = manual only
	RunOnStart             func() bool
	RunInMaintenanceWindow func() bool // whether this task runs during the maintenance window
	// DailyAt, when set, runs the task once a day at this 24-hour "HH:MM"
	// wall-clock time in the server's local zone (see daily_at.go), and
	// GetInterval is then ignored for scheduling. Empty means the task uses
	// its interval, unchanged. RunOnStart stays a separate trigger: a task with
	// both runs at boot AND may run again at once if a daily run is overdue, so
	// do not combine them on a task that must not enqueue twice.
	DailyAt string
}

// TaskInfo is the API-facing view of a registered task.
type TaskInfo struct {
	Name                   string  `json:"name"`
	Description            string  `json:"description"`
	Category               string  `json:"category"`
	Enabled                bool    `json:"enabled"`
	IntervalMinutes        int     `json:"interval_minutes"`
	DailyAt                string  `json:"daily_at,omitempty"` // "HH:MM" server-local; interval_minutes is 0 for these
	RunOnStartup           bool    `json:"run_on_startup"`
	RunInMaintenanceWindow bool    `json:"run_in_maintenance_window"`
	LastRun                *string `json:"last_run,omitempty"`
	IsRunning              bool    `json:"is_running"`
}

// TaskScheduler manages all registered tasks, their schedules, and manual triggers.
type TaskScheduler struct {
	deps    SchedulerDeps
	tasks   map[string]*TaskDefinition
	order   []string // insertion order for listing
	lastRun map[string]time.Time
	// intervalTick is the in-process copy of each task's durable interval clock
	// (see interval_clock.go). It is the fallback used when the settings store
	// is unavailable, and it is written on every stamp so the two never diverge
	// while the process lives. Guarded by mu.
	intervalTick map[string]time.Time
	// mu guards tasks, order, maintenanceOrder, lastRun, intervalTick,
	// previousRun, shutdown and lifeCtx. Take it for the shortest span that
	// reads or writes them and never call a task's closures while holding it
	// for writing.
	mu sync.RWMutex
	// shutdown is Start's channel. Written by Start and read by lifecycleContext,
	// which an admin-triggered task can reach before Start has run. Guarded by mu.
	shutdown chan struct{}
	// lifeCtx ends when shutdown closes, with lifecycle.ErrShutdown as its
	// cause. Built on first use by lifecycleContext. Guarded by mu.
	lifeCtx context.Context
	// maintenanceOrder is the window's task order. RegisterSchedules inserts
	// into it while the admin routes can already read it. Guarded by mu.
	maintenanceOrder []string

	// maintMu serializes every decision that can enqueue a maintenance.window
	// op: the nightly checker's "today not claimed -> claim -> enqueue" and
	// "Run maintenance now"'s "none active -> claim -> enqueue". Held across
	// EnqueueOp (bounded: see claimAndEnqueueMaintenanceLocked). Always taken
	// BEFORE maintStateMu and mu, never after.
	maintMu sync.Mutex
	// maintStateMu is a leaf lock guarding lastMaintenanceRun alone, so the
	// status route can read the date without waiting behind an enqueue.
	maintStateMu       sync.RWMutex
	lastMaintenanceRun time.Time

	// fullSweepMu serializes library_scan_full's load-check-enqueue-stamp
	// sequence. Without it a ticker tick and a manual trigger arriving together
	// can both read "due" and enqueue two full sweeps; Gate 3 serializes them,
	// so the cost is a second whole-library re-hash queued behind the first,
	// which doubles the window in which a running scan clobbers applied
	// metadata.
	fullSweepMu sync.Mutex
	// previousRun maps a task name to the v2 operation id it last enqueued.
	// Only tasks that need to skip a tick while their own previous run is
	// still queued/running use it (currently library_scan, whose full walk can
	// outlast its interval on a large library). Guarded by mu.
	previousRun map[string]string

	// waitPollInterval is how often WaitForOperation re-reads a child op. Zero
	// means defaultWaitPollInterval. It exists so tests can drive the poll loop
	// without sleeping through real 5s ticks; nothing in production sets it.
	waitPollInterval time.Duration

	// v3 holds the schedules declared with ops.Schedule (v3_schedule.go),
	// registered by RegisterSchedules.
	v3 v3Scheduler
}

// defaultWaitPollInterval is WaitForOperation's production poll cadence.
const defaultWaitPollInterval = 5 * time.Second

// pollInterval returns the configured wait cadence, or the production default.
func (ts *TaskScheduler) pollInterval() time.Duration {
	if ts.waitPollInterval > 0 {
		return ts.waitPollInterval
	}
	return defaultWaitPollInterval
}

// previousRunID returns the v2 operation id this task last enqueued, or "" if
// it has not enqueued one since process start.
func (ts *TaskScheduler) previousRunID(name string) string {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return ts.previousRun[name]
}

// setPreviousRunID records the v2 operation id a task just enqueued.
func (ts *TaskScheduler) setPreviousRunID(name, opID string) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.previousRun == nil {
		ts.previousRun = make(map[string]string)
	}
	ts.previousRun[name] = opID
}

// NewTaskScheduler creates a scheduler and registers all known tasks.
func NewTaskScheduler(deps SchedulerDeps) *TaskScheduler {
	ts := &TaskScheduler{
		deps:    deps,
		tasks:   make(map[string]*TaskDefinition),
		lastRun: make(map[string]time.Time),
	}
	ts.v3.now, ts.v3.loc = deps.Now, deps.Location // nil keeps v3's own defaults: time.Now, time.Local
	ts.registerAllTasks()
	ts.maintenanceOrder = []string{
		"reconcile_scan",
		"dedup_refresh",
		"dedup_llm_review",
		"author_split_scan",
		"series_prune",
		// Report-only reads (04-P1); they sit before the deleting tasks below.
		"file_integrity_check",
		"orphan_book_files_cleanup",
		// isbn_enrichment left this list on 2026-10-02: its replacement,
		// asin_backfill, runs on its own interval and a full walk is too long
		// for the window to wait behind.
		// metadata_upgrade left this list on 2026-09-27: it runs on its own
		// interval (scheduled.metadata_upgrade.interval), independent of the
		// window, and declares RunInMaintenanceWindow false.
		"tombstone_cleanup",
		"purge_deleted",
		"purge_old_logs",
		"cleanup_activity_log",
		"ai_journal_prune",
		"cleanup_old_backups",
		// These declare RunInMaintenanceWindow: true unconditionally but were
		// absent from this list, so the window op never iterated them and they
		// had never run. They are cheap and they reclaim disk, so they sit with
		// the other cleanups rather than behind the expensive walks:
		//   temp_file_cleanup — orphaned *.tmp.m4b/*.tmp.m4a from crashed ffmpeg
		//   trash_cleanup     — trashed versions past their 14-day TTL
		// (archive_sweep sat here too until it was RETIRED on 2026-09-19: it
		// hard-deleted soft-deleted books and their files on a hardcoded
		// 30-day clock, duplicating the purge without its guards.)
		"temp_file_cleanup",
		"trash_cleanup",
		"reports_prune",
		"library_size_refresh",
		"db_optimize",
		// library_organize was the fourth task declaring a maintenance-window
		// toggle (config.Maintenance.LibraryOrganize) while missing from this
		// list — the same dead-config shape documented for library_scan below.
		// It goes near the end because it MUTATES FILES ON DISK and is expensive;
		// putting it earlier would let a long organize run starve the cleanup and
		// dedup work when the window closes. It stays gated behind its own config
		// toggle, so adding it here does not by itself start moving files.
		"library_organize",
		// library_scan is LAST on purpose. It was missing from this list
		// entirely, which made maintenance.library_scan unreachable dead
		// config: the window op iterates MaintenanceOrder(), so a user who
		// flipped the toggle got nothing. It goes at the end rather than the
		// front because the window op breaks out of the loop the moment the
		// window closes — a full library walk parked in front of everything
		// else would starve dedup/purge/optimize on the same night. The
		// interval ticker (scheduled.library_scan) is the primary discovery
		// mechanism now; this entry exists so the toggle actually does
		// something for anyone who prefers scans confined to the window.
		"library_scan",
	}
	return ts
}

// RegisterTask registers a task definition. This is exported so that external
// packages (e.g. plugins) can add tasks after construction.
func (ts *TaskScheduler) RegisterTask(def TaskDefinition) {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	ts.tasks[def.Name] = &def
	ts.order = append(ts.order, def.Name)
}

// registerTask is the internal alias used during construction.
func (ts *TaskScheduler) registerTask(def TaskDefinition) {
	ts.RegisterTask(def)
}

// lifecycleContext is the context for work a task starts that outlives the
// task call itself (the batch poller's collection, which launches AI-scan
// enrichment and cross-validation). It ends when the scheduler's shutdown
// channel closes, with lifecycle.ErrShutdown as the cause, so that work stops
// with the server and knows it was a restart rather than a cancel. Before
// Start (no shutdown channel) it is context.Background().
func (ts *TaskScheduler) lifecycleContext() context.Context {
	ts.mu.Lock()
	defer ts.mu.Unlock()
	if ts.lifeCtx != nil {
		return ts.lifeCtx
	}
	if ts.shutdown == nil {
		return context.Background()
	}
	ctx, cancel := context.WithCancelCause(context.Background())
	shutdown := ts.shutdown
	go func() {
		<-shutdown
		cancel(lifecycle.ErrShutdown)
	}()
	ts.lifeCtx = ctx
	return ctx
}

// registeredTask is one entry of registeredTasks.
type registeredTask struct {
	name string
	def  *TaskDefinition
}

// registeredTasks returns the registered tasks in registration order, copied
// under mu.RLock so the caller can iterate (and call the tasks' closures)
// without holding the lock. The definitions are shared and read-only.
func (ts *TaskScheduler) registeredTasks() []registeredTask {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	out := make([]registeredTask, 0, len(ts.order))
	for _, name := range ts.order {
		out = append(out, registeredTask{name: name, def: ts.tasks[name]})
	}
	return out
}

// Start launches background goroutines for all scheduled and startup tasks.
func (ts *TaskScheduler) Start(shutdown chan struct{}, wg *sync.WaitGroup) {
	ts.mu.Lock()
	ts.shutdown = shutdown
	ts.mu.Unlock()
	ts.loadLastMaintenanceRun()

	// Iterate a snapshot taken under mu, not ts.order and ts.tasks themselves:
	// RegisterTask appends to both under mu.Lock, and a loop over the live
	// slice and map is a concurrent read against that write (a fatal error for
	// the map). Nothing below holds mu, so the task closures run unlocked.
	for _, snap := range ts.registeredTasks() {
		name, task := snap.name, snap.def

		// Run on startup if configured
		if task.RunOnStart != nil && task.RunOnStart() && task.IsEnabled() {
			taskName := name
			go func() {
				slog.Info("Running startup task", "taskName", taskName)
				if op, err := ts.RunTask(taskName); err != nil {
					slog.Warn("Startup task failed", "taskName", taskName, "err", err)
				} else if op != nil {
					slog.Info("Startup task started operation", "taskName", taskName, "op", op.ID)
				}
			}()
		}

		// Start scheduled ticker if interval > 0 and enabled.
		//
		// The `else` arms below exist because this condition used to fail
		// SILENTLY. A task that was enabled but whose interval resolved to 0
		// got no ticker, no log line, and no other trace — from the outside it
		// was indistinguishable from a task deliberately turned off.
		//
		// That is not hypothetical. Measured on production 2026-08-12: every
		// task in the `scheduled.*` config block had interval 0, including
		// library_scan, whose shipped defaults are enabled=true / interval=360.
		// Stored zero values were overriding the viper defaults, so the ONLY
		// unattended discovery path for newly added books had never run — and
		// the only evidence was the absence of a log line, which nobody can
		// grep for. Four unrelated tasks did get tickers, which made the
		// scheduler look healthy.
		//
		// A scheduler that drops a task must say which task and why.
		//
		// A DailyAt task is checked first: it has its own wall-clock timer
		// (daily_at.go) and must never also get an interval ticker.
		if task.IsEnabled() && task.DailyAt != "" {
			hour, minute, perr := parseDailyAt(task.DailyAt)
			if perr != nil {
				schedLog.Warn("Scheduled task is ENABLED but can NEVER run — its daily-at time does not parse: taskName=%s dailyAt=%q err=%v",
					name, task.DailyAt, perr)
				continue
			}
			taskName := name
			loc := ts.zone()
			wg.Go(func() {
				// Check once immediately so a run missed while the server was
				// down fires at startup rather than one poll later.
				ts.runDailyAtCheck(taskName, hour, minute, loc)
				ticks, stop := ts.newTicker(intervalPollInterval)
				defer stop()
				for {
					select {
					case <-ticks:
						ts.runDailyAtCheck(taskName, hour, minute, loc)
					case <-shutdown:
						return
					}
				}
			})
			schedLog.Info("Scheduled task daily: taskName=%s dailyAt=%s zone=%s poll=%s durableClock=true",
				taskName, task.DailyAt, loc.String(), intervalPollInterval)
		} else if task.IsEnabled() && task.GetInterval() > 0 {
			interval := task.GetInterval()
			taskName := name
			// The cadence is driven by a DURABLE clock in settings, polled every
			// intervalPollFor(interval), not by a time.NewTicker whose deadline
			// resets to zero on every process restart.
			//
			// A ticker measures from process start, so a task whose interval
			// exceeds the process's mean uptime can NEVER fire — silently,
			// because "not due yet" and "can never be due" are indistinguishable
			// from outside. Measured on production 2026-09-09: consecutive
			// service lifetimes of 1h02m and 37m against cleanup_activity_log's
			// 24h interval, which fired twice in 30 days (2026-08-27 and
			// 2026-08-30 — the only two days uptime passed 24 hours) while the
			// activity table grew to 13,256,825 rows. See interval_clock.go.
			wg.Go(func() {
				ticks, stop := ts.newTicker(intervalPollFor(interval))
				defer stop()
				for {
					select {
					case <-ticks:
						if !ts.claimIntervalRun(taskName, interval, ts.now()) {
							continue
						}
						if op, err := ts.RunTask(taskName); err != nil {
							slog.Warn("Scheduled task failed", "taskName", taskName, "err", err)
						} else if op != nil {
							slog.Info("Scheduled task started operation", "taskName", taskName, "op", op.ID)
						}
					case <-shutdown:
						return
					}
				}
			})
			slog.Info("Scheduled task interval", "taskName", taskName, "interval", interval,
				"poll", intervalPollFor(interval), "durableClock", true)
		} else if task.IsEnabled() && ts.reachableViaMaintenanceWindow(name) {
			// Enabled with no ticker, but the nightly maintenance window WILL
			// reach it. Not a defect — this is how the cleanup/backfill jobs are
			// meant to run, and warning about them buries the ones that are
			// genuinely dead.
			//
			// The first version of this branch did not exist, and the resulting
			// WARN fired for 13 of 18 tasks on the 2026-08-12 production boot.
			// Seven of those thirteen were healthy maintenance-window tasks. A
			// diagnostic that cries wolf about half the roster is how the real
			// six stayed invisible.
			slog.Info("Scheduled task has no timer; runs in the nightly maintenance window",
				"taskName", name)
		} else if task.IsEnabled() {
			// Enabled, no interval, and NOT reachable by the maintenance window:
			// the task can never run by itself. This is the genuinely silent
			// case — the operator sees it listed as enabled and nothing happens.
			//
			// Note the two distinct ways to land here, because the fix differs:
			//   1. no interval configured  -> set scheduled.<task>.interval
			//   2. declares RunInMaintenanceWindow but is absent from
			//      maintenanceOrder -> the toggle is dead config; the task must
			//      be added to the list in NewTaskScheduler
			// Cause 2 hit library_scan once (see the maintenanceOrder comment),
			// then recurred on four more tasks: library_organize,
			// temp_file_cleanup, trash_cleanup and archive_sweep.
			slog.Warn("Scheduled task is ENABLED but can NEVER run — it has no interval and the "+
				"maintenance window does not reach it; set scheduled.<task>.interval, or add the "+
				"task to maintenanceOrder if it is meant to run in the nightly window",
				"taskName", name,
				"interval", task.GetInterval(),
				"declaresMaintenanceWindow", task.RunInMaintenanceWindow != nil && task.RunInMaintenanceWindow(),
				"inMaintenanceOrder", ts.inMaintenanceOrder(name))
		} else {
			// Deliberately off. Logged at Debug so the roster is complete for
			// anyone diagnosing "why did nothing happen" without adding noise.
			slog.Debug("Scheduled task disabled", "taskName", name)
		}
	}

	// ops.Schedule definitions (RegisterSchedules): one loop for all of them.
	ts.startV3(shutdown, wg)

	// Maintenance window checker — runs every 60 seconds
	if maint := ts.deps.Maintenance; maint.Enabled {
		wg.Go(func() {
			ticks, stop := ts.newTicker(60 * time.Second)
			defer stop()
			slog.Info("Maintenance window enabled", "windowStart", maint.WindowStart, "windowEnd", maint.WindowEnd)
			for {
				select {
				case <-ticks:
					ts.runScheduledMaintenance()
				case <-shutdown:
					return
				}
			}
		})
	}
}

// RunTask triggers a scheduled task by name (source = TriggerScheduled).
func (ts *TaskScheduler) RunTask(name string) (*database.Operation, error) {
	return ts.runTask(name, operations.TriggerScheduled)
}

// RunTaskManual triggers a task as a user-initiated action (source = TriggerManual).
// Task functions can gate AlwaysShow activity-feed entries on operations.IsManual(ctx).
func (ts *TaskScheduler) RunTaskManual(name string) (*database.Operation, error) {
	return ts.runTask(name, operations.TriggerManual)
}

// RunTaskWithSource triggers a task with an explicit source string. Intended
// for use by the maintenance window operation which needs fine-grained control
// over the trigger source.
func (ts *TaskScheduler) RunTaskWithSource(name, source string) (*database.Operation, error) {
	return ts.runTask(name, source)
}

func (ts *TaskScheduler) runTask(name, source string) (*database.Operation, error) {
	ts.mu.RLock()
	task, ok := ts.tasks[name]
	ts.mu.RUnlock()
	if !ok {
		return nil, fmt.Errorf("unknown task: %s", name)
	}

	op, err := task.TriggerFn(source)
	if err != nil {
		return nil, err
	}

	// Stamp lastRun only when the tick actually ENQUEUED something. A TriggerFn
	// may legitimately decline -- library_scan skips while a scan is active, and
	// library_scan_full declines on 167 of every 168 hourly due-checks by
	// design. Stamping unconditionally made "Last Run" on the tasks page mean
	// "last time the ticker fired", so a task that had not run in months
	// displayed a timestamp minutes old. That is the one operator-facing signal
	// for "did this actually happen", and it read healthy unconditionally.
	if op != nil {
		ts.mu.Lock()
		ts.lastRun[name] = ts.now()
		ts.mu.Unlock()
	}

	return op, nil
}

// ListTasks returns info about all registered tasks.
func (ts *TaskScheduler) ListTasks() []TaskInfo {
	ts.mu.RLock()
	defer ts.mu.RUnlock()

	result := make([]TaskInfo, 0, len(ts.order))
	for _, name := range ts.order {
		task := ts.tasks[name]
		info := TaskInfo{
			Name:            task.Name,
			Description:     task.Description,
			Category:        task.Category,
			Enabled:         task.IsEnabled(),
			IntervalMinutes: int(task.GetInterval() / time.Minute),
			DailyAt:         task.DailyAt,
			RunOnStartup:    task.RunOnStart(),
		}
		if task.RunInMaintenanceWindow != nil {
			info.RunInMaintenanceWindow = task.RunInMaintenanceWindow()
		}
		if t, ok := ts.lastRun[name]; ok {
			s := t.Format(time.RFC3339)
			info.LastRun = &s
		}
		info.IsRunning = ts.isTaskRunning(info.Name)
		result = append(result, info)
	}
	return result
}

// GetTask returns the definition for a named task.
func (ts *TaskScheduler) GetTask(name string) (*TaskDefinition, bool) {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	task, ok := ts.tasks[name]
	return task, ok
}

// Tasks returns a snapshot of the task map. Used by the maintenance window op.
// The map is a copy, so a registration that lands later cannot be read half
// written; the definitions it points at are shared and read-only.
func (ts *TaskScheduler) Tasks() map[string]*TaskDefinition {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return maps.Clone(ts.tasks)
}

// MaintenanceOrder returns a snapshot of the ordered list of maintenance task names.
func (ts *TaskScheduler) MaintenanceOrder() []string {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return slices.Clone(ts.maintenanceOrder)
}

// inMaintenanceOrder reports whether the nightly window op will even consider
// this task. The op iterates MaintenanceOrder() (see
// internal/server/scheduler_maintenance_window_op.go), so a task absent from
// that list is unreachable no matter what RunInMaintenanceWindow returns —
// which is exactly how four tasks came to declare a maintenance-window toggle
// that did nothing.
func (ts *TaskScheduler) inMaintenanceOrder(name string) bool {
	ts.mu.RLock()
	defer ts.mu.RUnlock()
	return slices.Contains(ts.maintenanceOrder, name)
}

// reachableViaMaintenanceWindow reports whether the nightly window can actually
// run this task. BOTH conditions must hold, which is the whole point: the window
// op's guard is `IsEnabled() && RunInMaintenanceWindow()` applied only to names
// it iterates, so declaring the toggle without list membership — or list
// membership without the toggle — runs nothing.
//
// This deliberately does NOT check config.Maintenance.Enabled. A task that is
// correctly wired but sitting behind a disabled maintenance window is an
// operator choice, not a wiring defect, and conflating the two would restore the
// over-reporting this function exists to prevent.
func (ts *TaskScheduler) reachableViaMaintenanceWindow(name string) bool {
	if !ts.inMaintenanceOrder(name) {
		return false
	}
	ts.mu.RLock()
	task, ok := ts.tasks[name]
	ts.mu.RUnlock()
	if !ok || task.RunInMaintenanceWindow == nil {
		return false
	}
	return task.RunInMaintenanceWindow()
}

// WaitForOperation polls until opID reaches a terminal state or ctx is
// canceled, and returns the final operation row (nil if ctx ended the wait).
//
// It reads the V2 operation store. It used to read the LEGACY operation:<id>
// table via GetOperationByID, which panicked: every scheduled task now returns
// a row synthesized by v2ScheduledOp carrying a V2 registry id that was never
// written to the legacy keyspace, GetOperationByID returns (nil, nil) on
// not-found, and the guard here tested only err. maintenance.window therefore
// nil-dereferenced on the first 5s tick of its first task, every night, taking
// all 12 nightly jobs down with it (measured 3/3 nights to 2026-08-23).
//
// Nil-guarding alone would have been wrong twice over. It would have turned the
// wait into an instant return, so the window would fan every task out at once
// instead of serializing them; and the legacy terminal set (completed/failed/
// canceled) does not include interrupted_dropped or interrupted_quiesced, which
// is how library.scan and metadata.batch-save actually end on prod — the window
// would have waited on them until ctx expired.
//
// onPoll, if given, is called with the operation on every poll tick (~5s) while
// it is still running. It exists so a supervising op can prove it is alive to
// the watchdog while it blocks here.
//
// Without it, a supervisor that waits on children reports progress once per
// child, and any child that runs longer than the supervisor's ProgressTimeout
// (5m by default) makes the supervisor look wedged. maintenance.window is
// exactly that shape and accounted for 28 of the 44 stuck-op cancellations in
// the 30 days to 2026-08-16: it was healthy every time, and being killed for
// waiting.
//
// Heartbeating here does not blind the watchdog to a hung child. The child is a
// registered operation with its own watchdog entry and its own ProgressTimeout;
// if it wedges, IT is struck and canceled, its status goes terminal, and this
// loop returns. Striking the parent instead would abandon every remaining task
// in the window because one of them misbehaved.
func (ts *TaskScheduler) WaitForOperation(ctx context.Context, opID string, onPoll ...func(op *database.OperationV2Row)) *database.OperationV2Row {
	store := ts.deps.Store()
	if store == nil {
		return nil
	}
	ticker := time.NewTicker(ts.pollInterval())
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return nil
		case <-ticker.C:
			row, err := store.GetOperationV2(opID)
			if err != nil || row == nil {
				// Transient DB error, or the row is not visible yet. Keep
				// polling: returning here would report the child as finished
				// and let the caller start the next one alongside it.
				continue
			}
			if isTerminalOpV2Status(row.Status) {
				return row
			}
			for _, fn := range onPoll {
				if fn != nil {
					fn(row)
				}
			}
		}
	}
}

// isTerminalOpV2Status reports whether WaitForOperation has nothing more to
// wait for in this process: state.Props.Settled (completed, failed, canceled,
// or any interrupted* status).
//
// It is Settled rather than the strict state.Props.Terminal so that the wait
// agrees with every other caller of the table. Before 2026-10-10 this was a
// hand-written list (completed, failed, canceled, interrupted_dropped,
// interrupted_quiesced); interrupted_ask and the legacy interrupted_restart /
// bare interrupted now end the wait too. That changes nothing observable:
// interrupted_ask is written only by the boot sweep (resumeAsk) on rows from a
// previous process, and the two legacy spellings are never written to v2 rows,
// so no live wait can be looking at one.
//
// An interrupted row CAN move again in-session, under the same id: a scan
// stand-down release re-queues an interrupted_quiesced scan while the process
// runs (registry/worker.go resumeDroppedScanOnRelease → resumeQuiescedOp →
// ResetOperationV2ForResume). So a maintenance window that stopped waiting on
// a quiesced scan can see that scan come back and run alongside the window's
// next task. The pre-2026-10-10 list had the same behaviour; it is tracked as
// WINDOW-QUIESCED-SCAN-OVERLAP in TODO.md.
func isTerminalOpV2Status(status string) bool {
	return state.IsSettled(status)
}

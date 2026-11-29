// file: internal/scheduler/maintenance.go
// version: 1.25.2
// guid: 7d2e8f4a-c3b1-4a09-8e5f-2d6c0b9a3e71
// last-edited: 2026-10-30

package scheduler

import (
	"context"
	"errors"
	"fmt"
	"maps"
	"slices"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// --- Maintenance Window ---

// MaintenanceCtxKey is a typed context key to avoid string-key collisions.
type MaintenanceCtxKey string

// IgnoreWindowKey is the context key used to bypass the maintenance window check.
const IgnoreWindowKey MaintenanceCtxKey = "ignore_window"

// IsInMaintenanceWindowAt checks if a given hour falls within the configured window.
// Supports midnight-spanning windows (e.g., start=23, end=2).
func IsInMaintenanceWindowAt(hour int) bool {
	// One snapshot: Enabled, WindowStart and WindowEnd must come from the same
	// config generation, or a save that moves the window could be read half
	// old and half new. This runs from the scheduler goroutine while a
	// settings save replaces the whole config under the lock.
	m := config.Snapshot().Maintenance
	if !m.Enabled {
		return false
	}
	start := m.WindowStart
	end := m.WindowEnd

	if start < end {
		return hour >= start && hour < end
	}
	// Midnight spanning: e.g., start=23, end=2 → 23,0,1 are in window
	return hour >= start || hour < end
}

// IsInMaintenanceWindow checks if the current time falls within the configured window.
func IsInMaintenanceWindow() bool {
	return IsInMaintenanceWindowAt(time.Now().Hour())
}

const (
	// MaintenanceWindowDefID is the operation def the nightly window and "Run
	// maintenance now" both enqueue.
	MaintenanceWindowDefID = "maintenance.window"
	// MaintenanceWindowConcurrencyKey is that def's ConcurrencyKey. A queued or
	// running op counts as "maintenance is already running" when its def has
	// this key, whatever id the row was stored under.
	MaintenanceWindowConcurrencyKey = "maintenance.window"

	// maintenanceLastRunSetting is the durable once-a-day claim.
	maintenanceLastRunSetting = "maintenance_window_last_run"
	maintenanceDateLayout     = "2006-01-02"
)

// lastMaintenanceRunValue returns the in-memory last-run time. It is the only
// reader of the field; the writers are setLastMaintenanceRun (and, for the
// field's zero value in tests, a struct literal before the scheduler is shared).
func (ts *TaskScheduler) lastMaintenanceRunValue() time.Time {
	ts.maintStateMu.RLock()
	defer ts.maintStateMu.RUnlock()
	return ts.lastMaintenanceRun
}

func (ts *TaskScheduler) setLastMaintenanceRun(t time.Time) {
	ts.maintStateMu.Lock()
	ts.lastMaintenanceRun = t
	ts.maintStateMu.Unlock()
}

// loadLastMaintenanceRun reads the persisted last-run date from the database.
// It takes maintMu so a claim made before Start (the admin route is reachable
// as soon as the scheduler is stored) is not overwritten by a read that began
// before it.
func (ts *TaskScheduler) loadLastMaintenanceRun() {
	ts.maintMu.Lock()
	defer ts.maintMu.Unlock()
	store := ts.deps.Store()
	if store == nil {
		return
	}
	setting, err := store.GetSetting(maintenanceLastRunSetting)
	if err != nil {
		// Not-found is the normal "never run" answer. Anything else is a failed
		// read: the in-memory date stays as it was (zero on a fresh start), so
		// the nightly checker may start today's pass even if it already ran, and
		// the log has to say why.
		if !errors.Is(err, database.ErrSettingNotFound) {
			schedLog.Warn("Maintenance window: could not read the last-run date; treating it as never run: setting=%s error=%v",
				maintenanceLastRunSetting, err)
		}
		return
	}
	if setting == nil {
		return
	}
	t, err := time.Parse(maintenanceDateLayout, setting.Value)
	if err != nil {
		return // "" (a released claim) and garbage both read as "never run"
	}
	ts.setLastMaintenanceRun(t)
}

// claimMaintenanceDayLocked claims today for the maintenance window: it writes
// the maintenance_window_last_run setting, then sets the in-memory value. The
// caller holds maintMu and enqueues only after this returns nil.
//
// The returned undo puts both back as they were, for a caller whose enqueue
// then failed: the previous persisted value is rewritten (or the row removed
// when there was none), and the previous in-memory value is restored.
//
// If the claim cannot be recorded (the earlier value cannot be read, or the new
// one cannot be written) the answer depends on the caller:
//
//   - tolerateStoreFailure false (the nightly checker): nothing is changed and
//     err says so; the caller must not enqueue, because an enqueue with no
//     durable claim is what lets a restart or a second path run the window
//     again the same day. The next tick retries.
//
//   - tolerateStoreFailure true ("Run maintenance now"): the failure is logged
//     at WARN and the claim is held in memory only, so this process's checker
//     will not also run today. The caller enqueues anyway, as it always did and
//     as an operator pressing the button expects when nothing is active. The
//     returned undo then restores only the in-memory value; nothing was
//     persisted, so there is nothing to undo there.
//
//     Accepted outcome, ruled on by the owner's coordinator: a claim held only
//     in memory is lost on a restart before the checker's next in-window tick,
//     and the checker then claims and runs again. That is one extra pass after
//     a storage failure plus a restart, and it is accepted rather than
//     refused: refusing would leave the button doing nothing during exactly
//     the storage trouble that an operator is likely trying to work through.
func (ts *TaskScheduler) claimMaintenanceDayLocked(store SchedulerStore, tolerateStoreFailure bool) (undo func(), err error) {
	prevMem := ts.lastMaintenanceRunValue()
	now := ts.now().In(ts.zone())

	// persisted is true once the setting holds today's claim; it decides
	// whether undo has anything to rewrite.
	persisted := false
	existed := false
	prevValue := ""

	prevSetting, getErr := store.GetSetting(maintenanceLastRunSetting)
	switch {
	case getErr != nil && !errors.Is(getErr, database.ErrSettingNotFound):
		// The earlier value is unknown, so a write could not be released later.
		err = fmt.Errorf("read %s: %w", maintenanceLastRunSetting, getErr)
	default:
		existed = getErr == nil && prevSetting != nil
		if existed {
			prevValue = prevSetting.Value
		}
		if werr := store.SetSetting(maintenanceLastRunSetting, now.Format(maintenanceDateLayout), "string", false); werr != nil {
			err = fmt.Errorf("write %s: %w", maintenanceLastRunSetting, werr)
		} else {
			persisted = true
		}
	}
	if err != nil {
		if !tolerateStoreFailure {
			return nil, err
		}
		schedLog.Warn("Maintenance window: could not record today's run durably; \"Run maintenance now\" starts it anyway and holds the claim in memory only: setting=%s error=%v",
			maintenanceLastRunSetting, err)
	}
	ts.setLastMaintenanceRun(now)

	return func() {
		if persisted {
			var rerr error
			if existed {
				rerr = store.SetSetting(maintenanceLastRunSetting, prevValue, "string", false)
			} else {
				rerr = store.DeleteSetting(maintenanceLastRunSetting)
			}
			if rerr != nil {
				// The in-memory value is still restored below, so this process
				// retries on its next tick; only a restart before then would read
				// the stale claim and skip the day.
				schedLog.Error("Maintenance window: could not release today's claim after a failed enqueue: setting=%s error=%v",
					maintenanceLastRunSetting, rerr)
			}
		}
		ts.setLastMaintenanceRun(prevMem)
	}, nil
}

// GetLastMaintenanceRunDate returns the last-run date as "2006-01-02", or "" if never run.
func (ts *TaskScheduler) GetLastMaintenanceRunDate() string {
	last := ts.lastMaintenanceRunValue()
	if last.IsZero() {
		return ""
	}
	return last.Format(maintenanceDateLayout)
}

// IsMaintenanceRunning returns true if a maintenance-window operation is active.
//
// Reads the v2 record. It used to scan the newest 20 rows of the legacy
// operations table for type "maintenance-window" at status running/pending —
// which stopped being able to return true the moment the scheduler stopped
// writing those rows. A guard that silently answers "no" forever is worse than
// no guard, because callers keep trusting it.
func (ts *TaskScheduler) IsMaintenanceRunning() bool {
	return ts.hasActiveV2Op(MaintenanceWindowDefID)
}

// hasActiveV2Op reports whether the registry currently has a queued or running
// operation for defID.
//
// ListActiveOperationsV2 is defined as exactly the queued/running set, so there
// is no status list to keep in step here — the previous implementation carried
// its own ("running", "pending") and had already drifted from the v1 vocabulary
// it was matching against.
func (ts *TaskScheduler) hasActiveV2Op(defID string) bool {
	store := ts.deps.Store()
	if store == nil || defID == "" {
		return false
	}
	ops, err := store.ListActiveOperationsV2()
	if err != nil {
		return false
	}
	// Compare canonical IDs: an active row persisted before an op rename keeps
	// its former def_id, and it is still this task's op running.
	canonical := func(id string) string { return id }
	if ts.deps.OpRegistry != nil {
		canonical = ts.deps.OpRegistry.CanonicalDefID
	}
	want := canonical(defID)
	for _, op := range ops {
		if canonical(op.DefID) == want {
			return true
		}
	}
	return false
}

// hasRunToday checks if the maintenance window has already run today.
func (ts *TaskScheduler) hasRunToday() bool {
	today := ts.now().In(ts.zone()).Format(maintenanceDateLayout)
	return ts.lastMaintenanceRunValue().Format(maintenanceDateLayout) == today
}

// IsTaskRunning checks if a task's operation is currently in progress.
func (ts *TaskScheduler) IsTaskRunning(name string) bool {
	return ts.isTaskRunning(name)
}

// taskV2DefIDs maps a scheduled task's name to the v2 operation def it enqueues.
//
// This is the same lookup the old opTypeMap performed against the legacy
// operations table, retargeted at the v2 record. It is not decoration: the
// maintenance window skips a task when isTaskRunning says it is already going,
// and the tasks page renders IsRunning from it.
//
// Only tasks that actually enqueue an operation appear. transcode and
// batch_poller do not — transcode fails by design without a book_id, and
// batch_poller polls an external batch API.
//
// A test asserts this map against what each task's TriggerFn really enqueues, so
// it cannot drift the way opTypeMap did. That one covered 14 of the 24 tasks
// that enqueue an operation; the other 10 — temp_file_cleanup, trash_cleanup,
// archive_sweep, metadata_upgrade, series_normalize, acoustid_online_lookup,
// ai_dedup_batch, cleanup_activity_log, resolve_production_authors,
// library_size_refresh — were absent, and a missing key is indistinguishable
// from "not running". Nothing announces a map entry that was never added.
var taskV2DefIDs = map[string]string{
	"library_scan": "library.scan",
	// Deliberately the SAME def id as library_scan. isTaskRunning keys on the
	// def, so the incremental scan and the weekly full sweep report each
	// other's runs as their own -- which is the answer we want: they share
	// library.scan's ConcurrencyKey, so while either is running the other
	// genuinely cannot start. Giving the sweep its own key here would make it
	// look idle while a scan was in flight, which is the exact defect this map
	// replaced.
	"library_scan_full":           "library.scan",
	"library_organize":            "library.organize",
	"library_size_refresh":        "library.size-refresh",
	"dedup_refresh":               "dedup.author-scan",
	"acoustid_backfill":           "acoustid.backfill",
	"dedup_llm_review":            "dedup.llm-review",
	"label_refinement":            "dedup.label-refinement",
	"series_prune":                "dedup.series-prune",
	"series_normalize":            "dedup.series-normalize",
	"asin_backfill":               "metafetch.asin-backfill",
	"candidate_fetch":             "metadata.candidate-fetch",
	"identification_advance":      "identification.advance",
	"collections_refresh":         "collections.refresh-relative-dynamic",
	"catalog_harvest":             "catalog.harvest-authors",
	"temp_file_cleanup":           "maintenance.temp-file-cleanup",
	"transcode_temp_cleanup":      "maintenance.transcode-temp-cleanup",
	"trash_cleanup":               "maintenance.trash-cleanup",
	"reports_prune":               "maintenance.reports-prune",
	"metadata_upgrade":            "scheduler.metadata-upgrade",
	"author_split_scan":           "maintenance.author-split-scan",
	"db_optimize":                 "maintenance.db-optimize",
	"acoustid_online_lookup":      "acoustid.lookup-online",
	"cleanup_old_backups":         "maintenance.cleanup-old-backups",
	"purge_deleted":               "maintenance.purge-deleted",
	"tombstone_cleanup":           "maintenance.tombstone-cleanup",
	"resolve_production_authors":  "maintenance.resolve-production-authors",
	"metadata_refresh":            "maintenance.metadata-refresh",
	"reconcile_scan":              "reconcile.scan",
	"ai_dedup_batch":              "maintenance.ai-dedup-batch",
	"purge_old_logs":              "maintenance.purge-old-logs",
	"cleanup_activity_log":        "maintenance.cleanup-activity-log",
	"nightly_activity_compaction": "maintenance.nightly-compact-activity-log",
	"ai_journal_prune":            "maintenance.prune-ai-journal",
	"file_integrity_check":        "maintenance.file-integrity-check",
	"orphan_book_files_cleanup":   "maintenance.orphan-book-files-cleanup",
}

// legacyTaskNames is the reverse of taskV2DefIDs: def ID to the TaskDefinition
// name whose durable clock (intervalLastTickKey) a ported op inherits. It is a
// frozen copy on purpose: a port PR deletes its task's taskV2DefIDs entry, and
// the reverse lookup must keep working after that, so RegisterSchedules can
// seed the new schedule from the old clock instead of seeing "never ran".
// library.scan maps to library_scan; library_scan_full shares its def and is
// not a port source (the scan keys stay as they are).
var legacyTaskNames = map[string]string{
	"acoustid.backfill":                        "acoustid_backfill",
	"acoustid.lookup-online":                   "acoustid_online_lookup",
	"collections.refresh-relative-dynamic":     "collections_refresh",
	"catalog.harvest-authors":                  "catalog_harvest",
	"dedup.author-scan":                        "dedup_refresh",
	"dedup.label-refinement":                   "label_refinement",
	"dedup.llm-review":                         "dedup_llm_review",
	"dedup.series-normalize":                   "series_normalize",
	"dedup.series-prune":                       "series_prune",
	"identification.advance":                   "identification_advance",
	"library.organize":                         "library_organize",
	"library.scan":                             "library_scan",
	"library.size-refresh":                     "library_size_refresh",
	"maintenance.ai-dedup-batch":               "ai_dedup_batch",
	"maintenance.author-split-scan":            "author_split_scan",
	"maintenance.cleanup-activity-log":         "cleanup_activity_log",
	"maintenance.cleanup-old-backups":          "cleanup_old_backups",
	"maintenance.db-optimize":                  "db_optimize",
	"maintenance.file-integrity-check":         "file_integrity_check",
	"maintenance.metadata-refresh":             "metadata_refresh",
	"maintenance.nightly-compact-activity-log": "nightly_activity_compaction",
	"maintenance.orphan-book-files-cleanup":    "orphan_book_files_cleanup",
	"maintenance.prune-ai-journal":             "ai_journal_prune",
	"maintenance.purge-deleted":                "purge_deleted",
	"maintenance.purge-old-logs":               "purge_old_logs",
	"maintenance.reports-prune":                "reports_prune",
	"maintenance.resolve-production-authors":   "resolve_production_authors",
	"maintenance.temp-file-cleanup":            "temp_file_cleanup",
	"maintenance.tombstone-cleanup":            "tombstone_cleanup",
	"maintenance.transcode-temp-cleanup":       "transcode_temp_cleanup",
	"maintenance.trash-cleanup":                "trash_cleanup",
	"metadata.candidate-fetch":                 "candidate_fetch",
	"metafetch.asin-backfill":                  "asin_backfill",
	"reconcile.scan":                           "reconcile_scan",
	"scheduler.metadata-upgrade":               "metadata_upgrade",
}

// legacyTaskNameForDef returns the TaskDefinition name that used to drive
// defID, or "" when none did.
func legacyTaskNameForDef(defID string) string { return legacyTaskNames[defID] }

// TaskV2DefIDs returns a copy of the task-name to v2-def-ID map. The
// schedule-has-driver guard in internal/server uses it to ask whether an op that
// declares a cron Schedule has a scheduler task that really enqueues it.
func TaskV2DefIDs() map[string]string {
	out := make(map[string]string, len(taskV2DefIDs))
	maps.Copy(out, taskV2DefIDs)
	return out
}

// taskConcurrencySiblings lists defs that share a task's ConcurrencyKey. While
// one runs, the task cannot start: the dispatcher parks it behind the sibling.
// For the maintenance window that parking is harmful — it waits on each task
// in turn, so cleanup_activity_log queued behind a 6h catch-up compaction
// would stall the whole window until it closed. Reporting the task as running
// makes the window skip it instead; its own 24h interval runs it later.
var taskConcurrencySiblings = map[string][]string{
	"cleanup_activity_log": {"maintenance.nightly-compact-activity-log", "maintenance.compact-activity-log"},
	// maintenance.transcode-temp-cleanup shares temp-file-cleanup's ConcurrencyKey
	// (a separate def, so the registry does not dedupe the two).
	"temp_file_cleanup": {"maintenance.transcode-temp-cleanup"},
}

// isTaskRunning is the internal implementation.
func (ts *TaskScheduler) isTaskRunning(name string) bool {
	defID := taskV2DefIDs[name]
	if defID == "" && ts.v3.has(name) {
		defID = name // a window-scheduled v3 def is named by its def ID
	}
	if ts.hasActiveV2Op(defID) {
		return true
	}
	return slices.ContainsFunc(taskConcurrencySiblings[name], ts.hasActiveV2Op)
}

// MaintenanceWindowOpParams carries parameters to the maintenance.window operation.
type MaintenanceWindowOpParams struct {
	LegacyOpID   string `json:"legacy_op_id"`
	IgnoreWindow bool   `json:"ignore_window"`
}

// MaintenanceRunResult is what RunMaintenanceWindow did.
type MaintenanceRunResult struct {
	// Folded is true when a maintenance.window op was already queued or
	// running, so nothing was enqueued and the fields below describe that op.
	// False means this call enqueued a new one.
	Folded bool
	// OpID is the run id: the active op's id when Folded, the new op's id when
	// this call started one. Status is "queued" for a new op.
	//
	// Since is, for a folded op, its start time or, while it has not started,
	// the time it was queued; SinceField names which ("started_at" or
	// "queued_at"). Both are zero for a new op.
	OpID       string
	Status     string
	Since      time.Time
	SinceField string
}

// activeMaintenanceOp returns the queued or running maintenance.window op, if
// there is one (the earliest, a running one before a queued one).
//
// An op counts when its canonical def id is maintenance.window (a row stored
// before a rename keeps its former id), or when its def's ConcurrencyKey is
// maintenance.window. Params are deliberately not compared: the nightly loop
// and "run now" differ in IgnoreWindow, and the registry only folds an enqueue
// into an active op on byte-identical params, so comparing params here would
// call the same run two runs.
//
// A row that reads "running" with no live handle in this process (a crash
// leftover) or whose run is stopping does not count, the same two skips
// EnqueueOp's own dedupe makes: folding into a run that is not going to
// finish would leave "run now" answering "already running" forever.
func (ts *TaskScheduler) activeMaintenanceOp(store SchedulerStore) (database.OperationV2Row, bool, error) {
	rows, err := store.ListActiveOperationsV2()
	if err != nil {
		return database.OperationV2Row{}, false, fmt.Errorf("list active operations: %w", err)
	}
	reg := ts.deps.OpRegistry
	stopping := map[string]bool{}
	for _, z := range reg.Zombies() {
		stopping[z.OpID] = true
	}
	var best database.OperationV2Row
	var bestSince time.Time
	found := false
	for _, row := range rows {
		match := reg.CanonicalDefID(row.DefID) == MaintenanceWindowDefID
		if !match {
			if def, ok := reg.Def(row.DefID); ok && def.ConcurrencyKey == MaintenanceWindowConcurrencyKey {
				match = true
			}
		}
		if !match {
			continue
		}
		if row.Status == "running" && (!reg.IsRunning(row.ID) || stopping[row.ID]) {
			continue
		}
		since, _ := maintenanceOpSince(row)
		better := !found ||
			(row.Status == "running" && best.Status != "running") ||
			((row.Status == "running") == (best.Status == "running") && since.Before(bestSince))
		if better {
			best, bestSince, found = row, since, true
		}
	}
	return best, found, nil
}

// maintenanceOpSince is the instant a maintenance op is reported as "since":
// StartedAt when it has one, otherwise QueuedAt.
func maintenanceOpSince(row database.OperationV2Row) (time.Time, string) {
	if row.StartedAt != nil && !row.StartedAt.IsZero() {
		return *row.StartedAt, "started_at"
	}
	return row.QueuedAt, "queued_at"
}

// claimAndEnqueueMaintenanceLocked is the one place a maintenance.window op is
// enqueued. The caller holds maintMu, which is what makes the caller's check
// and this enqueue one step: the day is claimed durably first (see
// claimMaintenanceDayLocked), the op is enqueued second, and a failed enqueue
// releases the claim so the next tick can try again.
//
// maintMu is held across EnqueueOp. That is bounded: EnqueueOp does not wait
// for the dispatcher or the startup warmup hold (those act on the queued row
// afterwards), it publishes and pings without blocking, and its only waits are
// the def's admission lock (held for one list and one insert, here and in
// RetryInterrupted) and those two store calls.
//
// tolerateStoreFailure is passed through to claimMaintenanceDayLocked: false
// for the nightly checker (a failed claim write enqueues nothing), true for
// "Run maintenance now" (a failed claim write is logged and the run starts with
// an in-memory claim).
func (ts *TaskScheduler) claimAndEnqueueMaintenanceLocked(store SchedulerStore, ignoreWindow, tolerateStoreFailure bool) (string, error) {
	undo, err := ts.claimMaintenanceDayLocked(store, tolerateStoreFailure)
	if err != nil {
		return "", &maintenanceClaimError{err: err}
	}
	// No legacy operations row. This used to create one and pass its id as
	// LegacyOpID; the op used that id only to tag activity-log entries, and it
	// now takes its own operation id from the reporter instead. 28 of the 44
	// stuck-op cancellations measured over 30 days were maintenance.window.
	opID, err := ts.deps.OpRegistry.EnqueueOp(context.Background(), MaintenanceWindowDefID, MaintenanceWindowOpParams{
		IgnoreWindow: ignoreWindow,
	})
	if err != nil {
		undo()
		return "", fmt.Errorf("failed to enqueue maintenance-window: %w", err)
	}
	return opID, nil
}

// maintenanceClaimError marks a failure to record today's claim: nothing was
// enqueued and nothing was changed.
type maintenanceClaimError struct{ err error }

func (e *maintenanceClaimError) Error() string {
	return "maintenance window not started: could not record today's run: " + e.err.Error()
}
func (e *maintenanceClaimError) Unwrap() error { return e.err }

// maintenancePrerequisites returns the store, or an error when the scheduler
// cannot enqueue the window at all.
func (ts *TaskScheduler) maintenancePrerequisites() (SchedulerStore, error) {
	store := ts.deps.Store()
	if store == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	if ts.deps.OpRegistry == nil {
		return nil, fmt.Errorf("operation registry not initialized")
	}
	return store, nil
}

// runScheduledMaintenance is one tick of the maintenance-window checker: if
// the window is open and today is not yet claimed, claim it and enqueue the
// op, all under maintMu so "run now" cannot slip between the check and the
// enqueue. A failed claim write or enqueue leaves today unclaimed, so the next
// tick (60s) retries; a failed claim write is logged at WARN and nothing is
// enqueued.
func (ts *TaskScheduler) runScheduledMaintenance() {
	ts.maintMu.Lock()
	defer ts.maintMu.Unlock()
	if !IsInMaintenanceWindowAt(ts.now().In(ts.zone()).Hour()) || ts.hasRunToday() {
		return
	}
	store, err := ts.maintenancePrerequisites()
	if err != nil {
		schedLog.Warn("Maintenance window failed: error=%v", err)
		return
	}
	schedLog.Info("Maintenance window open — starting maintenance run")
	if _, err := ts.claimAndEnqueueMaintenanceLocked(store, false, false); err != nil {
		schedLog.Warn("Maintenance window failed; will retry on the next tick: error=%v", err)
	}
}

// RunMaintenanceWindow is "Run maintenance now": it enqueues the
// maintenance-window operation via the v2 registry, unless one is already
// queued or running, in which case it enqueues nothing and says so (the result
// carries that op's id and since-time). IgnoreWindowKey in ctx makes the run
// ignore the configured hours.
//
// Starting also marks today as run, so the nightly checker does not start a
// second pass later the same day. The check for an active op, the claim and
// the enqueue happen under maintMu, the lock the nightly checker takes for its
// own check-claim-enqueue.
func (ts *TaskScheduler) RunMaintenanceWindow(ctx context.Context) (MaintenanceRunResult, error) {
	store, err := ts.maintenancePrerequisites()
	if err != nil {
		return MaintenanceRunResult{}, err
	}
	ts.maintMu.Lock()
	defer ts.maintMu.Unlock()
	active, found, err := ts.activeMaintenanceOp(store)
	if err != nil {
		return MaintenanceRunResult{}, fmt.Errorf("cannot tell whether maintenance is already running: %w", err)
	}
	if found {
		since, field := maintenanceOpSince(active)
		return MaintenanceRunResult{
			Folded: true, OpID: active.ID, Status: active.Status, Since: since, SinceField: field,
		}, nil
	}
	opID, err := ts.claimAndEnqueueMaintenanceLocked(store, ctx.Value(IgnoreWindowKey) != nil, true)
	if err != nil {
		return MaintenanceRunResult{}, err
	}
	return MaintenanceRunResult{OpID: opID, Status: "queued"}, nil
}

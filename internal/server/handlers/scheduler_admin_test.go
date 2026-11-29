// file: internal/server/handlers/scheduler_admin_test.go
// version: 1.3.2
// guid: 5b86925c-8469-4216-83f5-c7733c9ff488
// last-edited: 2026-11-09

// Unit tests for the task-scheduler and maintenance-window HTTP handlers,
// moved verbatim (renamed to the SchedulerHandler receiver and its own
// newTestSchedulerHandler/run helpers) from
// internal/server/handlers/operations/handler_test.go when TODO.md's
// scheduler-config item split these six routes off operations.Handler. The
// scheduler dep uses the generated handlersmocks.MockScheduler; config writes
// go through config.MutateChecked, so the handler holds no store.

package handlers_test

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/scheduler"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	handlersmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/mocks"
	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"
)

// --- helpers ---

func newTestSchedulerHandler(t *testing.T) (*handlers.SchedulerHandler, *handlersmocks.MockScheduler) {
	t.Helper()
	gin.SetMode(gin.TestMode)
	sched := handlersmocks.NewMockScheduler(t)

	h := handlers.NewSchedulerHandler(func() handlers.Scheduler { return sched })
	return h, sched
}

// run wires a single route and serves one request, returning the recorder.
func run(method, routePath, reqPath string, body []byte, register func(r *gin.Engine)) *httptest.ResponseRecorder {
	r := gin.New()
	register(r)
	var rdr *bytes.Reader
	if body != nil {
		rdr = bytes.NewReader(body)
	} else {
		rdr = bytes.NewReader(nil)
	}
	req := httptest.NewRequest(method, reqPath, rdr)
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	w := httptest.NewRecorder()
	r.ServeHTTP(w, req)
	return w
}

// --- ListTasks ---

func TestListTasks_Success(t *testing.T) {
	h, sched := newTestSchedulerHandler(t)
	sched.EXPECT().ListTasks().Return([]scheduler.TaskInfo{{Name: "dedup_refresh"}})
	w := run(http.MethodGet, "/tasks", "/tasks", nil, func(r *gin.Engine) {
		r.GET("/tasks", h.ListTasks)
	})
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestListTasks_NilScheduler(t *testing.T) {
	gin.SetMode(gin.TestMode)
	h := handlers.NewSchedulerHandler(nil)
	w := run(http.MethodGet, "/tasks", "/tasks", nil, func(r *gin.Engine) {
		r.GET("/tasks", h.ListTasks)
	})
	assert.Equal(t, http.StatusInternalServerError, w.Code)
}

// --- RunTask ---

func TestRunTask_UnknownName(t *testing.T) {
	h, sched := newTestSchedulerHandler(t)
	sched.EXPECT().RunTaskManual("bogus").Return(nil, errors.New("unknown task"))
	w := run(http.MethodPost, "/tasks/:name/run", "/tasks/bogus/run", nil, func(r *gin.Engine) {
		r.POST("/tasks/:name/run", h.RunTask)
	})
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestRunTask_Success(t *testing.T) {
	h, sched := newTestSchedulerHandler(t)
	sched.EXPECT().RunTaskManual("dedup_refresh").Return(&database.Operation{ID: "op-1"}, nil)
	w := run(http.MethodPost, "/tasks/:name/run", "/tasks/dedup_refresh/run", nil, func(r *gin.Engine) {
		r.POST("/tasks/:name/run", h.RunTask)
	})
	assert.Equal(t, http.StatusAccepted, w.Code)
}

// --- UpdateTaskConfig ---

func TestUpdateTaskConfig_KnownTask(t *testing.T) {
	h, _ := newTestSchedulerHandler(t)
	enabled := true
	body, _ := json.Marshal(map[string]any{"enabled": enabled})
	w := run(http.MethodPut, "/tasks/:name", "/tasks/dedup_refresh", body, func(r *gin.Engine) {
		r.PUT("/tasks/:name", h.UpdateTaskConfig)
	})
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestUpdateTaskConfig_UnknownTask(t *testing.T) {
	h, _ := newTestSchedulerHandler(t)
	body, _ := json.Marshal(map[string]any{"enabled": true})
	w := run(http.MethodPut, "/tasks/:name", "/tasks/not_a_task", body, func(r *gin.Engine) {
		r.PUT("/tasks/:name", h.UpdateTaskConfig)
	})
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// --- RunMaintenanceWindowNow ---

func runMaintenanceNow(h *handlers.SchedulerHandler) *httptest.ResponseRecorder {
	return run(http.MethodPost, "/maintenance-window/run", "/maintenance-window/run", nil, func(r *gin.Engine) {
		r.POST("/maintenance-window/run", h.RunMaintenanceWindowNow)
	})
}

func TestRunMaintenanceWindowNow_Triggers(t *testing.T) {
	h, sched := newTestSchedulerHandler(t)
	sched.EXPECT().RunMaintenanceWindow(mock.Anything).Return(scheduler.MaintenanceRunResult{OpID: "op-bane", Status: "queued"}, nil)
	w := runMaintenanceNow(h)
	assert.Equal(t, http.StatusAccepted, w.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	data := resp["data"].(map[string]any)
	assert.Equal(t, "maintenance window triggered", data["message"])
	assert.Equal(t, false, data["folded"])
	assert.Equal(t, "op-bane", data["run_id"], "a start names the run it enqueued")
	assert.NotContains(t, data, "since", "a start has no earlier run to date")
}

// An already-active maintenance run is not started twice: the answer keeps the
// start's 202 (the cutover oracle compares status classes), says folded: true,
// carries the active run's id, and names when it began and which field that
// came from.
func TestRunMaintenanceWindowNow_FoldsIntoActiveRun(t *testing.T) {
	for _, tc := range []struct {
		field, verb string
	}{{"started_at", "started"}, {"queued_at", "queued"}} {
		t.Run(tc.field, func(t *testing.T) {
			h, sched := newTestSchedulerHandler(t)
			since := time.Date(2030, 3, 7, 2, 5, 0, 0, time.UTC)
			sched.EXPECT().RunMaintenanceWindow(mock.Anything).Return(scheduler.MaintenanceRunResult{
				Folded: true, OpID: "op-joker", Status: "running", Since: since, SinceField: tc.field,
			}, nil)
			w := runMaintenanceNow(h)
			assert.Equal(t, http.StatusAccepted, w.Code)
			var resp map[string]any
			require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
			data := resp["data"].(map[string]any)
			assert.Equal(t, "maintenance is already running; "+tc.verb+" at 2030-03-07T02:05:00Z", data["message"])
			assert.Equal(t, true, data["folded"])
			assert.Equal(t, "op-joker", data["run_id"])
			assert.Equal(t, tc.field, data["since_field"])
		})
	}
}

func TestRunMaintenanceWindowNow_ErrorIs500(t *testing.T) {
	h, sched := newTestSchedulerHandler(t)
	sched.EXPECT().RunMaintenanceWindow(mock.Anything).Return(scheduler.MaintenanceRunResult{}, errors.New("riddler"))
	assert.Equal(t, http.StatusInternalServerError, runMaintenanceNow(h).Code)
}

// --- GetMaintenanceWindowStatus ---

func TestGetMaintenanceWindowStatus_RunningState(t *testing.T) {
	h, sched := newTestSchedulerHandler(t)
	sched.EXPECT().GetLastMaintenanceRunDate().Return("2026-06-01")
	sched.EXPECT().IsMaintenanceRunning().Return(true)
	w := run(http.MethodGet, "/maintenance-window/status", "/maintenance-window/status", nil, func(r *gin.Engine) {
		r.GET("/maintenance-window/status", h.GetMaintenanceWindowStatus)
	})
	assert.Equal(t, http.StatusOK, w.Code)
	var resp map[string]any
	require.NoError(t, json.Unmarshal(w.Body.Bytes(), &resp))
	data := resp["data"].(map[string]any)
	assert.Equal(t, true, data["currently_running"])
	assert.NotEmpty(t, data["next_run_estimate"])
}

// --- UpdateMaintenanceWindowConfig ---

func TestUpdateMaintenanceWindowConfig_Valid(t *testing.T) {
	h, _ := newTestSchedulerHandler(t)
	body, _ := json.Marshal(map[string]any{"enabled": true, "window_start": 3, "window_end": 5})
	w := run(http.MethodPut, "/maintenance-window/config", "/maintenance-window/config", body, func(r *gin.Engine) {
		r.PUT("/maintenance-window/config", h.UpdateMaintenanceWindowConfig)
	})
	assert.Equal(t, http.StatusOK, w.Code)
}

func TestUpdateMaintenanceWindowConfig_InvalidHour(t *testing.T) {
	h, _ := newTestSchedulerHandler(t)
	body, _ := json.Marshal(map[string]any{"enabled": true, "window_start": 24, "window_end": 5})
	w := run(http.MethodPut, "/maintenance-window/config", "/maintenance-window/config", body, func(r *gin.Engine) {
		r.PUT("/maintenance-window/config", h.UpdateMaintenanceWindowConfig)
	})
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

// --- UpdateTaskConfig: field bindings ---
//
// The tables below are deliberately a SECOND, independently written statement
// of what bindingForTask encodes. That redundancy is the point: a binding table
// with one mis-pointed field writes the wrong setting and still answers 200, so
// only a separately authored claim about where each field must land can catch
// it. Asserting the response code alone would pass for every mis-pointing.

// taskBoolField is one (task, body field) pair whose write must show up in the
// config value read by get.
type taskBoolField struct {
	task  string
	field string
	get   func() bool
}

// taskIntField is the same for the integer-valued body field.
type taskIntField struct {
	task  string
	field string
	get   func() int
}

// acceptedBoolFields lists every boolean knob a task really has, paired with
// the config value the scheduler's TaskDefinition reads for that trigger
// (internal/scheduler/tasks.go).
func acceptedBoolFields() []taskBoolField {
	return []taskBoolField{
		{"dedup_refresh", "enabled", func() bool { return config.Get().Scheduled.DedupRefresh.Enabled }},
		{"dedup_refresh", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.DedupRefresh }},
		{"author_split_scan", "enabled", func() bool { return config.Get().Scheduled.AuthorSplit.Enabled }},
		{"author_split_scan", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.AuthorSplit }},
		{"db_optimize", "enabled", func() bool { return config.Get().Scheduled.DbOptimize.Enabled }},
		{"db_optimize", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.DbOptimize }},
		{"metadata_refresh", "enabled", func() bool { return config.Get().Scheduled.MetadataRefresh.Enabled }},
		{"metadata_refresh", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.MetadataRefresh }},
		{"series_prune", "enabled", func() bool { return config.Get().Scheduled.SeriesPrune.Enabled }},
		{"series_prune", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.SeriesPrune }},
		// library_scan's first three bound only after 2026-08-16; before that the
		// case wired the maintenance-window flag alone and dropped the rest.
		{"library_scan", "enabled", func() bool { return config.Get().Scheduled.LibraryScan.Enabled }},
		{"library_scan", "run_on_startup", func() bool { return config.Get().ScanOnStartup }},
		{"library_scan", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.LibraryScan }},
		{"reconcile_scan", "enabled", func() bool { return config.Get().Scheduled.Reconcile.Enabled }},
		{"reconcile_scan", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.Reconcile }},
		{"purge_deleted", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.PurgeDeleted }},
		{"purge_old_logs", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.PurgeOldLogs }},
		{"tombstone_cleanup", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.TombstoneCleanup }},
		{"library_organize", "run_in_maintenance_window", func() bool { return config.Get().Maintenance.LibraryOrganize }},
	}
}

func acceptedIntFields() []taskIntField {
	return []taskIntField{
		{"dedup_refresh", "interval_minutes", func() int { return config.Get().Scheduled.DedupRefresh.Interval }},
		{"author_split_scan", "interval_minutes", func() int { return config.Get().Scheduled.AuthorSplit.Interval }},
		{"db_optimize", "interval_minutes", func() int { return config.Get().Scheduled.DbOptimize.Interval }},
		{"metadata_refresh", "interval_minutes", func() int { return config.Get().Scheduled.MetadataRefresh.Interval }},
		{"series_prune", "interval_minutes", func() int { return config.Get().Scheduled.SeriesPrune.Interval }},
		{"library_scan", "interval_minutes", func() int { return config.Get().Scheduled.LibraryScan.Interval }},
		{"reconcile_scan", "interval_minutes", func() int { return config.Get().Scheduled.Reconcile.Interval }},
		{"metadata_upgrade", "interval_minutes", func() int { return config.Get().Scheduled.MetadataUpgrade.Interval }},
		{"asin_backfill", "interval_minutes", func() int { return config.Get().Scheduled.ASINBackfill.Interval }},
	}
}

// rejectedFields lists (task, field) pairs the task genuinely cannot apply,
// either because the scheduler hardcodes that trigger or because the real knob
// is a different config key. Each of these used to answer 200 and drop the
// write.
func rejectedFields() []struct{ task, field string } {
	return []struct{ task, field string }{
		{"purge_deleted", "enabled"},
		{"purge_deleted", "interval_minutes"},
		{"purge_deleted", "run_on_startup"},
		{"purge_old_logs", "enabled"},
		{"purge_old_logs", "interval_minutes"},
		{"purge_old_logs", "run_on_startup"},
		{"tombstone_cleanup", "enabled"},
		{"tombstone_cleanup", "interval_minutes"},
		{"tombstone_cleanup", "run_on_startup"},
		{"library_organize", "enabled"},
		{"library_organize", "interval_minutes"},
		{"library_organize", "run_on_startup"},
		{"metadata_upgrade", "enabled"},
		{"metadata_upgrade", "run_in_maintenance_window"},
		// run on start is no longer a setting (core's schedule value has no
		// such field), and the full sweep's due-check is fixed.
		{"metadata_upgrade", "run_on_startup"},
		{"dedup_refresh", "run_on_startup"},
		{"author_split_scan", "run_on_startup"},
		{"db_optimize", "run_on_startup"},
		{"metadata_refresh", "run_on_startup"},
		{"series_prune", "run_on_startup"},
		{"reconcile_scan", "run_on_startup"},
		{"library_scan_full", "interval_minutes"},
		{"asin_backfill", "enabled"},
		{"asin_backfill", "run_on_startup"},
		{"asin_backfill", "run_in_maintenance_window"},
	}
}

// putTaskConfig issues PUT /tasks/<task> with a single-field body, matching how
// MaintenanceTab.tsx sends these — one field per request, never a merged body.
func putTaskConfig(t *testing.T, task, field string, value any) *httptest.ResponseRecorder {
	t.Helper()
	h, _ := newTestSchedulerHandler(t)
	body, err := json.Marshal(map[string]any{field: value})
	require.NoError(t, err)
	return run(http.MethodPut, "/tasks/:name", "/tasks/"+task, body, func(r *gin.Engine) {
		r.PUT("/tasks/:name", h.UpdateTaskConfig)
	})
}

// restoreAppConfig snapshots the package-level config so a subtest's write does
// not leak into its siblings.
func restoreAppConfig(t *testing.T) {
	t.Helper()
	saved := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(saved) })
}

func TestUpdateTaskConfig_AcceptedFieldsActuallyApply(t *testing.T) {
	for _, tc := range acceptedBoolFields() {
		t.Run(tc.task+"/"+tc.field, func(t *testing.T) {
			restoreAppConfig(t)
			// Send the opposite of whatever is configured now, so the assertion
			// cannot pass by coincidence on a value that was already correct.
			want := !tc.get()
			w := putTaskConfig(t, tc.task, tc.field, want)
			require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			require.Equal(t, want, tc.get(),
				"PUT /tasks/%s {%q} answered 200 but the config value it names did not change",
				tc.task, tc.field)
		})
	}
	for _, tc := range acceptedIntFields() {
		t.Run(tc.task+"/"+tc.field, func(t *testing.T) {
			restoreAppConfig(t)
			want := tc.get() + 7
			w := putTaskConfig(t, tc.task, tc.field, want)
			require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			require.Equal(t, want, tc.get(),
				"PUT /tasks/%s {%q} answered 200 but the config value it names did not change",
				tc.task, tc.field)
		})
	}
}

func TestUpdateTaskConfig_UnsettableFieldsAreRejected(t *testing.T) {
	for _, tc := range rejectedFields() {
		t.Run(tc.task+"/"+tc.field, func(t *testing.T) {
			restoreAppConfig(t)
			var value any = true
			if tc.field == "interval_minutes" {
				value = 42
			}
			w := putTaskConfig(t, tc.task, tc.field, value)
			require.Equal(t, http.StatusBadRequest, w.Code,
				"PUT /tasks/%s {%q} cannot be applied, so it must not report success; body: %s",
				tc.task, tc.field, w.Body.String())
			// The error has to name the field the caller sent, otherwise it is
			// not actionable.
			require.Contains(t, w.Body.String(), tc.field)
		})
	}
}

// TestUpdateTaskConfig_PurgeDeletedEnabledNamesTheRealKey pins the specific
// production incident: the purge could not be turned off through this endpoint,
// and the 200 gave no clue that purge_soft_deleted_after_days was the real
// switch.
func TestUpdateTaskConfig_PurgeDeletedEnabledNamesTheRealKey(t *testing.T) {
	restoreAppConfig(t)
	w := putTaskConfig(t, "purge_deleted", "enabled", false)
	require.Equal(t, http.StatusBadRequest, w.Code)
	require.Contains(t, w.Body.String(), "purge_soft_deleted_after_days")
	require.Contains(t, w.Body.String(), "run_in_maintenance_window",
		"the error should list what the task does accept")
}

// schedulerView reports what the real scheduler says about a task, computed
// through the actual TaskDefinition getters in internal/scheduler/tasks.go.
//
// The sibling tests above assert that a PUT changed the config FIELD the
// binding points at. That is necessary but not sufficient: a getter may OR its
// field with something else, in which case the field changes and the value the
// scheduler acts on does not. library_scan's IsEnabled does exactly that with
// the legacy scan_on_startup key. Asserting through ListTasks closes the gap by
// checking the value the caller can actually observe rather than the write.
func schedulerView(t *testing.T, name string) (scheduler.TaskInfo, bool) {
	t.Helper()
	ts := scheduler.NewTaskScheduler(scheduler.SchedulerDeps{
		Store:               func() scheduler.SchedulerStore { return nil },
		HasMetadataFetchSvc: func() bool { return false },
		HasActivitySvc:      func() bool { return false },
		HasBatchPoller:      func() bool { return false },
	})
	for _, info := range ts.ListTasks() {
		if info.Name == name {
			return info, true
		}
	}
	return scheduler.TaskInfo{}, false
}

func TestUpdateTaskConfig_SchedulerReportsTheAppliedValue(t *testing.T) {
	for _, tc := range acceptedBoolFields() {
		t.Run(tc.task+"/"+tc.field, func(t *testing.T) {
			restoreAppConfig(t)
			before, ok := schedulerView(t, tc.task)
			if !ok {
				t.Skipf("%s is not a registered scheduler task", tc.task)
			}
			read := func(info scheduler.TaskInfo) bool {
				switch tc.field {
				case "enabled":
					return info.Enabled
				case "run_on_startup":
					return info.RunOnStartup
				case "run_in_maintenance_window":
					return info.RunInMaintenanceWindow
				}
				t.Fatalf("unhandled field %q", tc.field)
				return false
			}
			want := !read(before)
			w := putTaskConfig(t, tc.task, tc.field, want)
			require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
			after, ok := schedulerView(t, tc.task)
			require.True(t, ok)
			require.Equal(t, want, read(after),
				"PUT /tasks/%s {%q: %v} answered 200 but the scheduler still reports %v",
				tc.task, tc.field, want, read(after))
		})
	}
}

// TestUpdateTaskConfig_LibraryScanEnabledNamesScanOnStartup pins the masking
// this endpoint used to have: a PUT wrote Scheduled.LibraryScan.Enabled=false,
// answered 200, and IsEnabled() stayed true because it ORs in scan_on_startup.
// The write is refused while that key is set, naming it, and works once the
// startup run is off.
func TestUpdateTaskConfig_LibraryScanEnabledNamesScanOnStartup(t *testing.T) {
	restoreAppConfig(t)
	config.SetForTest(func(c *config.Config) {
		c.ScanOnStartup = true
		c.Scheduled.LibraryScan.Enabled = true
	})

	before, ok := schedulerView(t, "library_scan")
	require.True(t, ok)
	require.True(t, before.Enabled, "precondition: the task should start enabled")

	w := putTaskConfig(t, "library_scan", "enabled", false)
	require.Equal(t, http.StatusBadRequest, w.Code, "body: %s", w.Body.String())
	require.Contains(t, w.Body.String(), "scan_on_startup")
	still, _ := schedulerView(t, "library_scan")
	require.True(t, still.Enabled, "a refused write must change nothing")

	require.Equal(t, http.StatusOK, putTaskConfig(t, "library_scan", "run_on_startup", false).Code)
	w = putTaskConfig(t, "library_scan", "enabled", false)
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	after, ok := schedulerView(t, "library_scan")
	require.True(t, ok)
	require.False(t, after.Enabled,
		"disabling library_scan must actually disable it, not be masked by scan_on_startup")
}

// The fold must not over-reach: turning OFF the startup run is not a request to
// disable the task, so IsEnabled has to survive it.
func TestUpdateTaskConfig_LibraryScanRunOnStartupOffKeepsTaskEnabled(t *testing.T) {
	restoreAppConfig(t)
	config.SetForTest(func(c *config.Config) {
		c.ScanOnStartup = true
		c.Scheduled.LibraryScan.Enabled = false
	})

	w := putTaskConfig(t, "library_scan", "run_on_startup", false)
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())

	after, ok := schedulerView(t, "library_scan")
	require.True(t, ok)
	require.False(t, after.RunOnStartup, "run_on_startup=false must take effect")
	require.True(t, after.Enabled,
		"clearing the startup run must not silently disable the task; scan_on_startup had it enabled")
}

// The exact command the owner will send (2026-09-27): interval_minutes alone
// schedules metadata_upgrade on its own interval, with no enabled switch and
// no maintenance window involved, and 0 turns it off again.
func TestUpdateTaskConfig_MetadataUpgradeIntervalAloneSchedulesIt(t *testing.T) {
	restoreAppConfig(t)
	// Production has both off; the task must be schedulable without either.
	config.SetForTest(func(c *config.Config) {
		c.Maintenance.Enabled = false
		c.Maintenance.MetadataRefresh = false
	})
	view := func() scheduler.TaskInfo {
		t.Helper()
		ts := scheduler.NewTaskScheduler(scheduler.SchedulerDeps{
			Store:               func() scheduler.SchedulerStore { return nil },
			HasMetadataFetchSvc: func() bool { return true },
			HasActivitySvc:      func() bool { return false },
			HasBatchPoller:      func() bool { return false },
		})
		task, ok := ts.GetTask("metadata_upgrade")
		require.True(t, ok)
		info := scheduler.TaskInfo{
			Enabled:                task.IsEnabled(),
			IntervalMinutes:        int(task.GetInterval() / time.Minute),
			RunInMaintenanceWindow: task.RunInMaintenanceWindow(),
		}
		return info
	}

	before := view()
	require.False(t, before.Enabled, "ships unscheduled")
	require.Zero(t, before.IntervalMinutes)

	w := putTaskConfig(t, "metadata_upgrade", "interval_minutes", 1440)
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	after := view()
	require.True(t, after.Enabled, "interval_minutes alone must schedule the task")
	require.Equal(t, 1440, after.IntervalMinutes)
	require.False(t, after.RunInMaintenanceWindow, "it runs on its own interval, not in the window")

	w = putTaskConfig(t, "metadata_upgrade", "interval_minutes", 0)
	require.Equal(t, http.StatusOK, w.Code, "body: %s", w.Body.String())
	require.False(t, view().Enabled, "interval 0 turns it off")
}

// --- the writers go through the Facade, and its refusal is an answer ---

// refusingFacade is a config.Facade whose Mutate is answered as the Engine does for
// a change it will not store.
type refusingFacade struct {
	err     error
	mutated int
}

func (f *refusingFacade) Snapshot() config.Config { return config.Config{} }
func (f *refusingFacade) Generation() uint64      { return 0 }
func (f *refusingFacade) Mutate(fn func(*config.Config)) error {
	f.mutated++
	var c config.Config
	fn(&c)
	return f.err
}
func (f *refusingFacade) Locks() map[string]string { return nil }
func (f *refusingFacade) View() config.View        { return config.View{Keys: []config.KeyView{}} }
func (f *refusingFacade) Update(context.Context, config.Actor, config.Update) (config.UpdateResult, error) {
	return config.UpdateResult{}, nil
}

// TestSchedulerWriters_FacadeRefusalIsNot200: with the Facade installed a refused
// change answers 500 naming it (the handler holds no store, so nothing else can
// be written). Before this, the handler
// called Mutate (the refusal only logged), answered 200, and saved the whole flat
// Config, which the projection fills with every drained secret in plaintext.
func TestSchedulerWriters_FacadeRefusalIsNot200(t *testing.T) {
	cases := []struct {
		name, method, route, path, want string
		body                            map[string]any
		register                        func(h *handlers.SchedulerHandler) func(r *gin.Engine)
	}{
		{"task config", http.MethodPut, "/tasks/:name", "/tasks/dedup_refresh", "alfred refuses", map[string]any{"enabled": true},
			func(h *handlers.SchedulerHandler) func(r *gin.Engine) {
				return func(r *gin.Engine) { r.PUT("/tasks/:name", h.UpdateTaskConfig) }
			}},
		{"maintenance window", http.MethodPut, "/maintenance-window/config", "/maintenance-window/config", "failed to save maintenance window config",
			map[string]any{"enabled": true, "window_start": 3, "window_end": 5},
			func(h *handlers.SchedulerHandler) func(r *gin.Engine) {
				return func(r *gin.Engine) { r.PUT("/maintenance-window/config", h.UpdateMaintenanceWindowConfig) }
			}},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			h, _ := newTestSchedulerHandler(t)
			prev := config.Install(&refusingFacade{err: errors.New("config: alfred refuses")})
			t.Cleanup(func() { config.Install(prev) })
			body, _ := json.Marshal(c.body)
			w := run(c.method, c.route, c.path, body, c.register(h))
			assert.Equal(t, http.StatusInternalServerError, w.Code, w.Body.String())
			assert.Contains(t, w.Body.String(), c.want)
		})
	}
}

// TestSchedulerWriters_FacadeAcceptedWriteTouchesNoBlob: an accepted change is 200
// and the settings store is not written beside the Facade.
func TestSchedulerWriters_FacadeAcceptedWriteTouchesNoBlob(t *testing.T) {
	h, _ := newTestSchedulerHandler(t)
	f := &refusingFacade{}
	prev := config.Install(f)
	t.Cleanup(func() { config.Install(prev) })
	body, _ := json.Marshal(map[string]any{"enabled": true, "window_start": 3, "window_end": 5})
	w := run(http.MethodPut, "/maintenance-window/config", "/maintenance-window/config", body, func(r *gin.Engine) {
		r.PUT("/maintenance-window/config", h.UpdateMaintenanceWindowConfig)
	})
	assert.Equal(t, http.StatusOK, w.Code, w.Body.String())
	assert.Equal(t, 1, f.mutated)
}

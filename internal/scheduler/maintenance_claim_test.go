// file: internal/scheduler/maintenance_claim_test.go
// version: 1.0.0
// guid: 0b1d6c52-7e9a-4f3b-a8c4-5d2e91f7a630
// last-edited: 2026-11-28

// The maintenance window has two entry points that both end in an enqueue of
// maintenance.window: the nightly checker inside Start, and "Run maintenance
// now". These tests drive both against one scheduler. This file does not
// compile against the old code (it uses MaintenanceWindowDefID and
// res.Folded); the old-code proof used an adapted copy, see the PR body.
// maintenance_claim_release_test.go holds the cells that need the new
// internals.
//
// The concurrent-claim cell in the release file and the shape of the fixture
// (settingsStore-style fake, testRegistry-style registry, counting inserted
// rows) are adapted from F4-08's fbdd1d373.

package scheduler

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/falkcorp/audiobook-organizer/internal/opreport"
	"log/slog"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	dbmocks "github.com/falkcorp/audiobook-organizer/internal/books/store/mocks"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

const claimTestSetting = "maintenance_window_last_run"

// claimFixture is a scheduler over a fake settings/operations store whose
// failures and blocking points a test controls.
type claimFixture struct {
	t     *testing.T
	clk   *fakeClock
	ts    *TaskScheduler
	store *dbmocks.MockStore

	mu       sync.Mutex
	settings map[string]string
	inserted []database.OperationV2Row
	extra    []database.OperationV2Row // active rows the test seeds

	failInsert     atomic.Bool
	failSetSetting atomic.Bool
	failGetSetting atomic.Bool
	// failDeleteSetting and failSetValue fail the two writes a claim's undo
	// makes: the row delete (no earlier claim) and the rewrite of the earlier
	// value (failSetValue holds that value). Neither affects the claim write
	// itself, which writes today's date.
	failDeleteSetting atomic.Bool
	failSetValue      atomic.Pointer[string]
	onFirstSetSetter  func() // called once, before the first SetSetting is applied

	// holdRun, when set before the registry starts, makes maintenance.window's
	// Run block on it (ignoring its context); runStarted receives once per run.
	holdRun    chan struct{}
	runStarted chan struct{}
	setOnce    sync.Once
}

// inWindowAt is a 02:00 UTC instant; the window is 1-4.
var inWindowAt = time.Date(2030, 3, 7, 2, 0, 0, 0, time.UTC)

func newClaimFixture(t *testing.T) *claimFixture {
	t.Helper()
	restore := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(restore) })
	config.SetForTest(func(c *config.Config) {
		c.Maintenance.Enabled = true
		c.Maintenance.WindowStart = 1
		c.Maintenance.WindowEnd = 4
	})

	f := &claimFixture{t: t, clk: newFakeClock(inWindowAt), settings: map[string]string{}}
	store := dbmocks.NewMockStore(t)
	f.store = store
	store.EXPECT().GetSetting(mock.Anything).RunAndReturn(func(key string) (*database.Setting, error) {
		if f.failGetSetting.Load() {
			return nil, errors.New("pebble: read refused")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		v, ok := f.settings[key]
		if !ok {
			return nil, database.ErrSettingNotFound
		}
		return &database.Setting{Key: key, Value: v, Type: "string"}, nil
	}).Maybe()
	store.EXPECT().SetSetting(mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(key, value, _ string, _ bool) error {
			if hook := f.onFirstSetSetter; hook != nil {
				f.setOnce.Do(hook)
			}
			if f.failSetSetting.Load() {
				return errors.New("pebble: write refused")
			}
			if refused := f.failSetValue.Load(); refused != nil && *refused == value {
				return errors.New("pebble: restore write refused")
			}
			f.mu.Lock()
			defer f.mu.Unlock()
			f.settings[key] = value
			return nil
		}).Maybe()
	store.EXPECT().DeleteSetting(mock.Anything).RunAndReturn(func(key string) error {
		if f.failDeleteSetting.Load() {
			return errors.New("pebble: delete refused")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		delete(f.settings, key)
		return nil
	}).Maybe()
	store.EXPECT().UpsertOpDefinitionV2(mock.Anything).Return(nil).Maybe()
	store.EXPECT().InsertOperationV2(mock.Anything).RunAndReturn(func(row database.OperationV2Row) error {
		if f.failInsert.Load() {
			return errors.New("pebble: insert refused")
		}
		f.mu.Lock()
		defer f.mu.Unlock()
		f.inserted = append(f.inserted, row)
		return nil
	}).Maybe()
	store.EXPECT().ListActiveOperationsV2().RunAndReturn(func() ([]database.OperationV2Row, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		out := append([]database.OperationV2Row(nil), f.inserted...)
		return append(out, f.extra...), nil
	}).Maybe()
	store.EXPECT().GetOperationV2(mock.Anything).RunAndReturn(func(id string) (*database.OperationV2Row, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		for i := range f.inserted {
			if f.inserted[i].ID == id {
				row := f.inserted[i]
				return &row, nil
			}
		}
		return nil, nil
	}).Maybe()
	store.EXPECT().GetDepRev(mock.Anything).Return(0, nil).Maybe()

	// AbandonGrace is short so a run that ignores its cancel becomes a zombie
	// within the test's own time. The registry is only started by the cell that
	// needs a live run (f.startRegistry); every other cell uses queued rows.
	reg := opsregistry.NewWithOptions(store, slog.New(slog.DiscardHandler), 1,
		opsregistry.Options{AbandonGrace: 50 * time.Millisecond})
	noop := func(context.Context, json.RawMessage, opreport.Reporter) error { return nil }
	// maintenance.window's Run: returns at once unless a cell set holdRun, in
	// which case it reports that it started and then ignores its context until
	// holdRun closes.
	windowRun := func(context.Context, json.RawMessage, opreport.Reporter) error {
		if f.holdRun != nil {
			f.runStarted <- struct{}{}
			<-f.holdRun
		}
		return nil
	}
	// The prod def's shape: ConcurrencyKey set, so the registry's own dedupe
	// (identical params only) is in play exactly as in prod.
	require.NoError(t, reg.RegisterOp(opsregistry.OperationDef{
		ID: MaintenanceWindowDefID, Plugin: "maintenance", ResumePolicy: opsregistry.ResumeDrop,
		Liveness: opsregistry.LivenessManual, ConcurrencyKey: MaintenanceWindowConcurrencyKey,
		FormerIDs: []string{"maintenance.nightly"}, Run: windowRun,
	}))
	// A second def that shares the key but not the id.
	require.NoError(t, reg.RegisterOp(opsregistry.OperationDef{
		ID: "maintenance.window-twin", Plugin: "maintenance", ResumePolicy: opsregistry.ResumeDrop,
		Liveness: opsregistry.LivenessManual, ConcurrencyKey: MaintenanceWindowConcurrencyKey, Run: noop,
	}))

	f.ts = seamSchedulerOn(store, f.clk, time.UTC, TaskDefinition{})
	f.ts.deps.OpRegistry = reg
	f.ts.deps.Maintenance = MaintenanceSettings{Enabled: true, WindowStart: 1, WindowEnd: 4}
	return f
}

// windows is how many maintenance.window rows were enqueued.
func (f *claimFixture) windows() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	n := 0
	for _, r := range f.inserted {
		if r.DefID == MaintenanceWindowDefID {
			n++
		}
	}
	return n
}

// startRegistry starts the registry's workers, so an enqueued maintenance.window
// really runs (see holdRun). The run blocks until the test ends: the cleanup
// releases it and then shuts the registry down.
func (f *claimFixture) startRegistry() {
	f.t.Helper()
	f.holdRun = make(chan struct{})
	f.runStarted = make(chan struct{}, 4)
	reg := f.ts.deps.OpRegistry
	// The calls a started registry makes on top of EnqueueOp's. Status changes
	// are applied to the enqueued rows, so a running op's row reads "running".
	setStatus := func(id, from, status string) bool {
		f.mu.Lock()
		defer f.mu.Unlock()
		for i := range f.inserted {
			if f.inserted[i].ID == id && (from == "" || f.inserted[i].Status == from) {
				f.inserted[i].Status = status
				if status == "running" {
					now := f.clk.now()
					f.inserted[i].StartedAt = &now
				}
				return true
			}
		}
		return false
	}
	f.store.EXPECT().ListResumableOperationsV2().Return(nil, nil).Maybe()
	f.store.EXPECT().ListQueuedOperationsV2().RunAndReturn(func() ([]database.OperationV2Row, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		var out []database.OperationV2Row
		for _, r := range f.inserted {
			if r.Status == "queued" {
				out = append(out, r)
			}
		}
		return out, nil
	}).Maybe()
	f.store.EXPECT().UpdateOperationV2StatusIf(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(id, from, status string, _, _ *time.Time, _ *string) (bool, error) {
			return setStatus(id, from, status), nil
		}).Maybe()
	f.store.EXPECT().UpdateOperationV2Status(mock.Anything, mock.Anything, mock.Anything, mock.Anything, mock.Anything).
		RunAndReturn(func(id, status string, _, _ *time.Time, _ *string) error {
			setStatus(id, "", status)
			return nil
		}).Maybe()
	f.store.EXPECT().SetOpQueuedProgressV2(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(true, nil).Maybe()
	f.store.EXPECT().UpdateOpPhaseV2(mock.Anything, mock.Anything).Return(nil).Maybe()
	f.store.EXPECT().AppendOpLogsV2(mock.Anything).Return(nil).Maybe()
	f.store.EXPECT().UpdateOpProgressV2(mock.Anything, mock.Anything, mock.Anything, mock.Anything).Return(nil).Maybe()
	f.store.EXPECT().UpsertOpStateV2(mock.Anything).Return(nil).Maybe()
	f.store.EXPECT().DeleteOpStateV2(mock.Anything).Return(nil).Maybe()
	f.store.EXPECT().GetOpStateV2(mock.Anything).Return(nil, nil).Maybe()
	f.store.EXPECT().InsertOpErrorV2(mock.Anything).Return(nil).Maybe()
	f.store.EXPECT().SetOperationV2Result(mock.Anything, mock.Anything).Return(nil).Maybe()
	reg.Start(f.t.Context())
	var once sync.Once
	f.t.Cleanup(func() {
		once.Do(func() { close(f.holdRun) })
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		_ = reg.Shutdown(ctx)
	})
}

// finishAll makes every enqueued op leave the active set.
func (f *claimFixture) finishAll() {
	f.mu.Lock()
	f.inserted = nil
	f.mu.Unlock()
}

func (f *claimFixture) insertedRows() []database.OperationV2Row {
	f.mu.Lock()
	defer f.mu.Unlock()
	return append([]database.OperationV2Row(nil), f.inserted...)
}

func (f *claimFixture) setting(key string) (string, bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	v, ok := f.settings[key]
	return v, ok
}

func (f *claimFixture) putSetting(key, value string) {
	f.mu.Lock()
	f.settings[key] = value
	f.mu.Unlock()
}

func (f *claimFixture) seedActive(row database.OperationV2Row) {
	f.mu.Lock()
	f.extra = append(f.extra, row)
	f.mu.Unlock()
}

// runNowResult is what a "run now" call reports; runNow is the one adapter
// between these tests and RunMaintenanceWindow's signature.
type runNowResult struct {
	Folded     bool
	OpID       string
	SinceField string
	Since      time.Time
}

func (f *claimFixture) runNow() (runNowResult, error) {
	ctx := context.WithValue(context.Background(), IgnoreWindowKey, true)
	res, err := f.ts.RunMaintenanceWindow(ctx)
	return runNowResult{res.Folded, res.OpID, res.SinceField, res.Since}, err
}

// startLoop starts the scheduler and returns the maintenance checker's timer.
func (f *claimFixture) startLoop() chan time.Time {
	startSeam(f.t, f.ts)
	return f.clk.timer(f.t)
}

// The reproducer for the check-then-act gap. The loop has passed its "not run
// today" check and is inside its claim when "Run maintenance now" arrives. The
// old code let run-now enqueue unconditionally while the loop went on to
// enqueue its own: two passes. Now the loop holds the scheduler's maintenance
// lock from the check through the enqueue, so run-now waits, then folds into
// the run the loop queued.
func TestMaintenanceClaim_RunNowDuringTheLoopsClaimEnqueuesOnce(t *testing.T) {
	f := newClaimFixture(t)
	entered := make(chan struct{})
	release := make(chan struct{})
	f.onFirstSetSetter = func() { close(entered); <-release }
	timer := f.startLoop()

	go func() { timer <- inWindowAt }() // delivered once the loop takes it
	<-entered                           // the loop is now between its check and its enqueue

	type out struct {
		res runNowResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		res, err := f.runNow()
		done <- out{res, err}
	}()
	close(release)
	got := <-done
	require.NoError(t, got.err)
	timer <- inWindowAt // returns once the loop has finished the tick above

	assert.Equal(t, 1, f.windows(), "the loop's run and run-now must be one pass, not two")
	assert.True(t, got.res.Folded, "run-now found the loop's queued run and folded into it")
}

// Run-now, nightly ticks and status reads all at once under -race, with no
// ordering between them. The old code raced on lastMaintenanceRun (run-now's
// write against the loop's read and the status read) and enqueued twice.
func TestMaintenanceClaim_RunNowAgainstTheRunningLoopIsRaceFree(t *testing.T) {
	f := newClaimFixture(t)
	timer := f.startLoop()
	var wg sync.WaitGroup
	wg.Go(func() { timer <- inWindowAt })
	wg.Go(func() {
		_, err := f.runNow()
		assert.NoError(t, err)
	})
	wg.Go(func() {
		for range 50 {
			_ = f.ts.GetLastMaintenanceRunDate()
		}
	})
	wg.Wait()
	timer <- inWindowAt // the tick above has been handled once this is taken
	assert.Equal(t, 1, f.windows(), "exactly one maintenance pass, whoever got there first")
}

// Nothing active: run-now starts exactly one op, IgnoreWindow on, and marks
// today so the checker does not start another later that day.
func TestMaintenanceClaim_RunNowWithNothingActiveEnqueuesOnce(t *testing.T) {
	f := newClaimFixture(t)
	res, err := f.runNow()
	require.NoError(t, err)
	assert.False(t, res.Folded)
	require.Equal(t, 1, f.windows())
	assert.Equal(t, f.insertedRows()[0].ID, res.OpID, "a start returns the id of the op it enqueued")
	var p MaintenanceWindowOpParams
	require.NoError(t, json.Unmarshal([]byte(f.insertedRows()[0].Params), &p))
	assert.True(t, p.IgnoreWindow, "run-now ignores the configured hours")
	assert.Equal(t, "2030-03-07", f.ts.GetLastMaintenanceRunDate())
	v, _ := f.setting(claimTestSetting)
	assert.Equal(t, "2030-03-07", v, "the claim is durable")

	timer := f.startLoop()
	f.clk.step(timer, inWindowAt)
	assert.Equal(t, 1, f.windows(), "the checker must not run a second pass the same day")
}

// Run-now while a maintenance.window op is active folds: no second enqueue,
// and the result says which op and since when.
func TestMaintenanceClaim_RunNowFoldsIntoAnActiveRun(t *testing.T) {
	queued := time.Date(2030, 3, 7, 1, 30, 0, 0, time.UTC)
	started := time.Date(2030, 3, 7, 1, 31, 0, 0, time.UTC)
	cases := []struct {
		name  string
		row   database.OperationV2Row
		field string
		since time.Time
	}{
		{"canonical id, queued", database.OperationV2Row{ID: "op-1", DefID: "maintenance.window", Status: "queued", QueuedAt: queued}, "queued_at", queued},
		{"stored under a former def id", database.OperationV2Row{ID: "op-2", DefID: "maintenance.nightly", Status: "queued", QueuedAt: queued}, "queued_at", queued},
		{"matched only by ConcurrencyKey", database.OperationV2Row{ID: "op-3", DefID: "maintenance.window-twin", Status: "queued", QueuedAt: queued}, "queued_at", queued},
		{"a started op reports its start", database.OperationV2Row{ID: "op-4", DefID: "maintenance.window", Status: "queued", QueuedAt: queued, StartedAt: &started}, "started_at", started},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			f := newClaimFixture(t)
			f.seedActive(tc.row)
			res, err := f.runNow()
			require.NoError(t, err)
			assert.True(t, res.Folded)
			assert.Equal(t, tc.row.ID, res.OpID)
			assert.Equal(t, tc.field, res.SinceField)
			assert.True(t, res.Since.Equal(tc.since), "since %s, want %s", res.Since, tc.since)
			assert.Zero(t, f.windows(), "no second pass is queued")
			_, claimed := f.setting(claimTestSetting)
			assert.False(t, claimed, "a fold changes nothing, including today's claim")
		})
	}
}

// A maintenance.window run the registry reports as stopping (a zombie: it was
// canceled and its goroutine outlived the abandon grace) is not an active run to
// fold into. Its row still reads "running" and its handle is still live, so only
// the registry's Zombies list tells it apart; folding into it would answer
// "already running" until the goroutine returned, which may be never. The same
// row folds while it is a live, un-stopped run.
func TestMaintenanceClaim_StoppingZombieRunDoesNotFold(t *testing.T) {
	f := newClaimFixture(t)
	f.startRegistry()
	reg := f.ts.deps.OpRegistry

	zombieID, err := reg.EnqueueOp(t.Context(), MaintenanceWindowDefID, MaintenanceWindowOpParams{IgnoreWindow: true})
	require.NoError(t, err)
	select {
	case <-f.runStarted:
	case <-time.After(5 * time.Second):
		t.Fatal("the maintenance run never started")
	}
	require.Eventually(t, func() bool {
		for _, r := range f.insertedRows() {
			if r.ID == zombieID && r.Status == "running" {
				return true
			}
		}
		return false
	}, 5*time.Second, 5*time.Millisecond, "the store row reads running")

	res, err := f.runNow()
	require.NoError(t, err)
	require.True(t, res.Folded, "a live, running op is folded into")
	require.Equal(t, zombieID, res.OpID)
	require.Equal(t, 1, f.windows())

	require.NoError(t, reg.Cancel(zombieID))
	require.Eventually(t, func() bool { return reg.ZombieCount() == 1 }, 5*time.Second, 5*time.Millisecond,
		"the canceled run, which ignores its context, becomes a zombie")
	require.True(t, reg.IsRunning(zombieID), "its handle is still live, which is why only Zombies tells it apart")

	res, err = f.runNow()
	require.NoError(t, err)
	assert.False(t, res.Folded, "a stopping run is not folded into")
	assert.NotEqual(t, zombieID, res.OpID)
	assert.Equal(t, 2, f.windows(), "run-now started a fresh run")
}

// A second run-now right after the first folds into the run the first queued.
func TestMaintenanceClaim_SecondRunNowFoldsIntoTheFirst(t *testing.T) {
	f := newClaimFixture(t)
	first, err := f.runNow()
	require.NoError(t, err)
	require.False(t, first.Folded)
	second, err := f.runNow()
	require.NoError(t, err)
	assert.True(t, second.Folded)
	assert.Equal(t, 1, f.windows())
}

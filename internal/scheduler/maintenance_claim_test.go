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
	setOnce           sync.Once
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
		return append([]database.OperationV2Row(nil), f.inserted...), nil
	}).Maybe()
	store.EXPECT().GetOperationV2(mock.Anything).Return(nil, nil).Maybe()
	store.EXPECT().GetDepRev(mock.Anything).Return(0, nil).Maybe()

	reg := opsregistry.New(store, slog.New(slog.DiscardHandler), 1, nil)
	noop := func(context.Context, json.RawMessage, opsregistry.Reporter) error { return nil }
	// The prod def's shape: ConcurrencyKey set, so the registry's own dedupe
	// (identical params only) is in play exactly as in prod.
	require.NoError(t, reg.RegisterOp(opsregistry.OperationDef{
		ID: MaintenanceWindowDefID, Plugin: "maintenance", ResumePolicy: opsregistry.ResumeDrop,
		Liveness: opsregistry.LivenessManual, ConcurrencyKey: MaintenanceWindowConcurrencyKey,
		FormerIDs: []string{"maintenance.nightly"}, Run: noop,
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

// finishAll makes every enqueued op leave the active set.
func (f *claimFixture) finishAll() {
	f.mu.Lock()
	f.inserted = nil
	f.mu.Unlock()
}

// loopWindows is how many of those the nightly checker enqueued (it sends
// IgnoreWindow false; run-now sends true).
func (f *claimFixture) loopWindows() int {
	n := 0
	for _, r := range f.insertedRows() {
		var p MaintenanceWindowOpParams
		if r.DefID == MaintenanceWindowDefID && json.Unmarshal([]byte(r.Params), &p) == nil && !p.IgnoreWindow {
			n++
		}
	}
	return n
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

func (f *claimFixture) runNow() error {
	ctx := context.WithValue(context.Background(), IgnoreWindowKey, true)
	return f.ts.RunMaintenanceWindow(ctx)
}

// startLoop starts the scheduler and returns the maintenance checker's timer.
func (f *claimFixture) startLoop() chan time.Time {
	startSeam(f.t, f.ts)
	return f.clk.timer(f.t)
}

// Run-now, nightly ticks and status reads all at once under -race, with no
// ordering between them. The old code raced on lastMaintenanceRun (run-now's
// write against the loop's read and the status read). The clock is the fake
// one, pinned inside the window, so the loop really reads the field.
func TestMaintenanceClaim_RunNowAgainstTheRunningLoopIsRaceFree(t *testing.T) {
	f := newClaimFixture(t)
	timer := f.startLoop()
	var wg sync.WaitGroup
	wg.Go(func() { timer <- inWindowAt })
	wg.Go(func() { assert.NoError(t, f.runNow()) })
	wg.Go(func() {
		for range 50 {
			_ = f.ts.GetLastMaintenanceRunDate()
		}
	})
	wg.Wait()
	timer <- inWindowAt // the tick above has been handled once this is taken
	// Run-now still enqueues unconditionally here (see the fold commit), so
	// one or two passes; the loop claims the day at most once either way.
	assert.GreaterOrEqual(t, f.windows(), 1)
	assert.LessOrEqual(t, f.loopWindows(), 1, "the loop's own claim happens at most once")
}

// Run-now marks today, so the checker does not start a second pass.
func TestMaintenanceClaim_RunNowMarksTheDay(t *testing.T) {
	f := newClaimFixture(t)
	require.NoError(t, f.runNow())
	require.Equal(t, 1, f.windows())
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

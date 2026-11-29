// file: internal/scheduler/maintenance_claim_release_test.go
// version: 1.0.0
// guid: 7c3e5a19-2d4b-4a86-9f01-b6e8d0c47a52
// last-edited: 2026-11-28

// Cells for the claim-then-enqueue ordering and the release of a claim, driven
// one checker tick at a time through runScheduledMaintenance. They use the
// fixture in maintenance_claim_test.go.

package scheduler

import (
	"log/slog"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// An enqueue that fails releases the claim: the previous persisted value comes
// back (or the row goes, when there was none), the in-memory value too, and the
// next tick retries and enqueues.
func TestMaintenanceClaim_FailedEnqueueReleasesTheClaimAndTheNextTickRetries(t *testing.T) {
	t.Run("no earlier claim", func(t *testing.T) {
		f := newClaimFixture(t)
		f.failInsert.Store(true)
		f.ts.runScheduledMaintenance()
		assert.Zero(t, f.windows())
		_, present := f.setting(claimTestSetting)
		assert.False(t, present, "the setting is removed again, not left claiming today")
		assert.Equal(t, "", f.ts.GetLastMaintenanceRunDate())
		assert.False(t, f.ts.hasRunToday())

		f.failInsert.Store(false)
		f.ts.runScheduledMaintenance()
		assert.Equal(t, 1, f.windows(), "the next tick retries")
		v, _ := f.setting(claimTestSetting)
		assert.Equal(t, "2030-03-07", v)
		f.ts.runScheduledMaintenance()
		assert.Equal(t, 1, f.windows(), "and once claimed it is not enqueued again")
	})
	t.Run("an earlier claim is restored", func(t *testing.T) {
		f := newClaimFixture(t)
		f.putSetting(claimTestSetting, "2030-03-06")
		f.ts.loadLastMaintenanceRun()
		f.failInsert.Store(true)
		f.ts.runScheduledMaintenance()
		v, _ := f.setting(claimTestSetting)
		assert.Equal(t, "2030-03-06", v, "yesterday's claim is back")
		assert.Equal(t, "2030-03-06", f.ts.GetLastMaintenanceRunDate())
		f.failInsert.Store(false)
		f.ts.runScheduledMaintenance()
		assert.Equal(t, 1, f.windows())
	})
}

// A claim that cannot be written enqueues nothing and leaves today unclaimed in
// memory, so the next tick retries.
func TestMaintenanceClaim_FailedClaimWriteEnqueuesNothingAndRetries(t *testing.T) {
	f := newClaimFixture(t)
	f.failSetSetting.Store(true)
	f.ts.runScheduledMaintenance()
	assert.Zero(t, f.windows(), "no enqueue without a durable claim")
	assert.Equal(t, "", f.ts.GetLastMaintenanceRunDate())
	assert.False(t, f.ts.hasRunToday())

	f.failSetSetting.Store(false)
	f.ts.runScheduledMaintenance()
	assert.Equal(t, 1, f.windows(), "the next tick retries")
	assert.Equal(t, "2030-03-07", f.ts.GetLastMaintenanceRunDate())
}

// A failed enqueue whose release also fails. The claim write succeeded, the
// enqueue failed, and the undo's own write (the row delete, or the rewrite of
// the earlier value) fails too. The release is logged at ERROR, the in-memory
// value is still restored, so the next tick of this process retries and
// enqueues; the persisted value keeps claiming today, which only a restart
// before that retry would read.
func TestMaintenanceClaim_FailedEnqueueThenFailedReleaseStillRestoresMemoryAndRetries(t *testing.T) {
	t.Run("no earlier claim: the row delete fails", func(t *testing.T) {
		f := newClaimFixture(t)
		logs := captureLogs(t, slog.LevelError)
		f.failInsert.Store(true)
		f.failDeleteSetting.Store(true)
		f.ts.runScheduledMaintenance()
		assert.Zero(t, f.windows())
		v, present := f.setting(claimTestSetting)
		assert.True(t, present, "the failed delete left the claim row behind")
		assert.Equal(t, "2030-03-07", v)
		assert.Equal(t, "", f.ts.GetLastMaintenanceRunDate(), "the in-memory claim is released regardless")
		assert.False(t, f.ts.hasRunToday())
		assert.Contains(t, logs.String(), "could not release today's claim", "the failed release is logged at ERROR")

		f.failInsert.Store(false)
		f.failDeleteSetting.Store(false)
		f.ts.runScheduledMaintenance()
		assert.Equal(t, 1, f.windows(), "the next tick retries and enqueues")
		assert.Equal(t, "2030-03-07", f.ts.GetLastMaintenanceRunDate())
	})
	t.Run("an earlier claim: the restore write fails", func(t *testing.T) {
		f := newClaimFixture(t)
		logs := captureLogs(t, slog.LevelError)
		f.putSetting(claimTestSetting, "2030-03-06")
		f.ts.loadLastMaintenanceRun()
		f.failInsert.Store(true)
		yesterday := "2030-03-06"
		f.failSetValue.Store(&yesterday)
		f.ts.runScheduledMaintenance()
		assert.Zero(t, f.windows())
		v, _ := f.setting(claimTestSetting)
		assert.Equal(t, "2030-03-07", v, "the failed restore left today's claim persisted")
		assert.Equal(t, "2030-03-06", f.ts.GetLastMaintenanceRunDate(), "the in-memory value is restored")
		assert.False(t, f.ts.hasRunToday())
		assert.Contains(t, logs.String(), "could not release today's claim")

		f.failInsert.Store(false)
		f.failSetValue.Store(nil)
		f.ts.runScheduledMaintenance()
		assert.Equal(t, 1, f.windows(), "the next tick retries and enqueues")
	})
}

// Same for a claim whose earlier value cannot be read: it cannot be released
// later, so it is not made.
func TestMaintenanceClaim_UnreadableClaimEnqueuesNothing(t *testing.T) {
	f := newClaimFixture(t)
	f.failGetSetting.Store(true)
	f.ts.runScheduledMaintenance()
	assert.Zero(t, f.windows())
	f.failGetSetting.Store(false)
	f.ts.runScheduledMaintenance()
	assert.Equal(t, 1, f.windows())
}

// Run-now has the same rules: no durable claim, no enqueue; a failed enqueue
// releases the claim.
func TestMaintenanceClaim_RunNowFailuresChangeNothing(t *testing.T) {
	f := newClaimFixture(t)
	f.failSetSetting.Store(true)
	require.Error(t, f.runNow())
	assert.Zero(t, f.windows())
	f.failSetSetting.Store(false)

	f.failInsert.Store(true)
	require.Error(t, f.runNow())
	_, present := f.setting(claimTestSetting)
	assert.False(t, present)
	assert.False(t, f.ts.hasRunToday())

	f.failInsert.Store(false)
	require.NoError(t, f.runNow())
	assert.Equal(t, 1, f.windows())
}

// Concurrent checker ticks claim the day exactly once (adapted from F4-08's
// fbdd1d373).
func TestMaintenanceClaim_ConcurrentCheckersClaimTheDayOnce(t *testing.T) {
	f := newClaimFixture(t)
	var wg sync.WaitGroup
	for range 16 {
		wg.Go(f.ts.runScheduledMaintenance)
	}
	wg.Wait()
	assert.Equal(t, 1, f.windows())
}

// A new day is due again, and outside the window nothing is enqueued.
func TestMaintenanceClaim_DayRolloverAndWindowHours(t *testing.T) {
	f := newClaimFixture(t)
	f.ts.runScheduledMaintenance()
	require.Equal(t, 1, f.windows())
	f.clk.set(time.Date(2030, 3, 8, 12, 0, 0, 0, time.UTC)) // new day, outside 1-4
	f.ts.runScheduledMaintenance()
	assert.Equal(t, 1, f.windows(), "outside the window")
	f.clk.set(time.Date(2030, 3, 8, 2, 0, 0, 0, time.UTC))
	f.finishAll() // last night's pass is over, so the registry has nothing to fold into
	f.ts.runScheduledMaintenance()
	assert.Equal(t, 1, f.windows(), "a new day in the window is due again")
}

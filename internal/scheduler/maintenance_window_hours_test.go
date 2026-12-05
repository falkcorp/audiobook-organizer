// file: internal/scheduler/maintenance_window_hours_test.go
// version: 1.0.0
// guid: 7e0c2a56-3f1d-4b9a-8d64-5a1f0c9e2b73
// last-edited: 2026-11-28

package scheduler

import (
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// A window whose start equals its end is open at every hour.
//
// The cutover oracle (internal/books/cutover, registeredConfig boot in
// registered_harness_test.go) relies on exactly this. It boots the real server,
// whose scheduler keeps the real clock, and it must not depend on the hour it
// runs at: with the factory window (01:00-04:00) the nightly checker reads its
// once-a-day date only inside those hours, so the checker-versus-"run now" race
// the oracle exists to exercise could appear only on a run at 01:00-03:59 local
// time. The harness therefore sets start == end. If this branch of
// IsInMaintenanceWindowAt is ever "fixed" to mean an empty window, this cell
// fails here, instead of the oracle quietly going back to depending on the hour.
func TestMaintenanceWindow_EqualStartAndEndIsAlwaysOpen(t *testing.T) {
	restore := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(restore) })
	for _, start := range []int{0, 1, 4, 12, 23} {
		config.SetForTest(func(c *config.Config) {
			c.Maintenance.Enabled = true
			c.Maintenance.WindowStart = start
			c.Maintenance.WindowEnd = start
		})
		for hour := range 24 {
			if !IsInMaintenanceWindowAt(hour) {
				t.Errorf("window %d-%d: hour %d is closed, want every hour open", start, start, hour)
			}
		}
	}
	// And disabled stays closed whatever the hours say.
	config.SetForTest(func(c *config.Config) {
		c.Maintenance.Enabled = false
		c.Maintenance.WindowStart = 0
		c.Maintenance.WindowEnd = 0
	})
	for hour := range 24 {
		if IsInMaintenanceWindowAt(hour) {
			t.Errorf("disabled window is open at hour %d", hour)
		}
	}
}

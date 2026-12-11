// file: core/storage/close_bound_test.go
// version: 1.0.0
// guid: 55bb5de9-b8d2-4307-b2f7-d7480539a914
// last-edited: 2026-12-08

package storage

import (
	"testing"
	"time"
)

// TestCloseBound: CloseWithin bounds the lease drain by the shorter of
// core.storage.close_timeout and the caller's bound (the kernel's remaining
// shutdown budget, TODO-F8-03-CLOSE-TIMEOUT); no bound, or a longer one,
// leaves close_timeout as it is.
func TestCloseBound(t *testing.T) {
	for _, c := range []struct {
		name              string
		closeTimeout, max time.Duration
		want              time.Duration
	}{
		{"the budget is shorter", 30 * time.Second, 8 * time.Second, 8 * time.Second},
		{"close_timeout is shorter", 5 * time.Second, 25 * time.Second, 5 * time.Second},
		{"no bound", 30 * time.Second, 0, 30 * time.Second},
		{"a negative bound is none", 30 * time.Second, -time.Second, 30 * time.Second},
		{"close_timeout unset takes the bound", 0, 8 * time.Second, 8 * time.Second},
		{"neither set leaves the engine default", 0, 0, 0},
	} {
		if got := closeBound(c.closeTimeout, c.max); got != c.want {
			t.Errorf("%s: closeBound(%v, %v) = %v, want %v", c.name, c.closeTimeout, c.max, got, c.want)
		}
	}
}

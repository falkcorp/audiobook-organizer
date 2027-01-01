// file: internal/taskkit/items_pause_test.go
// guid: 5a5dce91-5de9-40bf-b9b9-e442fcfd9e54

package taskkit

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/tasks/taskstest"
)

type quietReporter struct{}

func (quietReporter) UpdateProgress(int, int, string) error { return nil }
func (quietReporter) SetCurrentItem(string)                 {}

// A closed pause gate holds RunItems between items, and an item that waits
// there does not use up its own time limit.
func TestRunItems_WaitsAtThePauseGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		f := taskstest.NewFakeRun(context.Background(), "gotham.patrol")
		var done atomic.Int64
		ended := make(chan error, 1)
		go func() {
			ended <- RunItems(f.RC().Context(), quietReporter{}, make([]int, 10), func(ctx context.Context, _ int) error {
				time.Sleep(time.Second)
				done.Add(1)
				return ctx.Err()
			}, ItemsOptions{Concurrency: 2, PerItemTimeout: 5 * time.Second})
		}()
		time.Sleep(2500 * time.Millisecond)
		f.Pause()
		time.Sleep(time.Hour)
		if got := done.Load(); got != 6 {
			t.Errorf("%d items done while paused, want the 6 that had started", got)
		}
		f.Unpause()
		if err := <-ended; err != nil {
			t.Fatal(err)
		}
		if got := done.Load(); got != 10 {
			t.Errorf("%d of 10 items done", got)
		}
	})
}

// A run that is canceled while it waits ends at once.
func TestRunItems_CanceledAtThePauseGate(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		f := taskstest.NewFakeRun(ctx, "gotham.patrol")
		f.Pause()
		ended := make(chan error, 1)
		go func() {
			ended <- RunItems(f.RC().Context(), quietReporter{}, make([]int, 10), func(context.Context, int) error {
				t.Error("an item ran while paused")
				return nil
			})
		}()
		synctest.Wait()
		cancel()
		if err := <-ended; !errors.Is(err, context.Canceled) {
			t.Fatalf("ended with %v", err)
		}
	})
}

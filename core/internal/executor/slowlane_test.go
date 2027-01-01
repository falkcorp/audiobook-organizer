// file: core/internal/executor/slowlane_test.go
// guid: 65b377fc-05fb-4424-bdd3-e466da3391cc

package executor

import (
	"context"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

func lowPriority(c *tasks.Common) { c.Priority = tasks.PriorityLow }

// widthBody works four items at a time, each with a nested loop of its own (which
// must not wait for the turn its item holds), and keeps the count in flight.
func widthBody(now, most *atomic.Int64) func(*tasks.RC, noParams) (string, error) {
	return func(rc *tasks.RC, _ noParams) (string, error) {
		_, err := tasks.RunItems(rc, tasks.Fixed(4, "four at a time"), count(400), func(ic *tasks.ItemRC, _ int) error {
			n := now.Add(1)
			defer now.Add(-1)
			for m := most.Load(); n > m && !most.CompareAndSwap(m, n); m = most.Load() {
			}
			_, release, err := tasks.AwaitTurn(ic.Context())
			if err != nil {
				return err
			}
			defer release()
			time.Sleep(time.Second)
			return nil
		}, tasks.ItemsOptions[int]{OnError: tasks.Collect})
		return "patrolled", err
	}
}

// A low-priority run goes on beside a higher one, one item at a time, and is at
// full width again afterwards.
func TestSlowLane(t *testing.T) {
	for _, tt := range []struct {
		name  string
		start func(h *harness, kind string) tasks.RunID
		other []func(*tasks.Common)
		slow  bool
	}{
		{"beside a normal run", (*harness).auto, nil, true},
		{"beside another low run", (*harness).auto, []func(*tasks.Common){lowPriority}, false},
		{"started by hand", func(h *harness, kind string) tasks.RunID { return h.start(kind, tasks.StartRequest{}) }, nil, false},
	} {
		t.Run(tt.name, func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var now, most atomic.Int64
				h := newHarness(t, []tasks.Definition{
					taskDef(patrolKind, widthBody(&now, &most), own("streets"), lowPriority),
					taskDef(stubbornKind, sleepBody(time.Minute), append(tt.other, own("vault"))...),
				}, synctestConfig)
				patrol := tt.start(h, patrolKind)
				h.waitState(patrol, tasks.StateRunning)
				time.Sleep(3500 * time.Millisecond)
				if got := most.Load(); got != 4 {
					t.Fatalf("%d items at once with nothing else running, want 4", got)
				}
				other := h.auto(stubbornKind)
				h.waitState(other, tasks.StateRunning)
				time.Sleep(3 * time.Second)
				most.Store(0)
				time.Sleep(20 * time.Second)
				want := int64(4)
				if tt.slow {
					want = 1
				}
				if got := most.Load(); got != want {
					t.Errorf("%d items at once beside the other run, want %d", got, want)
				}
				time.Sleep(40 * time.Second)
				h.waitState(other, tasks.StateSucceeded)
				most.Store(0)
				time.Sleep(3 * time.Second)
				if got := most.Load(); got != 4 {
					t.Errorf("%d items at once afterwards, want 4", got)
				}
				time.Sleep(3 * time.Minute)
				if r := h.waitState(patrol, tasks.StateSucceeded, tasks.StateFailed); r.State != tasks.StateSucceeded {
					t.Fatalf("ended %s (%s)", r.State, r.Reason)
				}
			})
		})
	}
}

// A run waiting for its turn still ends when it is canceled, and a pause that
// begins meanwhile holds the item that gets the turn.
func TestSlowLane_CancelWhileWaiting(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		var now, most atomic.Int64
		h := newHarness(t, []tasks.Definition{
			taskDef(backupKind, sleepBody(10*time.Minute), guaranteed),
			taskDef(patrolKind, widthBody(&now, &most), own("streets"), lowPriority),
			taskDef(stubbornKind, sleepBody(time.Hour), own("vault")),
		}, synctestConfig)
		h.waitState(h.auto(stubbornKind), tasks.StateRunning)
		patrol := h.auto(patrolKind)
		h.waitState(patrol, tasks.StateRunning)
		h.waitState(h.start(backupKind, tasks.StartRequest{}), tasks.StateRunning)
		time.Sleep(5 * time.Second)
		if n := now.Load(); n != 0 {
			t.Fatalf("%d items ran beside the backup", n)
		}
		if err := h.x.Cancel(context.Background(), patrol); err != nil {
			t.Fatal(err)
		}
		time.Sleep(time.Second)
		if r := h.get(patrol); r.State != tasks.StateCanceled {
			t.Fatalf("state %s after the cancel", r.State)
		}
	})
}

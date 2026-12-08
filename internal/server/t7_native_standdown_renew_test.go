// file: internal/server/t7_native_standdown_renew_test.go
// version: 1.0.0
// guid: 0c7e2f4a-9b31-4d58-a6e2-5f1b8d03c947
// last-edited: 2026-12-07

package server

import (
	"context"
	"errors"
	"fmt"
	"sync/atomic"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
)

// renewHost is a native run whose StandDown hands back a hold that counts its
// renewals and fails them with err once a test sets it.
type renewHost struct {
	*taskstest.FakeRun
	renews   atomic.Int32
	released atomic.Bool
	err      atomic.Pointer[error]
}

func (h *renewHost) StandDown(tasks.Key) (tasks.Hold, error) { return renewHold{h}, nil }

type renewHold struct{ h *renewHost }

func (r renewHold) Release() { r.h.released.Store(true) }
func (r renewHold) Renew() error {
	r.h.renews.Add(1)
	if e := r.h.err.Load(); e != nil {
		return *e
	}
	return nil
}

// TestT7NativeStandDown_CheckAndRenewExtendTheLease: a native hold's Check and
// Renew extend the core lease, as HEAD's hold.Beat did. Before, they only read
// ctx, so a body that renewed per group (dedup's RenewScanStandDown) without a
// write or a progress report in between lost the hold after one lease.
func TestT7NativeStandDown_CheckAndRenewExtendTheLease(t *testing.T) {
	h := &renewHost{FakeRun: taskstest.NewFakeRun(context.Background(), "books.test")}
	ctx := context.Background()
	hold, err := t7NativeStandDown(tasks.NewRC(h), "books.library.scan")(ctx, "test apply")
	if err != nil {
		t.Fatal(err)
	}
	if err := hold.Check(ctx); err != nil {
		t.Fatalf("Check = %v", err)
	}
	if !hold.Renew() {
		t.Fatal("Renew = false on a live hold")
	}
	if got := h.renews.Load(); got != 2 {
		t.Fatalf("renewals = %d after a Check and a Renew, want 2", got)
	}

	lost := fmt.Errorf("%w: the lease lapsed", tasks.ErrHoldLost)
	h.err.Store(&lost)
	if err := hold.Check(ctx); !errors.Is(err, tasks.ErrHoldLost) {
		t.Errorf("Check after the lease lapsed = %v, want ErrHoldLost", err)
	}
	if hold.Renew() {
		t.Error("Renew = true after the lease lapsed")
	}
	if err := hold.Finish(nil); err != nil {
		t.Errorf("Finish = %v", err)
	}
	if !h.released.Load() {
		t.Error("Finish did not release the hold")
	}
}

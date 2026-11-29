// file: core/internal/executor/end_refused_test.go
// version: 0.1.0
// guid: 3b7d1e52-8c64-4f0a-9d21-6a5e0c4b7f18
// last-edited: 2026-11-28

package executor

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/tasks"
)

// A canceled run keeps the reason its body returned beside the stop (F5-18
// D-c, decision 2); a body that returns only the stop's own cause leaves the
// record's Error empty. Code branches on State and Reason, never on the text.
func TestCanceledRun_KeepsTheBodysOwnReason(t *testing.T) {
	why := errors.New("the Batmobile ran out of fuel")
	for _, c := range []struct {
		name    string
		ret     func(rc *tasks.RC) error
		want    string // substring of Error; "" means Error must be empty
		wantNon bool
	}{
		{name: "a bare stop", ret: func(rc *tasks.RC) error { return context.Cause(rc.Context()) }},
		{name: "the context package's bare cancellation", ret: func(*tasks.RC) error { return context.Canceled }},
		{name: "a reason beside the stop", ret: func(*tasks.RC) error { return errors.Join(context.Canceled, why) }, want: why.Error(), wantNon: true},
		{name: "a wrapped stop", ret: func(rc *tasks.RC) error {
			return errors.Join(errors.New("stopped mid-sweep"), context.Cause(rc.Context()))
		}, want: "stopped mid-sweep", wantNon: true},
	} {
		t.Run(c.name, func(t *testing.T) {
			started := make(chan tasks.RunID, 1)
			def := taskDef("gotham.stakeout", func(rc *tasks.RC, _ noParams) (string, error) {
				started <- rc.RunID()
				<-rc.Context().Done()
				return "", c.ret(rc)
			})
			h := newHarness(t, []tasks.Definition{def}, nil)
			id := h.start("gotham.stakeout", tasks.StartRequest{})
			<-started
			if err := h.x.Cancel(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			r := h.waitState(id, tasks.StateCanceled, tasks.StateFailed)
			if r.State != tasks.StateCanceled || r.Reason != reasonCancel {
				t.Fatalf("run ended %s/%q, want canceled/cancel", r.State, r.Reason)
			}
			if c.wantNon && !strings.Contains(r.Error, c.want) {
				t.Fatalf("a canceled run lost its body's reason: Error %q, want it to contain %q", r.Error, c.want)
			}
			if !c.wantNon && r.Error != "" {
				t.Fatalf("a bare stop stored text on a canceled run: %q", r.Error)
			}
		})
	}
}

// A stopping row that nothing in this process executes is ended by a cancel
// (F5-18 D-c, c6): its attempt will never finish it, and answering "already
// stopping" would leave it stopping until the next boot. A stopping row that
// HAS an attempt (a zombie included) is still answered "already stopping".
func TestCancel_EndsAStoppingRowNothingExecutes(t *testing.T) {
	for _, reason := range []string{reasonCancel, reasonWatchdog, reasonQuiesce, reasonShutdown} {
		t.Run(reason, func(t *testing.T) {
			def := taskDef("gotham.stakeout", okBody)
			fs := vfs.NewCrashableMem()
			stores, ks := bootStores(t, fs)
			h := onStores(t, fs, stores, ks, []tasks.Definition{def}, nil, false) // never dispatched
			id := h.start("gotham.stakeout", tasks.StartRequest{})
			if _, err := h.e.move(context.Background(), id, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
				next := cur
				next.State, next.Reason = tasks.StateStopping, reason
				return next, tasks.RunEvent{Event: "cancel", Reason: reason}, nil
			}, nil); err != nil {
				t.Fatalf("seed a stopping row: %v", err)
			}
			if err := h.x.Cancel(context.Background(), id); err != nil {
				t.Fatal(err)
			}
			r := h.get(id)
			if r.State != tasks.StateCanceled {
				t.Fatalf("a cancel left the orphaned stopping{%s} row %s (reason %q), want canceled", reason, r.State, r.Reason)
			}
			if r.Reason != reasonCancel {
				t.Fatalf("canceled with reason %q, want %q", r.Reason, reasonCancel)
			}
		})
	}
}

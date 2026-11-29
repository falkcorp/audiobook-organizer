// file: core/internal/executor/end_refused_test.go
// version: 0.1.1
// guid: 3b7d1e52-8c64-4f0a-9d21-6a5e0c4b7f18
// last-edited: 2026-11-28

package executor

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"

	"github.com/falkcorp/mediacore/coretest/logcapture"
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

// bigLimit is the batch limit the refused-end cells boot their store with.
const bigLimit = 1 << 20

// newLimitedHarness boots a store whose batch limit is bigLimit.
func newLimitedHarness(t testing.TB, defs []tasks.Definition, edit func(*Options)) *harness {
	t.Helper()
	fs := vfs.NewCrashableMem()
	stores, ks := bootStoresLimit(t, fs, bigLimit)
	return onStores(t, fs, stores, ks, defs, edit, true)
}

// idle waits until nothing in this process executes id (its attempt has
// exited), so a record read after it is the end the attempt left.
func (h *harness) idle(id tasks.RunID) {
	h.t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for h.get(id).State == tasks.StateQueued { // claimed first
		if time.Now().After(deadline) {
			h.t.Fatalf("run %s was never claimed", id)
		}
		time.Sleep(2 * time.Millisecond)
	}
	for {
		h.e.mu.Lock()
		gone := h.e.running[id] == nil
		h.e.mu.Unlock()
		if gone {
			return
		}
		if time.Now().After(deadline) {
			h.t.Fatalf("run %s is still executing", id)
		}
		time.Sleep(2 * time.Millisecond)
	}
}

// A Result the store refuses for size must not leave the run `running` (F5-18
// D-c, c1): the end falls back to a failed record that names the drop, nothing
// in this process keeps the run, and an identical start is a new run, not a
// fold into a dead one.
func TestRefusedEnd_OversizedResultEndsFailedAndFreesTheKind(t *testing.T) {
	var calls atomic.Int32
	big := strings.Repeat("g", 2<<20)
	def := taskDef("gotham.dossier", func(*tasks.RC, noParams) (string, error) {
		if calls.Add(1) == 1 {
			return big, nil
		}
		return "a short file", nil
	})
	h := newLimitedHarness(t, []tasks.Definition{def}, nil)
	first := h.start("gotham.dossier", tasks.StartRequest{})
	h.idle(first)
	r := h.get(first)
	if r.State != tasks.StateFailed || r.Reason != reasonEndNotStored {
		t.Fatalf("an oversized success ended %s/%q (error %q), want failed/%s", r.State, r.Reason, r.Error, reasonEndNotStored)
	}
	if len(r.Result) != 0 && string(r.Result) != "null" {
		t.Fatalf("the failed record kept a %d-byte Result", len(r.Result))
	}
	for _, want := range []string{"batch of", fmt.Sprintf("Result of %d bytes dropped", len(big)+2)} {
		if !strings.Contains(r.Error, want) {
			t.Fatalf("Error %q does not contain %q", r.Error, want)
		}
	}
	ref, err := h.x.Start(context.Background(), "gotham.dossier", tasks.StartRequest{Mode: tasks.ModeRequestLive})
	if err != nil {
		t.Fatal(err)
	}
	if ref.Existing || ref.ID == first {
		t.Fatalf("an identical start folded into the refused run %s (existing %v, id %s)", first, ref.Existing, ref.ID)
	}
	if got := h.waitState(ref.ID, tasks.StateSucceeded, tasks.StateFailed); got.State != tasks.StateSucceeded {
		t.Fatalf("the second run ended %s (%q), want succeeded", got.State, got.Error)
	}
}

// A body that returns no Result and an error past the bound ends failed with
// the error cut at 64 KiB and the cut counted (c2).
func TestRefusedEnd_HugeErrorIsBoundedNotRefused(t *testing.T) {
	huge := strings.Repeat("riddle ", 3<<20/7)
	def := taskDef("gotham.riddle", func(*tasks.RC, noParams) (string, error) { return "", errors.New(huge) })
	h := newLimitedHarness(t, []tasks.Definition{def}, nil)
	id := h.start("gotham.riddle", tasks.StartRequest{})
	h.idle(id)
	r := h.get(id)
	if r.State != tasks.StateFailed || r.Reason != reasonError {
		t.Fatalf("ended %s/%q, want failed/%s", r.State, r.Reason, reasonError)
	}
	if !strings.Contains(r.Error, "the run's error was: riddle ") {
		t.Fatalf("Error lost the body's text behind the refusal: %.200q", r.Error)
	}
	if !strings.Contains(r.Error, "bytes cut") || len(r.Error) > endErrorMax+64 {
		t.Fatalf("Error is %d bytes and does not end in the cut count: %.80q", len(r.Error), r.Error[max(0, len(r.Error)-80):])
	}
}

// A canceled run whose Result is refused stays canceled, with the drop in its
// Error (c3): a cancel is never rewritten into a failure.
func TestRefusedEnd_CanceledStaysCanceled(t *testing.T) {
	started := make(chan struct{}, 1)
	big := strings.Repeat("c", 2<<20)
	def := taskDef("gotham.chase", func(rc *tasks.RC, _ noParams) (string, error) {
		started <- struct{}{}
		<-rc.Context().Done()
		return big, context.Cause(rc.Context())
	})
	h := newLimitedHarness(t, []tasks.Definition{def}, nil)
	id := h.start("gotham.chase", tasks.StartRequest{})
	<-started
	if err := h.x.Cancel(context.Background(), id); err != nil {
		t.Fatal(err)
	}
	h.idle(id)
	r := h.get(id)
	if r.State != tasks.StateCanceled || r.Reason != reasonCancel {
		t.Fatalf("ended %s/%q (error %q), want canceled/cancel", r.State, r.Reason, r.Error)
	}
	if !strings.Contains(r.Error, "bytes dropped") {
		t.Fatalf("Error %q does not name the dropped Result", r.Error)
	}
}

// A conflict at the full rung ends the ladder there (c1): another writer moved
// the run, so what it did stands and no smaller record is tried, logged or
// held. Falling to the bounded rung would store nothing (the same conflict) and
// say "refused by storage" about an end storage never refused.
func TestRefusedEnd_ConflictEndsTheLadderAtTheFullRung(t *testing.T) {
	lc := logcapture.New(t)
	release := make(chan struct{})
	started := make(chan struct{}, 1)
	def := taskDef("gotham.vigil", func(rc *tasks.RC, _ noParams) (string, error) {
		started <- struct{}{}
		<-release
		return "case closed", nil
	})
	h := newHarness(t, []tasks.Definition{def}, func(o *Options) { o.Logger = lc.Logger() })
	id := h.start("gotham.vigil", tasks.StartRequest{})
	<-started
	// Another writer ends the run while its body is still going.
	if _, err := h.e.move(context.Background(), id, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		next := cur
		next.State, next.Reason, next.Finished = tasks.StateFailed, "other_writer", h.e.now()
		return next, tasks.RunEvent{Event: "fail", Reason: "other_writer"}, nil
	}, nil); err != nil {
		t.Fatal(err)
	}
	close(release)
	h.idle(id)
	if r := h.get(id); r.State != tasks.StateFailed || r.Reason != "other_writer" {
		t.Fatalf("the run is %s/%q, want the other writer's failed/other_writer", r.State, r.Reason)
	}
	for _, m := range lc.Messages() {
		if strings.Contains(m, "refused by storage") {
			t.Fatalf("a conflict was logged as a storage refusal: %q", m)
		}
	}
	if _, held := h.e.heldEnd(id); held {
		t.Fatal("a conflict left the end held")
	}
}

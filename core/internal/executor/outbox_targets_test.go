// file: core/internal/executor/outbox_targets_test.go
// version: 1.0.1
// guid: 8e1b6d30-5a27-4c94-b3f8-2d7c9a0e4b61
// last-edited: 2026-12-07

package executor

import (
	"errors"
	"strings"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
)

// bindTargetsOnce binds the outbox target set kinds on x unless a test already
// has (BindOutboxTargets is once per executor), so a test that mints several
// handles from one rig names its set once. It always passes a non-nil set.
func bindTargetsOnce(t *testing.T, x tasks.Executor, kinds ...tasks.Kind) {
	t.Helper()
	e, err := executorOf(x)
	if err != nil {
		t.Fatal(err)
	}
	if e.outboxTargets.Load() != nil {
		return
	}
	if err := BindOutboxTargets(x, append([]tasks.Kind{}, kinds...)); err != nil {
		t.Fatal(err)
	}
}

// TestOutboxTargets_AdmitOnlyTheDeclaredSet: the outbox origin takes a kind's
// Perms.SystemStart only for a kind in the set the kernel bound. gotham.sched,
// gotham.operator and gotham.parent are flagged kinds of the actor's own module that no consumer
// declares: a consumer handler that names one through (*outbox.Tx).StartRun is
// refused, and the refusal names the kind and the declaration.
func TestOutboxTargets_AdmitOnlyTheDeclaredSet(t *testing.T) {
	r := newSystemStartRig(t, false)
	if err := BindOutboxTargets(r.x, []tasks.Kind{"gotham.relocate"}); err != nil {
		t.Fatal(err)
	}
	h := r.outboxHandle(t)
	if _, err := r.stageVia(h, "gotham.relocate", tasks.TriggerOutbox); err != nil {
		t.Fatalf("the declared target: %v, want started", err)
	}
	// gotham.parent is the kind the reach rule alone would admit: its Start is one
	// the module's system actor holds outright, so only the declaration refuses it.
	for _, kind := range []tasks.Kind{"gotham.sched", "gotham.operator", "gotham.parent"} {
		_, err := r.stageVia(h, kind, tasks.TriggerOutbox)
		if !errors.Is(err, tasks.ErrNotPermitted) || !strings.Contains(err.Error(), string(kind)) || !strings.Contains(err.Error(), "no consumer declares") {
			t.Errorf("flagged non-target %s: %v, want tasks.ErrNotPermitted naming the kind and the missing declaration", kind, err)
		}
	}
}

// TestOutboxTargets_FixedAtBoot: the set is bound once and copied. A second call
// is refused whatever it names, a nil set is refused, an empty non-nil set (an app
// with no task consumers) is accepted, and a caller that edits its slice after
// the bind changes nothing: the handle minted afterwards still admits the
// original kinds only.
func TestOutboxTargets_FixedAtBoot(t *testing.T) {
	r := newSystemStartRig(t, false)
	if err := BindOutboxTargets(r.x, nil); err == nil {
		t.Fatal("a nil target set was accepted")
	}
	given := []tasks.Kind{"gotham.relocate"}
	if err := BindOutboxTargets(r.x, given); err != nil {
		t.Fatalf("the first bind: %v", err)
	}
	given[0] = "gotham.sched" // the caller's slice, edited after the bind
	if err := BindOutboxTargets(r.x, []tasks.Kind{"gotham.sched"}); err == nil || !strings.Contains(err.Error(), "already bound") {
		t.Errorf("a second bind: %v, want it refused as already bound", err)
	}
	if err := BindOutboxTargets(r.x, []tasks.Kind{}); err == nil {
		t.Error("a second bind with an empty set was accepted")
	}
	h := r.outboxHandle(t)
	if _, err := r.stageVia(h, "gotham.relocate", tasks.TriggerOutbox); err != nil {
		t.Errorf("the kind bound at boot: %v, want started", err)
	}
	if _, err := r.stageVia(h, "gotham.sched", tasks.TriggerOutbox); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("the kind the caller wrote into its slice afterwards: %v, want tasks.ErrNotPermitted", err)
	}

	empty := newSystemStartRig(t, false)
	if err := BindOutboxTargets(empty.x, []tasks.Kind{}); err != nil {
		t.Fatalf("an empty non-nil set: %v, want accepted", err)
	}
	if _, err := empty.stageVia(empty.outboxHandle(t), "gotham.relocate", tasks.TriggerOutbox); !errors.Is(err, tasks.ErrNotPermitted) {
		t.Errorf("a start under an empty target set: %v, want tasks.ErrNotPermitted", err)
	}
}

// TestOutboxTargets_UnboundFailsClosed: OutboxRuns before BindOutboxTargets
// returns an error and no handle, never one that admits every kind.
func TestOutboxTargets_UnboundFailsClosed(t *testing.T) {
	r := newSystemStartRig(t, false)
	runs, err := OutboxRuns(r.x, "gotham.relocate")
	if err == nil || runs != nil {
		t.Fatalf("OutboxRuns with no target set bound: handle %v, err %v, want an error and no handle", runs, err)
	}
	if !strings.Contains(err.Error(), "BindOutboxTargets") {
		t.Errorf("the refusal %q does not name the setter that was not called", err)
	}
}

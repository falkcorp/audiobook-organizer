// file: core/outbox/norelay_hold_test.go
// version: 1.0.0
// guid: 5d0a7c41-93be-4e2a-8f16-c2b7a40e6d38
// last-edited: 2026-11-29

package outbox_test

import (
	"context"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/outbox"
	"github.com/falkcorp/mediacore/tasks"
)

// noRelay promises that nothing delivers until the test calls startRelay, and
// that includes a relay run the store carries over from the previous boot: the
// executor requeues it and dispatches it on its first tick, so a rig that only
// skipped its own startRelay call would race that run's first delivery against
// whatever the test asserts next. The inherited run is parked, not cancelled,
// so recovery stays the real one, and startRelay releases it.
func TestRig_NoRelayHoldsARelayRunInheritedFromTheLastBoot(t *testing.T) {
	// Boot 1 has no handler for the notice topic, so its relay sequences the
	// message and keeps it; closing the rig leaves the relay run live.
	r1 := newRig(t, rigOpts{register: func(testing.TB, *rig) []registration { return nil }})
	r1.stage("batmobile", Dispatch{Villain: "Bane"})
	eventually(t, "the message to be sequenced", func() bool { return r1.messages(noticeName) == 1 })
	r1.close()

	rc := &recorder{}
	r2 := newRig(t, rigOpts{fs: r1.fs, noRelay: true, register: consumeInto(rc, consumerN, outbox.FromBeginning())})
	if len(r2.inherited) != 1 {
		t.Fatalf("boot 2 inherited %d relay runs, want the one boot 1 left live", len(r2.inherited))
	}
	var id tasks.RunID
	for k := range r2.inherited {
		id = k
	}
	// The executor has claimed the run and it is in its body: the point at which
	// an unheld relay would already be delivering.
	r2.waitRun(id, tasks.StateRunning)
	stays(t, "no delivery and no relay loop while noRelay holds the inherited run", 200*time.Millisecond, func() bool {
		return rc.count() == 0 && !r2.ob.Running()
	})
	eventually(t, "the inherited run to reach the gate", func() bool { return r2.parked.Load() == 1 })

	if got := r2.startRelay(); got != id {
		t.Fatalf("startRelay answered run %s, want the inherited run %s: a second relay run was started", got, id)
	}
	eventually(t, "the held run's delivery", func() bool { return rc.count() == 1 })
	if runs := r2.runsOf(outbox.RelayKind); len(runs) != 1 {
		t.Fatalf("%d relay runs after startRelay, want 1", len(runs))
	}
	r2.stopRelay() // one run, so it is the inherited one
}

// The same on a crash clone, which is how the merge queue met it: the clone's
// task store holds the relay run as it was when the file system was cloned, in
// the middle of the relay's intake step, so the run is persisted running and the
// executor resumes it a few ms after it starts. Both clones the point yields (what
// was synced, and that plus a random half of what was not) hold the run.
func TestRig_NoRelayHoldsARelayRunLiveInACrashClone(t *testing.T) {
	cp := newCrashPoints()
	cp.ready = make(chan struct{})
	r1 := newRig(t, rigOpts{fs: cp.fs, hooks: cp.hooks(), register: consumeInto(&recorder{}, consumerN)})
	r1.stage("batmobile", Dispatch{Villain: "Bane"})
	close(cp.ready) // the producer's commit is durable: crash points may be taken
	eventually(t, "the crash point", func() bool { return cp.reached("intake-before-commit") })

	for i, clone := range cp.at(t, "intake-before-commit") {
		t.Run(string(rune('a'+i)), func(t *testing.T) {
			rc := &recorder{}
			r2 := newRig(t, rigOpts{fs: clone, noRelay: true, register: consumeInto(rc, consumerN)})
			if len(r2.inherited) != 1 {
				t.Fatalf("the clone carries %d relay runs, want the one that was live", len(r2.inherited))
			}
			var id tasks.RunID
			for k := range r2.inherited {
				id = k
			}
			r2.waitRun(id, tasks.StateRunning)
			stays(t, "no delivery and no relay loop while noRelay holds the inherited run", 200*time.Millisecond, func() bool {
				return rc.count() == 0 && !r2.ob.Running()
			})
			eventually(t, "the inherited run to reach the gate", func() bool { return r2.parked.Load() == 1 })

			if got := r2.startRelay(); got != id {
				t.Fatalf("startRelay answered run %s, want the inherited run %s", got, id)
			}
			eventually(t, "the delivery", func() bool { return rc.count() == 1 })
			if got := rc.all()[0]; got.Seq != 1 || got.Villain != "Bane" {
				t.Fatalf("delivery = %+v", got)
			}
			if runs := r2.runsOf(outbox.RelayKind); len(runs) != 1 {
				t.Fatalf("%d relay runs after startRelay, want 1", len(runs))
			}
		})
	}
}

// The hold covers what a store carries over, nothing else: a test that boots
// noRelay on a fresh store and starts the relay itself (as the lost-settle and
// failed-start tests do, with x.Start or RunNudger) gets a relay that runs.
func TestRig_NoRelayDoesNotHoldARelayTheTestStartsItself(t *testing.T) {
	rc := &recorder{}
	r := newRig(t, rigOpts{noRelay: true, register: consumeInto(rc, consumerN)})
	if len(r.inherited) != 0 {
		t.Fatalf("a fresh store inherited %d relay runs", len(r.inherited))
	}
	r.stage("batmobile", Dispatch{Villain: "Bane"})
	if _, err := r.x.Start(context.Background(), outbox.RelayKind, tasks.StartRequest{Mode: tasks.ModeRequestLive}); err != nil {
		t.Fatal(err)
	}
	eventually(t, "the delivery", func() bool { return rc.count() == 1 })
	if n := r.parked.Load(); n != 0 {
		t.Fatalf("%d runs parked on a fresh store", n)
	}
}

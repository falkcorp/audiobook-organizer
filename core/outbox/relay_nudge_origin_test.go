// file: core/outbox/relay_nudge_origin_test.go
// version: 0.1.0
// guid: 5a9d2e61-b378-4c04-8f1d-02e6c7a4b9d3
// last-edited: 2026-11-28

package outbox_test

import (
	"sync/atomic"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/outbox"
	"github.com/falkcorp/mediacore/tasks"
)

// TestOutbox_RefusedRelayNudgeIsWarnedAndDegradesHealth (F5-18 start rule,
// ordering promise #27): the relay's nudge starts the relay as the system actor
// of core, which the executor admits only under the origin OutboxRuns gives it.
// Bound to the raw executor instead, every nudge is refused ("system actor with
// no origin"); a relay that cannot start delivers nothing and has no run to say
// so, so the refusal is logged at Warn and, after three in a row, core.outbox
// reports Degraded with its own reason until a nudge is admitted.
func TestOutbox_RefusedRelayNudgeIsWarnedAndDegradesHealth(t *testing.T) {
	var ticks atomic.Int64
	base := time.Date(2026, 11, 28, 12, 0, 0, 0, time.UTC)
	logs := &logCapture{}
	r := newRig(t, rigOpts{
		rawRuns: true, noRelay: true, log: logs.logger(),
		register: consumeInto(&recorder{}, consumerN),
		// The nudger spaces its starts one second apart on this clock: stepping
		// it two seconds per read keeps the test from waiting out the spacing.
		now: func() time.Time { return base.Add(time.Duration(ticks.Add(1)) * 2 * time.Second) },
	})
	go r.ob.RunNudger(t.Context())

	for i := 1; i <= 3; i++ {
		r.stage("wayne-manor", Dispatch{Villain: "Joker"})
		eventually(t, "a refused nudge to be logged", func() bool { return logs.count("relay nudge start refused") >= i })
		if i < 3 {
			if got := r.healthOf(); got.Status == health.StatusDegraded && got.Reason == "relay_start_refused" {
				t.Fatalf("core.outbox degraded after %d refused nudges, want it after 3", i)
			}
		}
	}
	eventually(t, "core.outbox to report the relay cannot start", func() bool {
		got := r.healthOf()
		return got.Status == health.StatusDegraded && got.Reason == "relay_start_refused"
	})
	if n := logs.count("level=WARN msg=\"outbox: relay nudge start refused\""); n < 3 {
		t.Errorf("%d Warn lines for the refused nudge, want at least 3:\n%s", n, logs.text())
	}
	if logs.count("system actor with no origin") == 0 {
		t.Errorf("the refusal's reason is not in the log:\n%s", logs.text())
	}
	if r.ob.Running() {
		t.Fatal("a relay is running although every nudge was refused")
	}

	// The kernel's binding: the next nudge is admitted and clears the reason.
	must(t, executor.BindOutboxTargets(r.x, []tasks.Kind{})) // no consumer starts a flagged kind here
	runs, err := executor.OutboxRuns(r.x, outbox.RelayKind)
	must(t, err)
	r.ob.BindRuns(runs)
	r.stage("wayne-manor", Dispatch{Villain: "Penguin"})
	eventually(t, "the nudge to start the relay", func() bool { return r.ob.Running() })
	eventually(t, "core.outbox to recover", func() bool { return r.healthOf().Status == health.StatusUp })
	for _, run := range r.runsOf(outbox.RelayKind) {
		if run.Origin != "relay-nudge" {
			t.Errorf("the nudge's relay run records origin %q, want relay-nudge", run.Origin)
		}
	}
}

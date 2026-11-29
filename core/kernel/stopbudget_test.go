// file: core/kernel/stopbudget_test.go
// version: 0.1.0
// guid: c27a94f0-6d1e-4b53-8e8a-1f40d7b2a6c9
// last-edited: 2026-11-28

package kernel

import (
	"context"
	"fmt"
	"log/slog"
	"net/http"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/coretest/logcapture"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/module"
)

// TestAuditGrant (05-health §5H.4, the audit writer drain row): the writer's
// grant is deadline - reserve, never less than min(auditStopFloor, remaining)
// from now, never past deadline.
func TestAuditGrant(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	reserve := stopReserve(defaultCloseDrain) // 2 s + 5 s
	if reserve != 7*time.Second {
		t.Fatalf("stopReserve(%v) = %v, want 7 s (the events close drain and the 5 s module share)", defaultCloseDrain, reserve)
	}
	for _, tc := range []struct {
		name      string
		remaining time.Duration
		want      time.Duration // from now
	}{
		{"the 25 s default leaves 18 s", 25 * time.Second, 18 * time.Second},
		{"a long budget is not capped at 3 s", time.Hour, time.Hour - reserve},
		{"the 8 s container budget keeps today's 3 s floor", 8 * time.Second, auditStopFloor},
		{"just over the floor plus reserve", 10*time.Second + time.Millisecond, 3*time.Second + time.Millisecond},
		{"less than the floor left: what remains", 2 * time.Second, 2 * time.Second},
		{"nothing left", 0, 0},
	} {
		got := auditGrant(now, now.Add(tc.remaining), reserve).Sub(now)
		if got != tc.want {
			t.Errorf("%s: grant = %v, want %v", tc.name, got, tc.want)
		}
	}
}

// TestRunCoreStops_AuditGrantIsRemainingMinusReserve: runCoreStops hands the
// writer's stop a context that ends at deadline - reserve (budget 25 s: 18 s,
// not the old fixed 3 s), keeps the 3 s floor on the 8 s container budget, and
// never outlives the deadline. Fake clock.
func TestRunCoreStops_AuditGrantIsRemainingMinusReserve(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		run := func(budget time.Duration) (left time.Duration) {
			start := time.Now()
			deadline := start.Add(budget)
			err := runCoreStops(t.Context(), deadline, stopReserve(defaultCloseDrain),
				func(context.Context) error { return nil },
				func(ctx context.Context) error {
					d, ok := ctx.Deadline()
					if !ok {
						t.Error("the audit stop got a context with no deadline")
					}
					left = d.Sub(start)
					return nil
				})
			if err != nil {
				t.Fatal(err)
			}
			return left
		}
		if got := run(25 * time.Second); got != 18*time.Second {
			t.Errorf("audit grant on a 25 s budget = %v, want 18 s (25 - 2 - 5)", got)
		}
		if got := run(8 * time.Second); got != auditStopFloor {
			t.Errorf("audit grant on an 8 s budget = %v, want the %v floor", got, auditStopFloor)
		}
		if got := run(time.Second); got != time.Second {
			t.Errorf("audit grant on a 1 s budget = %v, want the 1 s that remains, not the floor", got)
		}
	})
}

// TestRunCoreStops_WedgedAuditLeavesTheLaterStepsTheirShare (the wedged
// store): the audit drain never finishes, so it runs to its grant and is then
// told to stop. The steps after it (the workers, then a module hook's Stop)
// still complete inside the 25 s budget, which is what the reserve is for:
// with the grant at the whole remainder (the mutant) the hook is reached after
// the deadline and is called but never awaited. Fake clock, so the 18 s the
// writer burns cost nothing. Run itself cannot be driven here with a wedged
// store: the audit sink is package-private to core/audit and Pebble's own
// goroutines cannot block inside a synctest bubble; the writer's side of the
// same contract (a stalled store, a deaf sink) is core/audit's cells.
func TestRunCoreStops_WedgedAuditLeavesTheLaterStepsTheirShare(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		k := &Kernel{log: slog.New(slog.DiscardHandler)}
		start := time.Now()
		deadline := start.Add(defaultShutdownBudget)

		err := runCoreStops(t.Context(), deadline, stopReserve(defaultCloseDrain),
			func(context.Context) error { return nil },
			func(ctx context.Context) error { <-ctx.Done(); return ctx.Err() }) // the commit never returns
		if err == nil {
			t.Fatal("the wedged audit stop returned nil")
		}
		auditEnd := time.Since(start)

		// The steps after the writer, as Run runs them (supervisor.go): the
		// workers, then the hooks; the events bus has nothing to drain here.
		ws := &workerSet{running: map[string]bool{}}
		ws.ctx, ws.cancel = context.WithCancel(context.Background())
		ws.wg.Go(func() { <-ws.ctx.Done(); time.Sleep(time.Second) }) // a worker that needs 1 s to wind down
		if err := k.stopWorkers(t.Context(), ws, deadline); err != nil {
			t.Errorf("stopWorkers = %v: the writer left the workers no time", err)
		}
		var hookDone sync.WaitGroup
		hookDone.Add(1)
		finished := false
		hook := moduleHook{module: "alfred", hook: module.Hook{Name: "alfred.cowl", Stop: func(ctx context.Context) error {
			defer hookDone.Done()
			select {
			case <-time.After(4 * time.Second): // a hook that needs 4 s
				finished = true
			case <-ctx.Done():
			}
			return nil
		}}}
		if err := k.stopHooks(t.Context(), []moduleHook{hook}, deadline); err != nil {
			t.Errorf("stopHooks = %v", err)
		}
		hookDone.Wait()
		if !finished {
			t.Error("the hook's Stop was cut off: the writer took the time reserved for the hooks")
		}
		if auditEnd != defaultShutdownBudget-stopReserve(defaultCloseDrain) {
			t.Errorf("the wedged writer ran %v, want its grant, %v", auditEnd, defaultShutdownBudget-stopReserve(defaultCloseDrain))
		}
		if total := time.Since(start); total > defaultShutdownBudget {
			t.Errorf("the stop took %v, past the %v budget", total, defaultShutdownBudget)
		}
	})
}

// TestRun_StopDrainsAFullAuditBacklogWithoutDropping is the cutover harness's
// shape on the real store: 4096 denials from distinct callers sit as open
// folds when Run is told to stop (Run's stop finishes every fold and writes
// them all, 16 Sync commits at the default batch), on the real clock. With
// 24 s of budget left after the tasks (the harness: about 24.5 s) nothing may
// be dropped and Run returns nil; the 3 s slice this replaced dropped them on
// a loaded host.
func TestRun_StopDrainsAFullAuditBacklogWithoutDropping(t *testing.T) {
	h := newSwapHost(t)
	c := h.envConfig(nil)
	c.IdentityBoot = true
	rec := &recorder{}
	c.Notifier = notifier{rec}
	c.Listen = func(o httpapi.ListenOptions, _ http.Handler, _ *slog.Logger) (Server, error) {
		return &fakeServer{rec: rec, stopped: make(chan struct{})}, nil
	}
	c.Exit = func(code int) { rec.add("exit:%d", code) }
	withCore(&c, "core.http.listen", "127.0.0.1:0")
	c.Modules = []module.Module{storageMod("alfred", func(*module.Registrar) error { return nil }, seedStep(1, "cave"))}
	k := h.mustBoot(c)
	ctx, cancel := context.WithCancel(t.Context())
	done := make(chan error, 1)
	go func() { done <- k.Run(ctx) }()
	pollFor(t, func() bool { return rec.index("ready") >= 0 }, "Run never became ready")
	const n = 4096
	for i := range n {
		k.audit.Emit(ctx, audit.Event{
			Action: "core.auth.login", Outcome: audit.Denied, Reason: "bad_password",
			Actor: audit.Actor{UserID: "alfred_pennyworth", ClientAddr: fmt.Sprintf("192.0.2.%d:%d", i%250, i)},
		})
	}
	cancel()
	if err := <-done; err != nil {
		t.Fatalf("Run = %v, want nil: the audit drain had the budget", err)
	}
	rep, err := k.audit.Shutdown(context.Background()) // already stopped: the same stop's report
	if err != nil {
		t.Fatal(err)
	}
	if rep.Dropped != 0 || rep.DroppedTotal != 0 || !rep.Settled {
		t.Errorf("stop report = %+v, want nothing dropped", rep)
	}
}

// TestRun_PostStopAuditEmitsAreLoggedOnce (AUDIT-POST-STOP-EMITS-DURABLE,
// today's visibility): audit events a module hook emits after the writer
// stopped reach no record, and Run's stop says so in ONE ERROR line carrying
// their count, after the hooks stopped. A run where nothing arrives late logs
// no such line.
func TestRun_PostStopAuditEmitsAreLoggedOnce(t *testing.T) {
	const line = "kernel: audit events arrived after the audit writer stopped and were not recorded"
	for _, tc := range []struct {
		name string
		late int
	}{{"three emits after the writer stopped", 3}, {"none", 0}} {
		t.Run(tc.name, func(t *testing.T) {
			h := newSwapHost(t)
			c := h.envConfig(nil)
			c.IdentityBoot = true
			lc := logcapture.New(t)
			c.Logger = lc.Logger()
			rec := &recorder{}
			c.Notifier = notifier{rec}
			c.Listen = func(o httpapi.ListenOptions, _ http.Handler, _ *slog.Logger) (Server, error) {
				return &fakeServer{rec: rec, stopped: make(chan struct{})}, nil
			}
			c.Exit = func(code int) { rec.add("exit:%d", code) }
			withCore(&c, "core.http.listen", "127.0.0.1:0")
			var k *Kernel
			c.Modules = []module.Module{storageMod("alfred", func(r *module.Registrar) error {
				r.Hook(module.Hook{Name: "alfred.late", Stop: func(ctx context.Context) error {
					for i := range tc.late {
						k.audit.Emit(ctx, audit.Event{
							Action: "core.auth.login", Outcome: audit.Denied, Reason: "bad_password",
							Actor: audit.Actor{UserID: "alfred_pennyworth", ClientAddr: fmt.Sprintf("192.0.2.%d:1", i+1)},
						})
					}
					return nil
				}})
				return nil
			}, seedStep(1, "cave"))}
			k = h.mustBoot(c)
			ctx, cancel := context.WithCancel(t.Context())
			done := make(chan error, 1)
			go func() { done <- k.Run(ctx) }()
			pollFor(t, func() bool { return rec.index("ready") >= 0 }, "Run never became ready")
			cancel()
			if err := <-done; err != nil {
				t.Fatalf("Run = %v", err)
			}
			var lines []slog.Record
			for _, r := range lc.Records() {
				if r.Message == line {
					lines = append(lines, r)
				}
			}
			if tc.late == 0 {
				if len(lines) != 0 {
					t.Fatalf("%d post-stop lines with no late emit, want none", len(lines))
				}
				return
			}
			if len(lines) != 1 {
				t.Fatalf("%d post-stop lines, want exactly one", len(lines))
			}
			if lines[0].Level != slog.LevelError {
				t.Errorf("level = %v, want ERROR", lines[0].Level)
			}
			emits := int64(-1)
			lines[0].Attrs(func(a slog.Attr) bool {
				if a.Key == "emits" {
					emits = int64(a.Value.Uint64())
				}
				return true
			})
			if emits != int64(tc.late) {
				t.Errorf("emits = %d, want %d", emits, tc.late)
			}
			if got := k.audit.PostStopEmits(); got != uint64(tc.late) {
				t.Errorf("PostStopEmits = %d, want %d", got, tc.late)
			}
		})
	}
}

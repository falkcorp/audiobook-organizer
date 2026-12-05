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
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	"github.com/cockroachdb/pebble/v2/vfs/errorfs"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/coretest/logcapture"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
)

// TestAuditGrant (05-health §5H.4, the audit writer drain row): the audit stop
// is allotted deadline - reserve, never less than min(auditStopFloor,
// remaining) from now, never past deadline; the writer's context ends
// audit.StopExitWait before that allotment, because Shutdown can return that
// long after its context ends. Where the allotment leaves less than twice the
// exit wait, the exit wait shrinks to half of it, so the grant stays positive.
func TestAuditGrant(t *testing.T) {
	now := time.Unix(2_000_000, 0)
	reserve := stopReserve(defaultCloseDrain) // 2 s + 5 s
	if reserve != 7*time.Second {
		t.Fatalf("stopReserve(%v) = %v, want 7 s (the events close drain and the 5 s module share)", defaultCloseDrain, reserve)
	}
	exit := audit.StopExitWait
	for _, tc := range []struct {
		name      string
		remaining time.Duration
		want      time.Duration // the writer's grant, from now
	}{
		{"the 25 s default allots 18 s", 25 * time.Second, 18*time.Second - exit},
		{"a long budget is not capped at 3 s", time.Hour, time.Hour - reserve - exit},
		{"the 8 s container budget keeps today's 3 s floor as the allotment", 8 * time.Second, auditStopFloor - exit},
		{"just over the floor plus reserve", 10*time.Second + time.Millisecond, 3*time.Second + time.Millisecond - exit},
		{"less than the floor left: what remains is allotted", 2 * time.Second, 2*time.Second - exit},
		{"twice the exit wait left: the whole exit wait still comes off", 2 * exit, exit},
		{"under twice the exit wait: half of it comes off", 1200 * time.Millisecond, 600 * time.Millisecond},
		{"a second left", time.Second, 500 * time.Millisecond},
		{"nothing left", 0, 0},
	} {
		got := auditGrant(now, now.Add(tc.remaining), reserve).Sub(now)
		if got != tc.want {
			t.Errorf("%s: grant = %v, want %v", tc.name, got, tc.want)
		}
	}
	// Past its deadline already: never a grant later than the deadline.
	if got := auditGrant(now, now.Add(-time.Second), reserve); got.After(now.Add(-time.Second)) {
		t.Errorf("a deadline already passed: grant ends %v after it", got.Sub(now.Add(-time.Second)))
	}
	// The grant plus the exit wait fits inside the allotment whenever the
	// allotment leaves at least twice the exit wait, and a grant is positive
	// whenever anything remains: swept over every remainder in 50 ms steps.
	for rem := 50 * time.Millisecond; rem <= 30*time.Second; rem += 50 * time.Millisecond {
		deadline := now.Add(rem)
		allot := deadline.Add(-reserve)
		if floor := now.Add(auditStopFloor); allot.Before(floor) {
			allot = floor
		}
		if allot.After(deadline) {
			allot = deadline
		}
		grant := auditGrant(now, deadline, reserve)
		if !grant.After(now) {
			t.Errorf("remaining %v: grant %v is not positive", rem, grant.Sub(now))
		}
		if allot.Sub(now) >= 2*exit && grant.Add(exit).After(allot) {
			t.Errorf("remaining %v: grant %v plus the %v exit wait ends after the allotment %v", rem, grant.Sub(now), exit, allot.Sub(now))
		}
	}
}

// deafWriter is the audit stop as a real store can behave: it does not notice
// its context until it ends, then takes the writer's exit wait before it
// returns, as Shutdown does when a Sync commit that ignores its context is in
// flight.
func deafWriter(ctx context.Context) error {
	<-ctx.Done()
	time.Sleep(audit.StopExitWait)
	return ctx.Err()
}

// TestRunCoreStops_AuditGrantIsRemainingMinusReserve: runCoreStops hands the
// writer's stop a context that ends audit.StopExitWait before the allotment,
// deadline - reserve (budget 25 s: 17.25 s, not the old fixed 3 s), keeps the
// 3 s floor as the allotment on the 8 s container budget (2.25 s of context),
// and never outlives the deadline. Fake clock.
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
		exit := audit.StopExitWait
		if got := run(25 * time.Second); got != 18*time.Second-exit {
			t.Errorf("audit grant on a 25 s budget = %v, want %v (25 - 2 - 5, less the exit wait)", got, 18*time.Second-exit)
		}
		if got := run(8 * time.Second); got != auditStopFloor-exit {
			t.Errorf("audit grant on an 8 s budget = %v, want the %v floor less the exit wait", got, auditStopFloor)
		}
		if got := run(2 * time.Second); got != 2*time.Second-exit {
			t.Errorf("audit grant on a 2 s budget = %v, want the 2 s that remain less the exit wait", got)
		}
	})
}

// TestRunCoreStops_AuditStopEndsInsideItsAllotment: a writer that takes
// audit.StopExitWait after its context ends (deafWriter) must still be
// finished by the allotment, and so by the shared deadline when the allotment
// was cut to it: a 25 s budget (allotment deadline - reserve), the 8 s
// container budget (the floor) and a 2 s budget (cut to the deadline, the case
// where an unsubtracted grant overruns it by the whole exit wait). Fake clock.
// Where the allotment leaves less than twice the exit wait (a 1 s budget) a
// whole exit wait cannot come off (a grant of zero would drop records for time
// that exists): the stop then overruns the deadline by less than the exit
// wait, and the grant is still positive.
func TestRunCoreStops_AuditStopEndsInsideItsAllotment(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		reserve := stopReserve(defaultCloseDrain)
		for _, tc := range []struct {
			name   string
			budget time.Duration
			end    time.Duration // when the audit stop must be over, from the start
		}{
			{"25 s: deadline less the reserve", 25 * time.Second, 25*time.Second - reserve},
			{"8 s: the floor", 8 * time.Second, auditStopFloor},
			{"2 s: cut to the deadline", 2 * time.Second, 2 * time.Second},
		} {
			start := time.Now()
			err := runCoreStops(t.Context(), start.Add(tc.budget), reserve,
				func(context.Context) error { return nil }, deafWriter)
			if err == nil {
				t.Fatalf("%s: the deaf writer's stop returned nil", tc.name)
			}
			if took := time.Since(start); took != tc.end {
				t.Errorf("%s: the audit stop took %v, want it over at %v, exit wait included", tc.name, took, tc.end)
			}
		}
		start := time.Now()
		var grant time.Duration
		_ = runCoreStops(t.Context(), start.Add(time.Second), reserve, func(context.Context) error { return nil },
			func(ctx context.Context) error {
				d, _ := ctx.Deadline()
				grant = d.Sub(start)
				return deafWriter(ctx)
			})
		if grant <= 0 {
			t.Errorf("a 1 s budget got a grant of %v, want a positive one", grant)
		}
		if over := time.Since(start) - time.Second; over <= 0 || over >= audit.StopExitWait {
			t.Errorf("the 1 s budget's stop overran its deadline by %v, want under the %v exit wait", over, audit.StopExitWait)
		}
	})
}

// TestRunCoreStops_WedgedAuditLeavesTheLaterStepsTheirShare (the wedged
// store): the audit drain never finishes, so it runs to its grant, is then
// told to stop and takes its exit wait (deafWriter), all inside the allotment. The steps after it
// (the workers, then a module hook's Stop) still complete inside the 25 s budget, which is what the reserve is for:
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
			deafWriter) // the commit never returns until the context ends, then the exit wait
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

// TestStopCoreServices_GrantReachesTheAuditWriter (the join between the
// kernel's grant and the writer): the kernel's real stop path, over a real
// audit store on a disk whose syncs are slow, with a backlog that needs
// longer than the writer's own 5 s drainBudget and far less than the grant.
// Everything must be written and nothing dropped, which only holds when
// stopAudit passes the grant's context to Shutdown: a stop that handed the
// writer a deadline-less context (the old 5 s cap) cuts the drain at 4.5 s and
// drops the rest. Real clock, because Pebble's goroutines cannot block inside
// a synctest bubble; the scenario costs about six seconds.
func TestStopCoreServices_GrantReachesTheAuditWriter(t *testing.T) {
	const (
		backlog   = 7
		syncDelay = 800 * time.Millisecond // per commit: 7 commits take 5.6 s, past drainBudget (5 s)
	)
	var slow atomic.Bool
	slowSync := errorfs.InjectorFunc(func(op errorfs.Op) error {
		if slow.Load() && (op.Kind == errorfs.OpFileSync || op.Kind == errorfs.OpFileSyncData || op.Kind == errorfs.OpFileSyncTo) {
			time.Sleep(syncDelay)
		}
		return nil
	})
	db := bootAuditDBOn(t, storage.FSOf(errorfs.Wrap(vfs.NewMem(), slowSync)), auditOwnerSpec())
	ks, ok := db.Keyspace(auditOwnerID)
	if !ok {
		t.Fatal("no audit keyspace")
	}
	// BatchMax 1: one Sync commit per record, so the backlog costs backlog
	// commits. The default coalescing window (1 min) keeps the denials open as
	// folds until the stop finishes them all at once.
	s, err := audit.New(t.Context(), audit.Options{BatchMax: 1}, audit.Deps{Keyspace: ks, Seq: ks.Sequence(auditSeqName), Log: slog.New(slog.DiscardHandler)})
	if err != nil {
		t.Fatal(err)
	}
	k := &Kernel{audit: s, log: slog.New(slog.DiscardHandler)}
	if err := k.startCoreServices(t.Context()); err != nil {
		t.Fatal(err)
	}
	for i := range backlog {
		s.Emit(t.Context(), audit.Event{
			Action: "core.auth.login", Outcome: audit.Denied, Reason: "bad_password",
			Actor: audit.Actor{UserID: "alfred_pennyworth", ClientAddr: fmt.Sprintf("192.0.2.%d:1", i+1)},
		})
	}
	slow.Store(true)
	t.Cleanup(func() { slow.Store(false) })
	start := time.Now()
	err = k.stopCoreServices(t.Context(), start.Add(defaultShutdownBudget))
	took := time.Since(start)
	slow.Store(false)
	if err != nil {
		t.Fatalf("stopCoreServices = %v, want nil: the grant covered the backlog", err)
	}
	if took <= 5*time.Second {
		t.Fatalf("the stop took %v, not past the writer's own 5 s drain budget: the scenario proves nothing", took)
	}
	rep, err := s.Shutdown(t.Context()) // already stopped: the same stop's report
	if err != nil {
		t.Fatal(err)
	}
	if rep.Dropped != 0 || rep.DroppedTotal != 0 || !rep.Settled {
		t.Errorf("stop report = %+v after %v, want nothing dropped", rep, took)
	}
	written := 0
	for _, err := range s.Query(t.Context(), audit.Filter{ActionPrefix: "core.auth.login", Limit: audit.MaxQueryLimit}) {
		if err != nil {
			t.Fatal(err)
		}
		written++
	}
	if written != backlog {
		t.Errorf("%d of %d backlog records written", written, backlog)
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

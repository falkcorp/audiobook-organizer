// file: core/internal/scheduler/window_run_test.go
// guid: 3f5b8f0e-8a7d-4c1e-b6f2-9d0a4e7c2b13

package scheduler

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// fakeHost is a window run's RC as runWindow sees it, for the cases that never
// start a member (a canceled run, a kind that is no window): it carries no run
// context, and a member start from it is refused (a schedule-origin start that
// names a parent must come from inside that run). Await answers from outcomes by
// the awaited run's kind (succeeded when absent) and calls onAwait first.
type fakeHost struct {
	ctx      context.Context
	id       tasks.RunID
	trigger  tasks.Trigger
	st       tasks.Stores
	outcomes map[tasks.Kind]tasks.Outcome
	awaitErr error
	onAwait  func(k tasks.Kind)
	awaited  []tasks.Kind
}

func (h *fakeHost) Context() context.Context { return h.ctx }
func (h *fakeHost) RunID() tasks.RunID       { return h.id }
func (h *fakeHost) Kind() tasks.Kind         { return tasks.WindowNightly }
func (h *fakeHost) Trigger() tasks.Trigger   { return h.trigger }
func (h *fakeHost) Log() *slog.Logger        { return quietLog() }

func (h *fakeHost) Await(ref tasks.RunRef) (tasks.Outcome, error) {
	r, err := h.st.Runs.Get(h.ctx, ref.ID)
	if err != nil {
		return tasks.Outcome{}, err
	}
	h.awaited = append(h.awaited, r.Kind)
	if h.onAwait != nil {
		h.onAwait(r.Kind)
	}
	if h.awaitErr != nil {
		return tasks.Outcome{}, h.awaitErr
	}
	if o, ok := h.outcomes[r.Kind]; ok {
		return o, nil
	}
	return tasks.Outcome{State: tasks.StateSucceeded}, nil
}

// parkSignal is a readiness component nothing reports. A member that declares it
// as Ready stays queued under a parked fixture (fixtureOpts.park), so the runs a
// window starts stay active, as they were when no executor dispatched them.
const parkSignal tasks.ReadySignal = "gotham.parked"

// storageOnlyHealth is a readiness registry in which core.storage alone is Up.
func storageOnlyHealth(t testing.TB) *health.Registry {
	t.Helper()
	reg := health.NewRegistry()
	rep, err := reg.Register(health.Check{ID: health.ComponentID(tasks.SignalStorage), Title: "Storage", Readiness: true})
	if err != nil {
		t.Fatalf("register storage: %v", err)
	}
	rep.Report(health.Result{Status: health.StatusUp})
	return reg
}

// windowHooks is what a test wants of one run of the window kind's body that the
// real RC cannot give it: the Await answers (members are parked, so none ends of
// itself), a callback at each Await, and the error runWindow returned (the
// executor reduces it to a string). The body is the real one, under the real
// executor: the run context is the executor's, so every member start is judged by
// the same origin rules a production window run is.
type windowHooks struct {
	outcomes map[tasks.Kind]tasks.Outcome
	awaitErr error
	onAwait  func(k tasks.Kind)
	// before runs in the body, before runWindow: a change made here lands
	// between the run's fire and its run, whenever the executor dispatches it.
	before func()

	mu      sync.Mutex
	awaited []tasks.Kind
	err     error
	done    chan struct{}
}

func newWindowHooks() *windowHooks { return &windowHooks{done: make(chan struct{})} }

// hookedHost is the real RC with Await answered by the hooks.
type hookedHost struct {
	*tasks.RC
	hk *windowHooks
	st tasks.Stores
}

func (h hookedHost) Await(ref tasks.RunRef) (tasks.Outcome, error) {
	r, err := h.st.Runs.Get(h.Context(), ref.ID)
	if err != nil {
		return tasks.Outcome{}, err
	}
	h.hk.mu.Lock()
	h.hk.awaited = append(h.hk.awaited, r.Kind)
	h.hk.mu.Unlock()
	if h.hk.onAwait != nil {
		h.hk.onAwait(r.Kind)
	}
	if h.hk.awaitErr != nil {
		return tasks.Outcome{}, h.hk.awaitErr
	}
	if o, ok := h.hk.outcomes[r.Kind]; ok {
		return o, nil
	}
	return tasks.Outcome{State: tasks.StateSucceeded}, nil
}

// windowBody is the body of the fixture's window kinds: the real RunWindow over
// the executor's RC, or, while a test has installed hooks, runWindow over a host
// that answers Await from them.
func (f *fixture) windowBody(rc *tasks.RC) error {
	f.hookMu.Lock()
	hk := f.hooks
	f.hooks = nil
	f.hookMu.Unlock()
	if hk == nil {
		return f.scheduler().RunWindow(rc)
	}
	if hk.before != nil {
		hk.before()
	}
	err := f.scheduler().runWindow(hookedHost{RC: rc, hk: hk, st: f.st})
	hk.mu.Lock()
	hk.err = err
	hk.mu.Unlock()
	close(hk.done)
	return err
}

// runWindowOnce runs the next run of the window kind through the real executor
// with hk's hooks and returns what the body returned. It must run inside a
// synctest bubble (the fixture's clock is 2026, the executor's deadlines count
// from it). start, when set, starts that run (a person's manual start); nil lets
// the scheduler's queued window run be the one that dispatches.
func (f *fixture) runWindowOnce(hk *windowHooks, start func() (tasks.RunRef, error)) error {
	f.t.Helper()
	f.armWindow(hk)
	return f.awaitWindow(hk, start)
}

// armWindow installs hk for the next run of the window kind the executor
// dispatches. Once the executor is running it dispatches a run as soon as it
// is queued, so a test that queues one with f.poll arms first: hooks installed
// after the poll can lose that race, and the run then goes through the real
// RunWindow instead.
func (f *fixture) armWindow(hk *windowHooks) {
	f.hookMu.Lock()
	f.hooks = hk
	f.hookMu.Unlock()
}

// awaitWindow is runWindowOnce after armWindow: it starts the executor if it
// is not running yet, starts the window run when start is set, and waits for
// the run to end.
func (f *fixture) awaitWindow(hk *windowHooks, start func() (tasks.RunRef, error)) error {
	f.t.Helper()
	if !f.running {
		if err := f.x.Run(context.Background()); err != nil {
			f.t.Fatalf("executor Run: %v", err)
		}
		f.running = true
	}
	var id tasks.RunID
	if start != nil {
		ref, err := start()
		if err != nil {
			f.t.Fatalf("start the window: %v", err)
		}
		id = ref.ID
	} else {
		rs := runsOf(f.t, f.st, tasks.WindowNightly)
		if len(rs) == 0 {
			f.t.Fatal("no window run to run")
		}
		id = rs[len(rs)-1].ID
	}
	for range 200 {
		time.Sleep(100 * time.Millisecond) // bubble time: one dispatch tick
		synctest.Wait()
		r, err := f.st.Runs.Get(context.Background(), id)
		if err != nil {
			f.t.Fatal(err)
		}
		if r.State.Terminal() {
			select {
			case <-hk.done:
			default:
				f.t.Fatalf("window run %s ended %s (%q) without its body running", id, r.State, r.Error)
			}
			hk.mu.Lock()
			defer hk.mu.Unlock()
			return hk.err
		}
	}
	f.t.Fatalf("window run %s did not end", id)
	return nil
}

// pickyStarter refuses StartIn for one kind.
type pickyStarter struct {
	tasks.Stager
	refuse tasks.Kind
}

func (p pickyStarter) StartIn(ctx context.Context, b *storage.Batch, k tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	if k == p.refuse {
		return tasks.RunRef{}, errors.New("penguin: refused")
	}
	return p.Stager.StartIn(ctx, b, k, req)
}

const (
	alpha   tasks.Kind = "gotham.alpha"
	bravo   tasks.Kind = "gotham.bravo"
	charlie tasks.Kind = "gotham.charlie"
	delta   tasks.Kind = "gotham.delta"
	echo    tasks.Kind = "gotham.echo"
)

// windowFixture: five gotham kinds in the nightly window (01-04 UTC); the
// window has fired once, and its queued run is the parent the members start
// under. The members stay queued (fixtureOpts.live), so what a window run starts
// is still there to fold into or be finished by the test.
func windowFixture(t *testing.T, gate *bool) (*fixture, tasks.RunID) {
	t.Helper()
	return windowFixtureWith(t, gate, true, false)
}

// liveWindowFixture is windowFixture with the executor dispatching the members.
func liveWindowFixture(t *testing.T, gate *bool) (*fixture, tasks.RunID) {
	t.Helper()
	return windowFixtureWith(t, gate, true, true)
}

// liveWindowFixtureOpening is liveWindowFixture, and when open is false it stops
// before the poll that opens the window, so no scheduled window run exists (the
// run ID returned is empty): a test that starts the window itself needs the kind
// idle.
func liveWindowFixtureOpening(t *testing.T, gate *bool, open bool) (*fixture, tasks.RunID) {
	t.Helper()
	return windowFixtureWith(t, gate, open, true)
}

// windowFixtureWith builds the window fixture; live lets the members dispatch
// (fixtureOpts.live).
func windowFixtureWith(t *testing.T, gate *bool, open, live bool) (*fixture, tasks.RunID) {
	t.Helper()
	key := func(k tasks.Kind) string {
		return "modules.gotham.night.schedules." + strings.TrimPrefix(string(k), "gotham.")
	}
	defs := []tasks.Definition{
		gotham(alpha, tasks.ScheduleFromConfig(key(alpha))),
		gotham(bravo, tasks.ScheduleFromConfig(key(bravo))),
		gotham(charlie, tasks.ScheduleFromConfig(key(charlie)).When(func() bool { return *gate })),
		gotham(delta, tasks.ScheduleFromConfig(key(delta))),
		gotham(echo, tasks.ScheduleFromConfig(key(echo))),
	}
	f := newFixture(t, defs, fixtureOpts{
		schedules: map[string]tasks.ScheduleConfig{
			key(alpha):   {Enabled: true, Window: "nightly", Order: 2},
			key(bravo):   {Enabled: true, Window: "nightly", Order: 1},
			key(charlie): {Enabled: true, Window: "nightly", Order: 1},
			key(delta):   {Enabled: true, Window: "nightly", Order: 3},
			key(echo):    {Enabled: false, Window: "nightly", Order: 0}, // disabled: not a member
		},
		windows: map[string]WindowConfig{"nightly": {Start: 1, End: 4, Enabled: true}},
		live:    live,
	})
	f.boot(day(1, 12, 0))
	f.poll(day(1, 12, 0))
	if !open {
		f.rec.take()
		return f, ""
	}
	f.poll(day(2, 1, 0))
	rs := runsOf(t, f.st, tasks.WindowNightly)
	if len(rs) != 1 || rs[0].Trigger != tasks.TriggerWindow {
		t.Fatalf("window runs %+v", rs)
	}
	f.rec.take()
	return f, rs[0].ID
}

// TestRunWindow_OrderSkipsAndFailures: a window run starts its members one
// after another in (Order, kind) order, each a child of the window run with
// trigger window; it skips a member whose gate is closed and one already
// active, and reports the members that failed to start or did not succeed. The
// body runs under the real executor (its run context is what the stager checks a
// member start against); the members stay queued.
func TestRunWindow_OrderSkipsAndFailures(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := true
		f, parent := windowFixture(t, &gate)
		s := f.scheduler()
		if got := s.Members("nightly"); !slices.Equal(got, []tasks.Kind{bravo, charlie, alpha, delta}) {
			t.Fatalf("Members = %v, want bravo charlie alpha delta", got)
		}
		f.setNow(day(2, 1, 1))
		h := newWindowHooks()
		if err := f.runWindowOnce(h, nil); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(h.awaited, []tasks.Kind{bravo, charlie, alpha, delta}) {
			t.Fatalf("awaited %v", h.awaited)
		}
		for _, k := range h.awaited {
			rs := runsOf(t, f.st, k)
			if len(rs) != 1 || rs[0].Parent != parent || rs[0].Trigger != tasks.TriggerWindow {
				t.Fatalf("%s runs %+v, want one child of the window run", k, rs)
			}
		}
		f.rec.take()

		// Second opening: charlie gated off, alpha still active (folded), delta
		// fails, bravo cannot start.
		f.finish(bravo, tasks.StateSucceeded)
		f.finish(charlie, tasks.StateSucceeded)
		f.finish(delta, tasks.StateSucceeded)
		gate = false
		f.wrap = func(o *Options) { o.Starter = pickyStarter{Stager: o.Starter, refuse: bravo} }
		f.boot(day(3, 1, 0))
		h = newWindowHooks()
		h.outcomes = map[tasks.Kind]tasks.Outcome{delta: {State: tasks.StateFailed, Err: "joker"}}
		// Arm and empty the recorder before the poll: the running executor
		// dispatches the new window run at once, so its members' events can
		// arrive before the poll returns.
		f.armWindow(h)
		f.rec.take()
		f.poll(day(3, 1, 0)) // the window opens again: a new window run
		err := f.awaitWindow(h, nil)
		if err == nil || !strings.Contains(err.Error(), "2 of 4 members did not succeed: gotham.bravo, gotham.delta") {
			t.Fatalf("runWindow = %v", err)
		}
		if !slices.Equal(h.awaited, []tasks.Kind{delta}) {
			t.Fatalf("awaited %v, want delta alone", h.awaited)
		}
		got := slices.DeleteFunc(f.rec.take(), func(e string) bool {
			// The poll's own events: the window opened, its run was queued.
			return strings.Contains(e, " window nightly [") || strings.Contains(e, " "+string(tasks.WindowNightly)+" ")
		})
		if len(got) != 3 || !strings.Contains(got[0], "failed gotham.bravo window") ||
			!strings.Contains(got[1], "fold gotham.alpha window") || !strings.Contains(got[2], "enqueue gotham.delta window") {
			t.Fatalf("observed %q", got)
		}
	})
}

// TestRunWindow_ClosesMidRun: a scheduled window run stops starting members
// once the window has closed; a manual run (HEAD's ignore_window) runs them
// all.
func TestRunWindow_ClosesMidRun(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := true
		f, _ := windowFixture(t, &gate)
		h := newWindowHooks()
		h.onAwait = func(tasks.Kind) { f.setNow(day(2, 4, 0)) }
		f.setNow(day(2, 3, 59))
		if err := f.runWindowOnce(h, nil); err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(h.awaited, []tasks.Kind{bravo}) {
			t.Fatalf("scheduled run after the window closed: awaited %v, want bravo alone", h.awaited)
		}
		f.finish(bravo, tasks.StateSucceeded)
		h = newWindowHooks()
		f.setNow(day(2, 12, 0))
		err := f.runWindowOnce(h, func() (tasks.RunRef, error) {
			return f.x.Start(operatorCtx(), tasks.WindowNightly, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerManual})
		})
		if err != nil {
			t.Fatal(err)
		}
		if !slices.Equal(h.awaited, []tasks.Kind{bravo, charlie, alpha, delta}) {
			t.Fatalf("manual run: awaited %v", h.awaited)
		}

		// A window disabled between its fire and its run counts as closed for a
		// scheduled run.
		for _, k := range []tasks.Kind{alpha, bravo, charlie, delta} {
			f.finish(k, tasks.StateSucceeded)
		}
		h = newWindowHooks()
		h.before = func() { f.cfg.setWindow("nightly", WindowConfig{Start: 1, End: 4}) }
		f.armWindow(h)       // before the poll: the running executor dispatches its run at once
		f.poll(day(3, 2, 0)) // the next opening fires: a queued window run
		if err := f.awaitWindow(h, nil); err != nil || len(h.awaited) != 0 {
			t.Fatalf("disabled window: %v, awaited %v", err, h.awaited)
		}
	})
}

// TestRunWindow_Errors: an Await error ends the run with it; a canceled run
// stops before the next member; a non-window kind is refused. The last two never
// start a member, so they run on a bare host.
func TestRunWindow_Errors(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		gate := true
		f, parent := windowFixture(t, &gate)
		s := f.scheduler()
		f.setNow(day(2, 1, 1))
		cave := errors.New("cave-in")
		h := newWindowHooks()
		h.awaitErr = cave
		if err := f.runWindowOnce(h, nil); !errors.Is(err, cave) {
			t.Fatalf("Await error: %v", err)
		}
		ctx, cancel := context.WithCancelCause(context.Background())
		cancel(cave)
		bare := &fakeHost{ctx: ctx, id: parent, trigger: tasks.TriggerWindow, st: f.st}
		if err := s.runWindow(bare); !errors.Is(err, cave) {
			t.Fatalf("canceled: %v", err)
		}
		if err := s.runWindow(notWindow{bare}); err == nil || !strings.Contains(err.Error(), "is not a window kind") {
			t.Fatalf("non-window kind: %v", err)
		}
	})
}

type notWindow struct{ *fakeHost }

func (notWindow) Kind() tasks.Kind { return "gotham.alpha" }

// TestPollWindow_Rules: a window fires only when enabled with valid hours;
// it folds into its own active run.
func TestPollWindow_Rules(t *testing.T) {
	gate := true
	f, _ := windowFixture(t, &gate)
	f.cfg.setWindow("nightly", WindowConfig{Start: 1, End: 25, Enabled: true})
	f.poll(day(3, 1, 0))
	if f.rec.errCount(tasks.WindowNightly) != 1 {
		t.Fatal("invalid window hours were not counted")
	}
	f.cfg.setWindow("nightly", WindowConfig{Start: 1, End: 4, Enabled: true})
	f.poll(day(3, 1, 1)) // the first opening's run is still queued: fold
	got := f.rec.take()
	if len(got) != 2 || !strings.Contains(got[1], "fold core.window.nightly window") {
		t.Fatalf("observed %q", got)
	}
	if rs := runsOf(t, f.st, tasks.WindowNightly); len(rs) != 1 {
		t.Fatalf("%d window runs, want 1", len(rs))
	}
}

// TestPollWindow_DeletedEntryIsCounted: a window kind whose config entry is
// gone (core.tasks.windows.<name> removed) never runs, and every poll counts
// it as a schedule error instead of skipping it silently.
func TestPollWindow_DeletedEntryIsCounted(t *testing.T) {
	gate := true
	f, _ := windowFixture(t, &gate)
	f.cfg.dropWindow("nightly")
	f.poll(day(3, 1, 0))
	f.poll(day(3, 1, 1))
	if n := f.rec.errCount(tasks.WindowNightly); n != 2 {
		t.Fatalf("schedule_errors for a deleted window entry = %d, want 2 (one per poll)", n)
	}
	if got := f.rec.take(); len(got) != 0 {
		t.Fatalf("a deleted window fired: %q", got)
	}
}

// TestWindowDefinition: the window kind's definition is core plumbing.
func TestWindowDefinition(t *testing.T) {
	d := WindowDefinition("nightly", nil)
	c := tasks.CommonOf(d)
	if d.Kind() != tasks.WindowNightly || c.Priority != tasks.PrioritySystem || c.Resume != tasks.ResumeDrop ||
		c.Timeout != 12*time.Hour || !c.Effects.IsReadOnly() || c.Schedule != nil {
		t.Fatalf("definition %s %+v", d.Kind(), c)
	}
}

func (h *fakeHost) SuccessSummary(string) {}

func TestWindowSummary(t *testing.T) {
	if got := windowSummary(0, 4); got != "no maintenance jobs started" {
		t.Error(got)
	}
	if got := windowSummary(2, 4); got != "2 of 4 maintenance jobs ran" {
		t.Error(got)
	}
}

// file: core/internal/scheduler/window.go
// guid: 595ea63d-e3fd-4e96-98e7-440412a07142

package scheduler

import (
	"context"
	"fmt"
	"log/slog"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/mediacore/internal/schedspec"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// Maintenance windows (05-tasks 5T.3.8, 5T.8.2 row maintenance.window). A
// window is core.tasks.windows.<name>: hours in core.tasks.timezone and an
// enable flag. Its kind, core.window.<name> (declared by core/tasks, the one
// owner), is fired by this scheduler once per opening, and its run starts the
// window's members, the kinds whose ScheduleConfig.Window names it, a few at a
// time by priority (RunWindow). A window-only member's own clock is not
// polled; a member that also sets Every (owner ruling 2026-11-20) is polled on
// its interval as well, the window never stamps that clock, and a start that
// finds the member's run active folds into it ("already active; skipped").
//
// Once per opening: a window's clock always holds the start instant of an
// opening, never a poll time. A fire stamps LastDue with the start of the
// opening it fires for; the first sight stamps the start of the most recent
// opening at or before now, so a window first seen inside an opening does not
// run until the next one (no boot stampede), and one first seen outside runs
// at its next opening. The clock fires when the poll is inside an opening
// whose local start date is after the local date of LastDue. Comparing dates,
// not instants, keeps the cutover's import working: HEAD's
// maintenance_window_last_run is a local date (maintenance.go's
// hasRunToday), imported as LastDue = local midnight of that date (5T.8.3),
// so a window HEAD ran on day D is not run again in D's opening. Because
// LastDue is an opening start, a window that wraps midnight (23-4) compares
// the opening's own start date on both sides: a restart after midnight inside
// an opening does not fire it twice, and the next night's opening fires.
//
// DST: an opening starts at Start:00 local, resolved by schedspec.WallInstant.
// A start hour the zone skips (02:00 on a US spring-forward day) resolves to
// the transition (03:00 daylight), so a window 2-4 opens at 03:00 that day; a
// window that lies wholly inside the gap (2-3) has no local hour inside it
// that day and does not open. A repeated start hour (fall back) opens once,
// at its first occurrence.

// windowOpen reports whether now is inside w, and the instant the opening it
// is in began. The hours wrap midnight when End <= Start (Start == End is the
// whole day), as HEAD's IsInMaintenanceWindowAt.
func windowOpen(now time.Time, w WindowConfig, loc *time.Location) (in bool, opened time.Time) {
	l := now.In(loc)
	h := l.Hour()
	y, mo, d := l.Date()
	if w.Start < w.End {
		if h < w.Start || h >= w.End {
			return false, time.Time{}
		}
		return true, schedspec.WallInstant(y, mo, d, w.Start, 0, loc)
	}
	switch {
	case h >= w.Start:
		return true, schedspec.WallInstant(y, mo, d, w.Start, 0, loc)
	case h < w.End:
		return true, schedspec.WallInstant(y, mo, d-1, w.Start, 0, loc)
	}
	return false, time.Time{}
}

// lastOpening is the start of the most recent opening of w at or before now:
// today's Start:00 local if it has passed, else yesterday's.
func lastOpening(now time.Time, w WindowConfig, loc *time.Location) time.Time {
	y, mo, d := now.In(loc).Date()
	if t := schedspec.WallInstant(y, mo, d, w.Start, 0, loc); !t.After(now) {
		return t
	}
	return schedspec.WallInstant(y, mo, d-1, w.Start, 0, loc)
}

// localDate is t's calendar date in loc, comparable as an int.
func localDate(t time.Time, loc *time.Location) int {
	y, mo, d := t.In(loc).Date()
	return y*10000 + int(mo)*100 + d
}

// decideWindow is one due check of a window's clock.
func decideWindow(prev tasks.Clock, had bool, now time.Time, w WindowConfig, loc *time.Location) decision {
	hash := hashOf("window_hours", fmt.Sprint(w.Start, w.End), loc.String())
	if !had {
		return decision{write: true, next: tasks.Clock{LastDue: lastOpening(now, w, loc), ScheduleHash: hash}}
	}
	in, opened := windowOpen(now, w, loc)
	if !w.Enabled || !in {
		return decision{}
	}
	if localDate(prev.LastDue, loc) >= localDate(opened, loc) {
		return decision{}
	}
	next := prev
	next.LastDue = opened
	next.ScheduleHash = hash
	return decision{write: true, next: next, fire: true, dueAt: opened, at: now}
}

// validWindowHours reports hours inside 0-23.
func validWindowHours(w WindowConfig) bool {
	return w.Start >= 0 && w.Start <= 23 && w.End >= 0 && w.End <= 23
}

// pollWindow is one due check of window name.
func (s *Scheduler) pollWindow(ctx context.Context, name string, now time.Time) {
	kind := tasks.WindowKind(name)
	w, ok := s.opts.Config.Window(name)
	if !ok {
		// The window kind was registered from an entry that is gone: its
		// members never run. Counted and logged at every poll, like any
		// other schedule value the scheduler cannot run.
		s.scheduleError(kind, fmt.Errorf("%w: core.tasks.windows.%s is not set; its window kind and members do not run", errConfig, name))
		return
	}
	if !w.Enabled {
		return
	}
	if !validWindowHours(w) {
		s.scheduleError(kind, fmt.Errorf("%w: window %s hours %d-%d are outside 0-23", errConfig, name, w.Start, w.End))
		return
	}
	members := s.members(name)
	start := func(ctx context.Context, b *storage.Batch) (tasks.RunRef, bool, error) {
		ref, err := s.opts.Starter.StartIn(ctx, b, kind, tasks.StartRequest{Mode: tasks.ModeRequestLive, Trigger: tasks.TriggerWindow})
		return ref, ref.Existing, err
	}
	var obs Observer
	if s.opts.Observer != nil {
		obs = &windowObserver{Observer: s.opts.Observer, name: name, members: members}
	}
	s.commitFire(ctx, kind, tasks.TriggerWindow, func(prev tasks.Clock, had bool) (decision, error) {
		return decideWindow(prev, had, now, w, s.opts.Location), nil
	}, start, obs)
}

// member is one window member, as the current config states it.
type member struct {
	e        entry
	order    int
	priority int
}

// members are the kinds whose current ScheduleConfig is enabled and joins
// window name, not held: the higher Priority first, then in (Order, kind) order
// (HEAD's MaintenanceOrder).
func (s *Scheduler) members(name string) []member {
	var out []member
	for _, e := range s.entries {
		if s.held(e.kind) || e.sched.ConfigKey() == "" {
			continue
		}
		c, err := s.opts.Config.Schedule(e.sched.ConfigKey())
		if err != nil || !c.Enabled || c.Window != name {
			continue
		}
		if _, err := effectiveOf(c, s.opts.Poll, s.opts.Location); err != nil {
			continue
		}
		out = append(out, member{e: e, order: c.Order, priority: c.WindowPriority()})
	}
	slices.SortStableFunc(out, func(a, b member) int {
		if a.priority != b.priority {
			return b.priority - a.priority
		}
		if a.order != b.order {
			return a.order - b.order
		}
		return cmpKind(a.e.kind, b.e.kind)
	})
	return out
}

// Members are the kinds window name's run would start now, in order: the
// window's reachability, which the schedule-parity harness compares with
// HEAD's maintenance order. It is read before the When and WindowWhen
// gates, so a member whose gate is closed is listed: the executor's
// window-start permission check reads it, and a gate may open before the
// run reaches that member. The WindowOpened observation is post-gate.
func (s *Scheduler) Members(name string) []tasks.Kind {
	ms := s.members(name)
	out := make([]tasks.Kind, len(ms))
	for i, m := range ms {
		out[i] = m.e.kind
	}
	return out
}

// windowHost is what the window body needs of its run; *tasks.RC provides it.
type windowHost interface {
	SuccessSummary(string)
	Context() context.Context
	RunID() tasks.RunID
	Kind() tasks.Kind
	Trigger() tasks.Trigger
	Await(ref tasks.RunRef) (tasks.Outcome, error)
	Log() *slog.Logger
}

// RunWindow is the body of a window kind's run (WindowDefinition). It keeps up to
// WindowConfig.Parallel jobs going and picks the next one each time a place is
// free, from settings and queue as they are then:
//
//   - first the runs that wait for this window (tasks.StartRequest.Window), work
//     somebody asked for or approved once, by their own Priority and then age;
//   - then the window's members not started tonight, by nightPriority.
//
// A member is skipped when its When gate or its WindowWhen gate is closed or a run
// of it is already active (HEAD: "already running, skipping"); a scheduled run
// stops starting jobs once the window has closed (a manual start, HEAD's
// ignore_window, runs them all) and waits for those it started. Two jobs that
// write the same things never overlap: the dispatcher queues the second. Each
// member is started through the executor's StartIn, so it runs as its own module's
// system actor, with the window run as its parent and trigger window. It returns
// an error naming the jobs that failed.
func (s *Scheduler) RunWindow(rc *tasks.RC) error { return s.runWindow(rc) }

// windowJob is one job a window run started.
type windowJob struct {
	kind tasks.Kind
	out  tasks.Outcome
	err  error // the wait for it ended early
}

func (s *Scheduler) runWindow(h windowHost) error {
	ctx := h.Context()
	name, ok := tasks.WindowName(h.Kind())
	if !ok {
		return fmt.Errorf("scheduler: %s is not a window kind", h.Kind())
	}
	scheduled := h.Trigger() == tasks.TriggerWindow
	h.Log().Info("maintenance window starting", "window", name, "members", len(s.members(name)))
	var (
		completed, total, running int
		failed                    []string
		closed                    bool
		seen                      = map[tasks.Kind]bool{} // members started, skipped or gated tonight
		ended                     = make(chan windowJob)
	)
	follow := func(kind tasks.Kind, ref tasks.RunRef) {
		total++
		running++
		go func() {
			out, err := h.Await(ref)
			ended <- windowJob{kind: kind, out: out, err: err}
		}()
	}
	var stop error
	for {
		w, _ := s.opts.Config.Window(name)
		for stop == nil && !closed && running < max(w.Parallel, 1) {
			if ctx.Err() != nil {
				stop = context.Cause(ctx)
				break
			}
			if in, _ := windowOpen(s.opts.Now(), w, s.opts.Location); scheduled && (!w.Enabled || !in) {
				closed = true
				if rest := s.notStarted(name, seen); len(rest) > 0 {
					h.Log().Warn("maintenance window closed; members not started", "window", name, "skipped", strings.Join(rest, ", "))
				}
				break
			}
			if rec, ok := s.releaseWaiting(ctx, h, name); ok {
				follow(rec.Kind, tasks.RunRef{ID: rec.ID})
				continue
			}
			m, ok := s.nextMember(ctx, name, seen)
			if !ok {
				break
			}
			seen[m.e.kind] = true
			if !m.e.sched.WindowOpen() {
				total++
				h.Log().Info("window member gated off; skipped", "kind", string(m.e.kind))
				continue
			}
			ref, folded, err := s.startMember(ctx, h, m)
			switch {
			case err != nil:
				total++
				h.Log().Warn("window member not started", "kind", string(m.e.kind), "err", err)
				failed = append(failed, string(m.e.kind))
			case folded:
				total++
				h.Log().Info("window member already active; skipped", "kind", string(m.e.kind), "run", string(ref.ID))
			default:
				follow(m.e.kind, ref)
			}
		}
		if running == 0 {
			break
		}
		j := <-ended // a canceled run's waits end by themselves, with ctx's cause
		running--
		switch {
		case j.err != nil:
			if stop == nil {
				stop = j.err
			}
		case j.out.State == tasks.StateSucceeded:
			completed++
		default:
			failed = append(failed, string(j.kind))
		}
	}
	if stop != nil {
		return stop
	}
	if closed {
		total += len(s.notStarted(name, seen))
	}
	if len(failed) > 0 {
		return fmt.Errorf("scheduler: window %s: %d of %d members did not succeed: %s",
			name, len(failed), total, strings.Join(failed, ", "))
	}
	h.SuccessSummary(windowSummary(completed, total))
	return nil
}

// notStarted is the members of window name that are not in seen, in order.
func (s *Scheduler) notStarted(name string, seen map[tasks.Kind]bool) []string {
	var out []string
	for _, m := range s.members(name) {
		if !seen[m.e.kind] {
			out = append(out, string(m.e.kind))
		}
	}
	return out
}

// releaseWaiting lets the first run that waits for window name go ahead. One that
// moved since it was read (canceled, say) is passed over.
func (s *Scheduler) releaseWaiting(ctx context.Context, h windowHost, name string) (tasks.RunRecord, bool) {
	if s.opts.Queue == nil {
		return tasks.RunRecord{}, false
	}
	for _, rec := range s.opts.Queue.WaitingForWindow(ctx, name) {
		if err := s.opts.Queue.ReleaseToWindow(ctx, rec.ID); err != nil {
			h.Log().Warn("a run that waited for this window was not released", "kind", string(rec.Kind), "run", string(rec.ID), "err", err)
			continue
		}
		return rec, true
	}
	return tasks.RunRecord{}, false
}

// nextMember is the member of window name to start next: the highest
// nightPriority of those not in seen, in (Order, kind) order among equals.
func (s *Scheduler) nextMember(ctx context.Context, name string, seen map[tasks.Kind]bool) (member, bool) {
	var best member
	top := -1
	for _, m := range s.members(name) {
		if seen[m.e.kind] {
			continue
		}
		if p := s.nightPriority(ctx, m); p > top {
			best, top = m, p
		}
	}
	return best, top >= 0
}

// waitBonus is what a member gains for each night it was left out, and
// maxWaitBonus the most it can gain.
const (
	waitBonus    = 5
	maxWaitBonus = 25
)

// nightPriority is m's configured priority, raised while the window keeps closing
// before its turn, so a low one is not left out for ever. A member that never ran
// has no wait to measure and keeps the configured one.
func (s *Scheduler) nightPriority(ctx context.Context, m member) int {
	q := tasks.RunQuery{Kinds: []tasks.Kind{m.e.kind}, Limit: 1}
	for rec, err := range s.opts.Stores.Runs.List(ctx, q) {
		if err != nil {
			break
		}
		missed := int(s.opts.Now().Sub(rec.Created)/(24*time.Hour)) - 1
		return m.priority + min(max(missed, 0)*waitBonus, maxWaitBonus)
	}
	return m.priority
}

// startMember starts m's run as a child of the window run h.
func (s *Scheduler) startMember(ctx context.Context, h windowHost, m member) (ref tasks.RunRef, folded bool, err error) {
	start := s.startFor(m.e, tasks.TriggerWindow, h.RunID())
	err = s.opts.Starter.WriteRuns(ctx, s.open, func(ctx context.Context, b *storage.Batch) error {
		var err error
		ref, folded, err = start(ctx, b)
		return err
	})
	if o := s.opts.Observer; o != nil {
		o.Fired(Fire{Kind: m.e.kind, Trigger: tasks.TriggerWindow, Run: ref, Folded: folded, Err: err, Parent: h.RunID()})
	}
	return ref, folded, err
}

func windowSummary(completed, total int) string {
	if completed == 0 {
		return "no maintenance jobs started"
	}
	return fmt.Sprintf("%d of %d maintenance jobs ran", completed, total)
}

// WindowDefinition is the definition of window name's kind,
// tasks.WindowKind(name) (core/tasks declares the kind; this package runs it).
// run is its body: the kernel passes a closure over the Scheduler's RunWindow,
// built after the executor that registers this definition (the scheduler's
// Starter is that executor). The run is core plumbing: PrioritySystem,
// read-only itself (each member declares its own effects), started by
// core:tasks.manage, dropped rather than resumed after a crash (HEAD's
// ResumeDrop; the next opening runs again), at most 12 hours (HEAD's
// timeout).
func WindowDefinition(name string, run func(rc *tasks.RC) error) tasks.Definition {
	return tasks.Task(tasks.WindowKind(name), tasks.TaskSpec[struct{}, struct{}]{
		Title:    "Maintenance window " + name,
		Help:     "Runs the kinds scheduled into this window, the highest priority first, once per opening.",
		Effects:  tasks.ReadOnly(),
		Perms:    tasks.Permissions{Start: rbac.Need("core:tasks.manage"), Manage: rbac.Need("core:tasks.manage")},
		Resume:   tasks.ResumeDrop,
		Priority: tasks.PrioritySystem,
		Timeout:  12 * time.Hour,
		Run: func(rc *tasks.RC, _ struct{}) (struct{}, error) {
			if run == nil {
				return struct{}{}, fmt.Errorf("scheduler: window %s has no body", name)
			}
			return struct{}{}, run(rc)
		},
	})
}

// windowObserver adds the WindowOpened call to a window's fire.
type windowObserver struct {
	Observer
	name    string
	members []member
}

func (w *windowObserver) Fired(f Fire) {
	if f.Err == nil && !f.Folded {
		// The members the run will start: those whose When and WindowWhen
		// gates are open now (runWindow re-reads each when it reaches it).
		// Members(), which the executor's window-start permission check
		// reads, stays pre-gate: a gate may open before the run reaches
		// the member, so the check must cover it.
		ks := make([]tasks.Kind, 0, len(w.members))
		for _, m := range w.members {
			if m.e.sched.WindowOpen() {
				ks = append(ks, m.e.kind)
			}
		}
		w.Observer.WindowOpened(w.name, ks)
	}
	w.Observer.Fired(f)
}

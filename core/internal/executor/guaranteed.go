// file: core/internal/executor/guaranteed.go
// guid: e320e893-d755-457d-bc94-8897895f6ba3

package executor

import (
	"context"
	"fmt"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/mediacore/tasks"
)

// The pause gate: what holds a run, and what a held run does while it waits.
//
// Two things close it. The operator pause (e.paused) is stored and holds every
// kind but Options.RunWhilePaused. A Guaranteed run (e.guard, Common.Guaranteed)
// holds every run that does not pass passesGuard, only while its attempt runs,
// and only in memory. A held queued run stays queued (gate). A held running run
// parks where its body asks: before each item of ForEach, or at a call of
// tasks.AwaitUnpaused.

// guardGrace is how long a Guaranteed run runs before the runs that did not
// park are named in the log.
const guardGrace = 10 * time.Minute

// parkTick is how often a parked item shows its run alive and renews the run's
// stand-down holds, at most: a third of the lease when that is shorter.
const parkTick = 30 * time.Second

// passesGuard reports whether a run goes on beside a Guaranteed one: core's
// plumbing and the guaranteed kinds themselves, what readiness waits on, and
// whatever a person started by hand to run now.
func (e *executor) passesGuard(d *def, rec tasks.RunRecord) bool {
	return rec.Priority == tasks.PrioritySystem || d.c.Guaranteed || e.whilePaused[d.kind] || rec.Window == "" && byHand(rec.Actor)
}

// byHand reports whether a signed-in person started the run (or the run that
// started it: rc.Enqueue keeps the actor). System actors are schedules, relays
// and modules; a token is a script or an agent.
func byHand(a tasks.Actor) bool {
	return a.System == "" && a.AuthMethod != "" && a.AuthMethod != systemMethod && a.AuthMethod != tokenMethod
}

// heldLocked reports whether a's items park now. e.mu must be held.
func (e *executor) heldLocked(a *attempt) (why string, held bool) {
	switch {
	case e.paused && !e.whilePaused[a.d.kind]:
		return pauseLine, true
	case e.guard != nil && e.guard != a && !e.passesGuard(a.d, a.rec):
		return fmt.Sprintf(pauseLine+" while %q runs", e.guard.d.c.Title), true
	}
	return "", false
}

// pauseLine is the status line of a parked run, alone or with what it waits for.
const pauseLine = "Paused"

// isPauseLine reports whether heldLocked wrote line.
func isPauseLine(line string) bool {
	return line == pauseLine || strings.HasPrefix(line, pauseLine+" while \"") && strings.HasSuffix(line, "\" runs")
}

// gateChangedLocked wakes every parked item, which then asks heldLocked again.
// e.mu must be held.
func (e *executor) gateChangedLocked() {
	close(e.gateCh)
	e.gateCh = make(chan struct{})
}

// guardStartedLocked makes a the guard when its kind is Guaranteed. With two
// guaranteed runs live, the first holds until it ends and guardEndedLocked then
// hands over. e.mu must be held.
func (e *executor) guardStartedLocked(a *attempt) bool {
	if !a.d.c.Guaranteed {
		return false
	}
	if e.guard == nil {
		e.guard = a
		e.gateChangedLocked()
	}
	return true
}

// guardEndedLocked releases the hold a had. A zombie holds nothing: its body
// ignored a stop, and everything else must not wait for it. e.mu must be held.
func (e *executor) guardEndedLocked(a *attempt) {
	if e.guard != a {
		return
	}
	e.guard = nil
	for _, r := range e.running {
		if r != a && r.live && !r.zombie && !r.exited && r.d.c.Guaranteed {
			e.guard = r
			break
		}
	}
	e.gateChangedLocked()
}

// watchGuard names, once guardGrace has passed, the runs that kept running
// beside the guaranteed run a, so a kind that never asks the gate is found.
func (e *executor) watchGuard(a *attempt) {
	defer e.bg.Done()
	t := time.NewTimer(guardGrace)
	defer t.Stop()
	select {
	case <-t.C:
	case <-a.done:
		return
	case <-e.bgCtx.Done():
		return
	}
	if kinds := e.notParked(); len(kinds) > 0 {
		a.log.Warn("these runs did not pause for this one", "kinds", strings.Join(kinds, ", "))
	}
}

// notParked is the kinds of the live runs the gate holds that are not parked.
func (e *executor) notParked() []string {
	e.mu.Lock()
	defer e.mu.Unlock()
	var out []string
	for _, r := range e.running {
		if !r.live || r.zombie || r.stopping != "" {
			continue
		}
		if _, held := e.heldLocked(r); held && !r.park.parked() {
			out = append(out, string(r.d.kind))
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// AwaitUnpaused parks the caller while the gate holds this run
// (tasks.AwaitUnpaused).
func (a *attempt) AwaitUnpaused(ctx context.Context) error {
	e := a.e
	e.mu.Lock()
	why, held := e.heldLocked(a)
	ch := e.gateCh
	e.mu.Unlock()
	if !held {
		return nil
	}
	if a.park.enter() {
		a.deadline.suspend()
		a.Note(why)
	}
	defer func() {
		if a.park.leave() {
			a.setLine(why, "")
			a.touch() // the silence of the wait is not the body's
			a.deadline.resume()
		}
	}()
	t := time.NewTicker(max(min(parkTick, e.config().StandDownLease/3), time.Millisecond))
	defer t.Stop()
	for held {
		select {
		case <-ch:
		case <-t.C:
			// An item that was still working when the first one parked wrote its own
			// label over the line: say again why nothing moves.
			a.setLine("", why)
			a.touch()
			if err := e.renewHolds(ctx, a); err != nil {
				return err
			}
		case <-ctx.Done():
			return context.Cause(ctx)
		}
		e.mu.Lock()
		_, held = e.heldLocked(a)
		ch = e.gateCh
		e.mu.Unlock()
	}
	return nil
}

// setLine shows line as the run's status, without a log line of its own. With
// was set it does so only while was still shows.
func (a *attempt) setLine(was, line string) {
	a.pmu.Lock()
	change := a.pCurrent != line && (was == "" || a.pCurrent == was)
	if change {
		a.pCurrent, a.pDirty = line, true
	}
	due := change && a.tickDueLocked(a.e.now())
	if change && !due {
		a.armFlushLocked(a.e.now())
	}
	a.pmu.Unlock()
	if due {
		a.tick(a.ctx)
	}
}

// parkState counts an attempt's parked workers.
type parkState struct {
	mu sync.Mutex
	n  int
}

// enter reports whether the caller is the first to park.
func (p *parkState) enter() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n++
	return p.n == 1
}

// leave reports whether the caller was the last one parked.
func (p *parkState) leave() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	p.n--
	return p.n == 0
}

func (p *parkState) parked() bool {
	p.mu.Lock()
	defer p.mu.Unlock()
	return p.n > 0
}

// runDeadline is an attempt's context: its Timeout ends it with
// tasks.ErrTimedOut, like context.WithDeadlineCause, and the clock stands still
// while the attempt is parked.
type runDeadline struct {
	context.Context // canceled by cancel
	cancel          context.CancelCauseFunc

	mu     sync.Mutex
	end    time.Time
	timer  *time.Timer // nil while suspended and after stop
	since  time.Time   // when the clock was suspended; zero while it runs
	closed bool
}

func newRunDeadline(parent context.Context, end time.Time) (*runDeadline, context.CancelFunc) {
	ctx, cancel := context.WithCancelCause(parent)
	d := &runDeadline{Context: ctx, cancel: cancel, end: end}
	d.mu.Lock()
	d.armLocked()
	d.mu.Unlock()
	return d, d.stop
}

func (d *runDeadline) armLocked() {
	d.timer = time.AfterFunc(max(time.Until(d.end), 0), func() { d.cancel(tasks.ErrTimedOut) })
}

func (d *runDeadline) stop() {
	d.mu.Lock()
	d.closed = true
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
	d.mu.Unlock()
	d.cancel(context.Canceled)
}

// suspend stops the clock. A deadline that has already fired stays fired.
func (d *runDeadline) suspend() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.closed || !d.since.IsZero() {
		return
	}
	d.since = time.Now()
	if d.timer != nil {
		d.timer.Stop()
		d.timer = nil
	}
}

// resume restarts the clock with the time that was left.
func (d *runDeadline) resume() {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.since.IsZero() {
		return
	}
	d.end = d.end.Add(time.Since(d.since))
	d.since = time.Time{}
	if !d.closed {
		d.armLocked()
	}
}

// at is the deadline as it stands: while the clock is suspended it moves on.
func (d *runDeadline) at() time.Time {
	d.mu.Lock()
	defer d.mu.Unlock()
	if d.since.IsZero() {
		return d.end
	}
	return d.end.Add(time.Since(d.since))
}

// Deadline is context.Context's.
func (d *runDeadline) Deadline() (time.Time, bool) { return d.at(), true }

// Err is context.DeadlineExceeded after a timeout, as for a deadline context.
func (d *runDeadline) Err() error {
	err := d.Context.Err()
	if err != nil && context.Cause(d.Context) == tasks.ErrTimedOut {
		return context.DeadlineExceeded
	}
	return err
}

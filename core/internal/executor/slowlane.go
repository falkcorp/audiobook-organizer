// file: core/internal/executor/slowlane.go
// guid: c1fc07ee-6f52-4176-b038-95df63cb88c3

package executor

import (
	"context"
	"sync"

	"github.com/falkcorp/mediacore/tasks"
)

// The slow lane: a PriorityLow run keeps going beside a run of a higher
// priority, but starts one item at a time instead of its declared number. Go has
// no thread priorities, and most of these loops wait for disks, so fewer items
// in flight is what makes room. It is full speed again as soon as nothing
// higher runs. Items already in flight finish.

// slowedByLocked is the kind of a live run that a makes room for, or "". What a
// person started by hand counts as higher than its kind's priority, on both
// sides. Core's plumbing (PrioritySystem, Background) slows nobody, nor does the
// run that started a, which may be waiting for it. e.mu must be held.
func (e *executor) slowedByLocked(a *attempt) tasks.Kind {
	if a.rec.Priority > tasks.PriorityLow || byHand(a.rec.Actor) {
		return ""
	}
	for _, r := range e.running {
		if r == a || !r.live || r.zombie || r.exited || r.d.c.Background || r.rec.Priority == tasks.PrioritySystem {
			continue
		}
		if r.rec.Priority <= tasks.PriorityLow && !byHand(r.rec.Actor) || a.rec.Origin == recordedChild+string(r.id) {
			continue
		}
		return r.d.kind
	}
	return ""
}

// TakeTurn admits one item of the run (tasks.AwaitTurn): at once, or, in the
// slow lane, when no other item of the run is in flight.
func (a *attempt) TakeTurn(ctx context.Context) (release func(), err error) {
	e := a.e
	for {
		// Checked again after every wait: a pause may have begun meanwhile.
		if err := a.AwaitUnpaused(ctx); err != nil {
			return nil, err
		}
		e.mu.Lock()
		by := e.slowedByLocked(a)
		if by == "" || a.turns == 0 {
			a.turns++
			told := by == "" || a.slowTold
			a.slowTold = by != ""
			e.mu.Unlock()
			if !told {
				a.log.Info("one item at a time while a run of a higher priority runs", "beside", string(by))
			}
			return sync.OnceFunc(a.endTurn), nil
		}
		gate, turn := e.gateCh, a.turnCh
		if turn == nil {
			turn = make(chan struct{})
			a.turnCh = turn
		}
		e.mu.Unlock()
		select {
		case <-gate:
		case <-turn:
		case <-ctx.Done():
			return nil, context.Cause(ctx)
		}
	}
}

func (a *attempt) endTurn() {
	a.e.mu.Lock()
	defer a.e.mu.Unlock()
	a.turns--
	if a.turnCh != nil {
		close(a.turnCh)
		a.turnCh = nil
	}
}

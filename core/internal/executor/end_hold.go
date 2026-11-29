// file: core/internal/executor/end_hold.go
// version: 0.1.0
// guid: b94e2d17-6c30-4a85-9f1e-3d7a05c8e6b2
// last-edited: 2026-11-28

package executor

import (
	"context"
	"errors"
	"slices"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// endIntent is an end the executor decided for a run and storage refused at
// every rung of the ladder (end_ladder.go): an I/O error, a full or read-only
// disk. The stored row still reads running or stopping, so the executor keeps
// the decision in memory instead of forgetting it: the dedupe fold, a parent's
// await and Cancel all consult it (a held run is not a live one), the dispatch
// pass retries it, and the run view names it (RunView.EndHeld). It is not
// durable: a restart loses it and the resume sweep decides the row, as it does
// for a crash between the refusal and this entry (a finding of the design,
// W2).
type endIntent struct {
	edit editFunc // the move that commits the end; it decides from a fresh read, so a retry is safe
	// decided is the state edit last decided from a read of the row, recorded
	// by decidedEnd.wrap. nil for an intent whose edit was never wrapped.
	decided *decidedEnd
	// state is what the caller expected the end to be, read only until edit has
	// decided one. The edit is the authority: a yield can fail instead of
	// queueing, a release can cancel a row whose cancel committed first, and a
	// success past the last rung ends failed.
	state tasks.RunState
	class string // storage.FaultKind of the last refusal; "too_large" is never retried
	text  string // the Error the run ends with
	since time.Time
}

// decidedEnd records the state an edit last decided. The refused move's edit
// has already run on a fresh read of the row by the time the refusal comes
// back, so what it decided is what the end will be when storage accepts it
// (and a retry that decides differently updates it).
type decidedEnd struct{ last atomic.Value } // of tasks.RunState

// wrap is edit that records the state it decides. A refusal of the edit itself
// (the row is not one it applies to) records nothing.
func (d *decidedEnd) wrap(edit editFunc) editFunc {
	return func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		next, ev, err := edit(cur)
		if err == nil {
			d.last.Store(next.State)
		}
		return next, ev, err
	}
}

// intended is the state this end will commit: the one input of both the fold
// (a hold that re-queues the run is folded into, one that ends it is not) and
// the ERROR line, so the two cannot disagree.
func (in endIntent) intended() tasks.RunState {
	if in.decided != nil {
		if s, ok := in.decided.last.Load().(tasks.RunState); ok {
			return s
		}
	}
	return in.state
}

// tracked is edit wrapped to record its decisions, with the record to put in
// the intent made for it.
func tracked(edit editFunc) (editFunc, *decidedEnd) {
	d := &decidedEnd{}
	return d.wrap(edit), d
}

// holdEnd records in as run id's undecided end and logs it: the one ERROR line
// of this failure, carrying the run ID. A run already held keeps its first
// entry and logs nothing more. It logs through the executor's own logger and
// takes none from its caller: a caller on the claim path (release, from
// startAttempt) has no attempt logger yet, and a nil one here took the process
// down.
func (e *executor) holdEnd(id tasks.RunID, in endIntent) {
	in.since = e.now()
	e.mu.Lock()
	_, already := e.unended[id]
	if !already {
		e.unended[id] = &in
	}
	e.mu.Unlock()
	if already {
		return
	}
	retry := "retried every dispatch pass"
	if in.class == "too_large" {
		retry = "not retried, a size refusal cannot change; the resume sweep decides it at next boot"
	}
	e.log.Error("run end not stored; held in memory until storage accepts it",
		"run", string(id), "fault", in.class, "intended_state", string(in.intended()), "retry", retry)
}

// heldEnd is run id's held end, if any.
func (e *executor) heldEnd(id tasks.RunID) (endIntent, bool) {
	e.mu.Lock()
	defer e.mu.Unlock()
	in, ok := e.unended[id]
	if !ok {
		return endIntent{}, false
	}
	return *in, true
}

// endHeld is the fault class to show on r's view while its end is held, and
// "" otherwise: only a stored running or stopping row can be one, whatever the
// map says.
func (e *executor) endHeld(r tasks.RunRecord) string {
	if r.State != tasks.StateRunning && r.State != tasks.StateStopping {
		return ""
	}
	if in, ok := e.heldEnd(r.ID); ok {
		return in.class
	}
	return ""
}

// dropHeldEnd forgets id's held end.
func (e *executor) dropHeldEnd(id tasks.RunID) {
	e.mu.Lock()
	delete(e.unended, id)
	e.mu.Unlock()
}

// retryHeldEnds is each dispatch pass's retry of the ends it holds. A success
// drops the entry (move's moved); a conflict means another writer moved the
// run, and what it did stands, so the entry goes too. Any other refusal keeps
// it for the next pass, without a log line: the one ERROR line was written when
// the run was first held.
func (e *executor) retryHeldEnds(ctx context.Context) {
	e.mu.Lock()
	ids := make([]tasks.RunID, 0, len(e.unended))
	for id, in := range e.unended {
		if in.class != "too_large" {
			ids = append(ids, id)
		}
	}
	e.mu.Unlock()
	for _, id := range ids {
		if ctx.Err() != nil {
			return
		}
		in, ok := e.heldEnd(id)
		if !ok {
			continue
		}
		_, err := e.move(ctx, id, in.edit, nil)
		switch {
		case err == nil:
			e.dropHeldEnd(id) // its own edit committed: the end it waited for
		case errors.Is(err, tasks.ErrRunConflict):
			e.dropHeldEnd(id)
		default:
			e.log.Debug("held run end still refused", "run", string(id), "fault", storage.FaultKind(err))
		}
	}
}

// heldText is the Error a cancel of a held run ends it with: what the run could
// not store. "" for a run that is not held.
func (e *executor) heldText(id tasks.RunID) string {
	in, _ := e.heldEnd(id)
	return in.text
}

// heldRequeues reads the held runs whose end re-queues the run (a release, a
// yield, a quiesce), for the dedupe fold. A start folds into one exactly as it
// folds into the same row stored queued: the run goes back to the queue when
// storage heals, and a second run of the same work beside it is the duplicate
// the fold exists to prevent. A held end that terminates the run is not
// returned: its work is done or refused for good, and an identical start is
// new work (end_hold.go, stageFold). Only a stored running or stopping row is
// held at all (endHeld); an entry whose row moved on is skipped.
func (e *executor) heldRequeues(ctx context.Context) []tasks.RunRecord {
	e.mu.Lock()
	ids := make([]tasks.RunID, 0, len(e.unended))
	for id, in := range e.unended {
		if !in.intended().Terminal() {
			ids = append(ids, id)
		}
	}
	e.mu.Unlock()
	slices.Sort(ids)
	var out []tasks.RunRecord
	for _, id := range ids {
		rec, err := e.runs.Get(ctx, id)
		if err != nil || (rec.State != tasks.StateRunning && rec.State != tasks.StateStopping) {
			continue
		}
		out = append(out, rec)
	}
	return out
}

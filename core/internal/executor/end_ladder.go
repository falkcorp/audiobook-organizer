// file: core/internal/executor/end_ladder.go
// version: 0.1.0
// guid: 6a1f4c93-2e75-4b08-a3d6-c8e07b915d42
// last-edited: 2026-11-28

package executor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// endErrorMax bounds the error text a refused end is stored with, so the
// bounded record cannot itself be refused for size however large the body's
// error was.
const endErrorMax = 64 << 10

// endRung is how much of an attempt's decided end one try at committing it
// carries. A commit storage refuses (a Result past the batch limit, a full or
// failing disk) must not leave the run `running` for the next boot: every
// reader of the stored row (the dedupe fold, the scheduler, a parent's await)
// would treat it as live, so the end falls back from the whole record to one
// that cannot be too large.
type endRung int

const (
	rungFull    endRung = iota // the record as the body decided it
	rungBounded                // Result dropped, Error bound to endErrorMax, built from the stored row
	rungMinimal                // a fixed Error naming the fault class, built from the stored row
)

// endDecision is what an attempt decided about its own end before any commit.
type endDecision struct {
	state  tasks.RunState
	reason string
	yield  bool
	res    json.RawMessage
	err    error
	// The attempt's progress at its end. Only the full record carries it:
	// Note's label is unbounded, so the fallbacks keep the stored row's own.
	done, total int
	current     string
}

// commitEnd commits d, falling down the rungs when storage refuses it. A
// conflict ends the ladder at any rung: another writer moved the run, and what
// it did stands. A storage-level conflict that outlasted the retries
// (storage.ErrConflict) ends it as well, but says nothing about who moved the
// run, so the end is held for the dispatch pass to retry instead of forgotten.
// A refusal at the last rung puts the decision in the executor's held ends
// (end_hold.go). The error returned is the last rung's.
func (a *attempt) commitEnd(ctx context.Context, d endDecision) (tasks.RunRecord, error) {
	full, fullDecided := tracked(a.endEdit(d, rungFull, ""))
	out, err := a.e.move(ctx, a.id, full, nil)
	if err == nil || errors.Is(err, tasks.ErrRunConflict) {
		return out, err
	}
	if errors.Is(err, storage.ErrConflict) {
		// Not a size or disk refusal: a smaller record would meet the same
		// contention, and logging it as "refused by storage" would be false.
		// The row still reads running or stopping with no attempt left to end
		// it, so hold the full end; a retry that finds another writer's move
		// there drops it (retryHeldEnds).
		a.e.holdEnd(a.id, endIntent{edit: full, decided: fullDecided, state: d.state, class: storage.FaultKind(err),
			text: "the run's end was not stored (" + storage.FaultKind(err) + ")"})
		return out, err
	}
	a.log.Warn("attempt end refused by storage; storing a bounded record", "fault", storage.FaultKind(err), "err", err)
	if d.err != nil && a.bareStop(d.err) {
		d.err = nil // the stop's own cause says nothing the state does not
	}
	out, err2 := a.e.move(ctx, a.id, a.endEdit(d, rungBounded, boundedEndText(d, err)), nil)
	if err2 == nil || errors.Is(err2, tasks.ErrRunConflict) {
		return out, err2
	}
	a.log.Warn("bounded attempt end refused by storage; storing a minimal record", "fault", storage.FaultKind(err2), "err", err2)
	text := minimalEndText(err2)
	edit, decided := tracked(a.endEdit(d, rungMinimal, text))
	out, err3 := a.e.move(ctx, a.id, edit, nil)
	if err3 != nil && !errors.Is(err3, tasks.ErrRunConflict) {
		// Nothing can be stored. Forgetting the decision here would leave a row
		// every reader takes for live; hold it, and say so once. The entry is
		// made before finish returns, so attemptExited never frees the run's
		// slot ahead of it.
		a.e.holdEnd(a.id, endIntent{edit: edit, decided: decided, state: d.state, class: storage.FaultKind(err3), text: text})
	}
	return out, err3
}

// endEdit is the edit of the move that commits d at rung. text is the Error a
// fallback rung stores on a terminal record.
func (a *attempt) endEdit(d endDecision, rung endRung, text string) editFunc {
	return func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		if cur.Attempt != a.n || cur.FenceEpoch != a.fence || (cur.State != tasks.StateRunning && cur.State != tasks.StateStopping) {
			return cur, tasks.RunEvent{}, errStale(cur, "attempt end")
		}
		next := cur
		if rung == rungFull {
			next.Done, next.Total, next.Current = d.done, d.total, d.current
		}
		ev := tasks.RunEvent{}
		// A cancel that committed after this attempt's outcome was decided
		// (it replaced a quiesce or shutdown under way, CancelAs) is final:
		// an outcome that would resume the run ends it canceled instead.
		canceled := cur.State == tasks.StateStopping && cur.Reason == reasonCancel
		if d.yield && !canceled {
			return a.yieldNext(cur, next)
		}
		state, reason := d.state, d.reason
		if canceled && (d.yield || !state.Terminal()) {
			state, reason = tasks.StateCanceled, reasonCancel
		}
		if rung != rungFull && state == tasks.StateSucceeded {
			// A success without its Result has nothing to stand on.
			state, reason = tasks.StateFailed, reasonEndNotStored
		}
		next.State, next.Reason = state, reason
		switch {
		case state == tasks.StateSucceeded:
			next.Result, next.Error = d.res, ""
			ev.Event = "complete"
		case state == tasks.StateFailed || state == tasks.StateTimedOut:
			// The body's result, when it returned one beside its error, stays
			// on the failed record (F5-18d, O5; tasks.failedResult): nil
			// clears whatever an earlier attempt left.
			next.Result, next.Error = d.res, errText(d.err)
			ev.Event = "fail"
		case state == tasks.StateCanceled:
			next.Result = d.res
			// A body that returns a reason of its own beside the stop keeps it on
			// the record: the stop's own cause ("context canceled", the run
			// context's cause) says nothing the state does not. Code branches on
			// State and Reason only, never on this text.
			if d.err != nil && !a.bareStop(d.err) {
				next.Error = errText(d.err)
			}
			ev.Event = "cancel"
		default:
			ev.Event = "interrupt"
		}
		if rung != rungFull && state.Terminal() {
			next.Result, next.Error = nil, text
		}
		ev.Reason = reason
		if state.Terminal() {
			next.Finished = a.e.now()
		}
		return next, ev, nil
	}
}

// bareStop reports whether err is nothing but the stop that ended the run: the
// run context's own cause, or the context package's bare cancellation. Any
// other error, including one that wraps either, carries a reason of the body's.
func (a *attempt) bareStop(err error) bool {
	if err == context.Cause(a.ctx) {
		return true
	}
	return errors.Is(err, context.Canceled) && err.Error() == context.Canceled.Error()
}

// boundedEndText is the Error of the bounded record: what storage refused, what
// was dropped to get under it, and the body's own error, cut at endErrorMax.
func boundedEndText(d endDecision, refused error) string {
	head := refused.Error()
	if storage.FaultKind(refused) == "too_large" {
		head = "the run's end could not be stored with its Result: " + head
	}
	if len(d.res) > 0 {
		head += fmt.Sprintf("; Result of %d bytes dropped", len(d.res))
	}
	if d.err != nil {
		head += "; the run's error was: " + errText(d.err)
	}
	return boundText(head)
}

// minimalEndText is the Error of the last record: a constant naming only the
// class of the fault, so nothing about it can be too large.
func minimalEndText(refused error) string {
	return "the run's end could not be stored (" + storage.FaultKind(refused) + "); Result and error text dropped"
}

// boundText cuts s to endErrorMax bytes on a rune boundary and says how much it
// cut.
func boundText(s string) string {
	if len(s) <= endErrorMax {
		return s
	}
	cut := endErrorMax
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + fmt.Sprintf("… (%d bytes cut)", len(s)-cut)
}

// eventAndIndexAllowance is what ResultLimit leaves for the rest of an end's
// batch: the run event and the state, kind and finish-time index entries that
// commit with the run row. They are small and fixed, so a fixed allowance is
// enough, and the ladder catches the rare end that still goes over.
const eventAndIndexAllowance = 4 << 10

// ResultLimit implements tasks.ResultLimiter: the bytes of Result and Error
// that fit in this run's terminal batch. It is the store's enforced limit
// (not the configured one) less the run row encoded without them, less the
// allowance, floored at 0; ok is false when the executor has no storage handle.
func (a *attempt) ResultLimit() (int, bool) {
	if a.e.batchMax == nil {
		return 0, false
	}
	limit := a.e.batchMax()
	if limit <= 0 {
		return 0, false
	}
	// The record the end stores, not the one the claim read: rung 1 carries the
	// attempt's progress, and Note's label is unbounded.
	bare := a.rec
	a.pmu.Lock()
	bare.Done, bare.Total, bare.Current = a.pDone, a.pTotal, a.pCurrent
	a.pmu.Unlock()
	bare.Result, bare.Error = nil, ""
	raw, err := json.Marshal(bare)
	if err != nil {
		return 0, false
	}
	return int(max(0, limit-int64(len(raw))-eventAndIndexAllowance)), true
}

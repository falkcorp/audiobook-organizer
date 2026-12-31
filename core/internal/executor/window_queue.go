// file: core/internal/executor/window_queue.go
// guid: 0489e9ce-148a-4e04-9151-846780811c69

package executor

import (
	"context"

	"github.com/falkcorp/mediacore/tasks"
)

// WaitingForWindow is the queued runs whose start asked for window name
// (StartRequest.Window) and that no run of it released yet, in dispatch order:
// the higher Priority first, then the older one.
func (e *executor) WaitingForWindow(ctx context.Context, name string) []tasks.RunRecord {
	var out []tasks.RunRecord
	for rec, err := range e.runs.Queued(ctx) {
		if err == nil && rec.Window == name && !rec.WindowReleased && e.defs[rec.Kind] != nil && !e.held(rec.Kind) {
			out = append(out, rec)
		}
	}
	return out
}

// ReleaseToWindow lets a run that waited for its window be dispatched.
func (e *executor) ReleaseToWindow(ctx context.Context, id tasks.RunID) error {
	_, err := e.move(ctx, id, func(cur tasks.RunRecord) (tasks.RunRecord, tasks.RunEvent, error) {
		if cur.State != tasks.StateQueued || cur.Window == "" || cur.WindowReleased {
			return cur, tasks.RunEvent{}, errStale(cur, "window")
		}
		next := cur
		next.WindowReleased = true
		return next, tasks.RunEvent{Event: "window"}, nil
	}, nil)
	if err == nil {
		e.wakeDispatcher()
	}
	return err
}

// WindowQueue is the scheduler's view of the runs that wait for a window
// (scheduler.WindowQueue).
type WindowQueue interface {
	WaitingForWindow(ctx context.Context, name string) []tasks.RunRecord
	ReleaseToWindow(ctx context.Context, id tasks.RunID) error
}

// WindowRuns is x's WindowQueue, nil for an executor that has none (a fake).
func WindowRuns(x tasks.Executor) WindowQueue {
	q, _ := x.(WindowQueue)
	return q
}

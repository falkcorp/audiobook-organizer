// file: internal/server/usermerge_on_core.go
// guid: f7eb2cde-f36e-4170-8389-b4768a39adde

package server

import (
	"context"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/usermerge"
)

// userMergeRunsTimeout bounds one read of core's live runs for a merge plan.
const userMergeRunsTimeout = 10 * time.Second

// liveRunStates is every state a run can still write from: waiting to start,
// running, stopping, and the interrupted or parked states a resume or a
// decision carries on.
var liveRunStates = []tasks.RunState{
	tasks.StateQueued, tasks.StateWaitingDeps, tasks.StateRunning, tasks.StateStopping,
	tasks.StateInterrupted, tasks.StateInterruptedQuiesced, tasks.StateAwaitingDecision,
}

// userMergeActiveRuns is usermerge.WithActiveRuns' reader under the tasks flip:
// every live run of books' own kinds, read through the module's run store, page
// by page. nil off the flip.
func (s *Server) userMergeActiveRuns() func() ([]usermerge.ActiveRun, error) {
	if s.tasksOnCore == nil || s.taskRows == nil {
		return nil
	}
	return func() ([]usermerge.ActiveRun, error) {
		rows := s.taskRows()
		if rows == nil {
			return nil, taskstart.ErrNoClient
		}
		ctx, cancel := context.WithTimeout(context.Background(), userMergeRunsTimeout)
		defer cancel()
		const page = 1000
		var out []usermerge.ActiveRun
		var after tasks.RunID
		for {
			n := 0
			for rec, err := range rows.List(ctx, tasks.RunQuery{RunFilter: tasks.RunFilter{States: liveRunStates, After: after, Limit: page}}) {
				if err != nil {
					return nil, err
				}
				n++
				after = rec.ID
				out = append(out, usermerge.ActiveRun{
					ID: string(rec.ID), Kind: string(rec.Kind), ActorUserID: rec.Actor.UserID, Params: string(rec.Params),
				})
			}
			if n < page {
				return out, nil
			}
		}
	}
}

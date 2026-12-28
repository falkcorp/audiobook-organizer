// file: internal/server/live_runs_on_core.go
// guid: f7eb2cde-f36e-4170-8389-b4768a39adde

package server

import (
	"context"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/usermerge"
)

// liveRunsTimeout bounds one read of core's live runs.
const liveRunsTimeout = 10 * time.Second

// liveRunStates is every state a run can still write from: waiting to start,
// running, stopping, and the interrupted or parked states a resume or a
// decision carries on.
var liveRunStates = []tasks.RunState{
	tasks.StateQueued, tasks.StateWaitingDeps, tasks.StateRunning, tasks.StateStopping,
	tasks.StateInterrupted, tasks.StateInterruptedQuiesced, tasks.StateAwaitingDecision,
}

// eachLiveRun calls fn for every live run of books' own kinds, read through the
// module's run store page by page.
func (s *Server) eachLiveRun(fn func(tasks.RunRecord)) error {
	if s.taskRows == nil {
		return taskstart.ErrNoClient
	}
	rows := s.taskRows()
	if rows == nil {
		return taskstart.ErrNoClient
	}
	ctx, cancel := context.WithTimeout(context.Background(), liveRunsTimeout)
	defer cancel()
	const page = 1000
	var after tasks.RunID
	for {
		n := 0
		for rec, err := range rows.List(ctx, tasks.RunQuery{RunFilter: tasks.RunFilter{States: liveRunStates, After: after, Limit: page}}) {
			if err != nil {
				return err
			}
			n++
			after = rec.ID
			fn(rec)
		}
		if n < page {
			return nil
		}
	}
}

// userMergeActiveRuns is usermerge.WithActiveRuns' reader. nil on a server
// built without core's run store.
func (s *Server) userMergeActiveRuns() func() ([]usermerge.ActiveRun, error) {
	if s.taskRows == nil {
		return nil
	}
	return func() ([]usermerge.ActiveRun, error) {
		var out []usermerge.ActiveRun
		err := s.eachLiveRun(func(rec tasks.RunRecord) {
			out = append(out, usermerge.ActiveRun{
				ID: string(rec.ID), Kind: string(rec.Kind), ActorUserID: rec.Actor.UserID, Params: string(rec.Params),
			})
		})
		if err != nil {
			return nil, err
		}
		return out, nil
	}
}

// liveRunIDs is the ids of the live runs: whose report files reports-prune
// leaves alone.
func (s *Server) liveRunIDs() (map[string]struct{}, error) {
	out := map[string]struct{}{}
	if err := s.eachLiveRun(func(rec tasks.RunRecord) { out[string(rec.ID)] = struct{}{} }); err != nil {
		return nil, err
	}
	return out, nil
}

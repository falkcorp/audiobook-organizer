// file: internal/server/candidate_fetch_in_flight.go
// version: 1.0.0
// guid: 8a4c2e17-5b93-4d6f-a1e0-3f7b9d5c2e48
// last-edited: 2026-12-07

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"sync"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
)

// candidateFetchKind is the native metadata.candidate-fetch.
var candidateFetchKind = t7KindFor(candidateFetchOpID)

// candidateFetchRunBooks holds the books each running native candidate fetch in
// this process is fetching: its explicit or resumed list, or the books an
// "unfetched" run selected for itself (the list it checkpoints). HEAD's guard
// read those lists off HEAD's active-operations index, where the registry
// merged each run's checkpoint into its params; a core run's checkpoint is
// the executor's, so the run reports its list here instead (F5-18).
type candidateFetchRunBooks struct {
	mu    sync.Mutex
	byRun map[tasks.RunID][]string
}

// claim records run's books; a later claim for the same run replaces them.
func (c *candidateFetchRunBooks) claim(run tasks.RunID, bookIDs []string) {
	c.mu.Lock()
	defer c.mu.Unlock()
	if c.byRun == nil {
		c.byRun = map[tasks.RunID][]string{}
	}
	c.byRun[run] = append([]string(nil), bookIDs...)
}

// release drops run's claim when the run's attempt ends.
func (c *candidateFetchRunBooks) release(run tasks.RunID) {
	c.mu.Lock()
	defer c.mu.Unlock()
	delete(c.byRun, run)
}

func (c *candidateFetchRunBooks) addTo(out map[string]bool) {
	c.mu.Lock()
	defer c.mu.Unlock()
	for _, ids := range c.byRun {
		for _, id := range ids {
			out[id] = true
		}
	}
}

// activeCandidateFetchBookIDs is every book a live candidate fetch owns, so a
// new fetch leaves it to that run. Under the tasks flip that is each queued,
// waiting or running books.metadata.candidate-fetch run's params book_ids,
// plus the books the runs running here claimed (an "unfetched" run's
// selection is in no params). A failed listing is an error, never an empty
// set: the caller must not read "could not look" as "nothing is running".
// Without the flip it is HEAD's active-operations index.
func (s *Server) activeCandidateFetchBookIDs(ctx context.Context) (map[string]bool, error) {
	if s.tasksOnCore == nil || s.taskRows == nil {
		if s.opRegistry == nil {
			return map[string]bool{}, nil
		}
		return metabatch.ActiveCandidateFetchBookIDs(s.Ops(), s.opRegistry.IsRunning)
	}
	rows := s.taskRows()
	if rows == nil {
		return nil, fmt.Errorf("check running candidate fetches: %w", errNoTaskClientForASIN)
	}
	out := map[string]bool{}
	s.candidateFetchRuns.addTo(out)
	for rec, err := range rows.List(ctx, tasks.RunQuery{
		Kinds: []tasks.Kind{candidateFetchKind},
		RunFilter: tasks.RunFilter{
			States: []tasks.RunState{tasks.StateQueued, tasks.StateWaitingDeps, tasks.StateRunning},
			Limit:  1000,
		},
	}) {
		if err != nil {
			return nil, fmt.Errorf("list active candidate fetches: %w", err)
		}
		var p metabatch.FetchOpParams
		if len(rec.Params) == 0 || json.Unmarshal(rec.Params, &p) != nil {
			continue
		}
		for _, id := range p.BookIDs {
			out[id] = true
		}
	}
	return out, nil
}

// file: internal/server/active_ops_on_core.go
// version: 1.0.0
// guid: 784e2ccc-df22-4749-a108-63482de1e558
// last-edited: 2026-12-07

package server

import (
	"context"
	"errors"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/cutover/kindrename"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/corerun"
)

// coreActiveOpsTimeout bounds one read of core's live runs.
const coreActiveOpsTimeout = 5 * time.Second

// coreActiveOps answers ListActiveOperationsV2 from core's queued, waiting and
// running runs of the kinds the given HEAD def IDs map to, as v2 rows under the
// def ID (rule R3 by kindrename.Lookup; library.scan also takes the full
// sweep's books.library.scan-full, which shares its body and key). Under the
// tasks flip HEAD's active index holds no run, so a caller that asks "is a run
// of this def active" reads this instead. A failed read is an error.
type coreActiveOps struct {
	rows func() TaskRows
	defs map[tasks.Kind]string
}

func newCoreActiveOps(rows func() TaskRows, defIDs ...string) coreActiveOps {
	defs := make(map[tasks.Kind]string, len(defIDs)+1)
	for _, id := range defIDs {
		if t, ok := kindrename.Lookup(id); ok {
			defs[t.Kind] = id
		}
		if id == "library.scan" {
			for _, k := range libraryScanKinds {
				defs[k] = id
			}
		}
	}
	return coreActiveOps{rows: rows, defs: defs}
}

func (a coreActiveOps) ListActiveOperationsV2() ([]database.OperationV2Row, error) {
	rows := a.rows()
	if rows == nil {
		return nil, errors.New("server: the module's task run store is not available")
	}
	kinds := make([]tasks.Kind, 0, len(a.defs))
	for k := range a.defs {
		kinds = append(kinds, k)
	}
	if len(kinds) == 0 {
		return nil, nil
	}
	ctx, cancel := context.WithTimeout(context.Background(), coreActiveOpsTimeout)
	defer cancel()
	var out []database.OperationV2Row
	for rec, err := range rows.List(ctx, tasks.RunQuery{Kinds: kinds, RunFilter: tasks.RunFilter{
		States: []tasks.RunState{tasks.StateQueued, tasks.StateWaitingDeps, tasks.StateRunning, tasks.StateStopping},
		Limit:  1000,
	}}) {
		if err != nil {
			return nil, err
		}
		row := database.OperationV2Row{
			ID: string(rec.ID), DefID: a.defs[rec.Kind], Status: corerun.Status(rec.State),
			Params: string(rec.Params), QueuedAt: rec.Created,
		}
		if rec.Actor.UserID != "" {
			u := rec.Actor.UserID
			row.ActorUserID = &u
		}
		out = append(out, row)
	}
	return out, nil
}

// activeOpsLister is what a HEAD caller asking about defIDs' active runs reads:
// core's runs under the tasks flip, HEAD's index without it.
func (s *Server) activeOpsLister(defIDs ...string) interface {
	ListActiveOperationsV2() ([]database.OperationV2Row, error)
} {
	if s.tasksOnCore != nil && s.taskRows != nil {
		return newCoreActiveOps(s.taskRows, defIDs...)
	}
	if st := s.storeForWiring(); st != nil {
		return st
	}
	return nil
}

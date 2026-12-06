// file: internal/server/core_repairs_lane.go
// version: 1.0.0
// guid: 6e1d9a38-2c75-4f04-8b6e-d3a0f7c92b15
// last-edited: 2026-12-06

package server

import (
	"context"
	"encoding/json"
	"errors"
	"iter"

	"github.com/falkcorp/mediacore/tasks"

	repairshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/repairs"
)

// coreRepairsLane is repairshandler.CoreLane over the books module's task
// client and its own-kinds run-store handle, both read per call (they are
// bound at P7, after the server is built).
type coreRepairsLane struct {
	client func() tasks.Client
	rows   func() TaskRows
}

// repairsCoreLane is the Repairs lane's core handle under the tasks flip; nil
// off the flip, or without both handles.
func (s *Server) repairsCoreLane() repairshandler.CoreLane {
	if s.tasksOnCore == nil || s.taskClient == nil || s.taskRows == nil {
		return nil
	}
	return coreRepairsLane{client: s.taskClient, rows: s.taskRows}
}

var errNoPlanApprover = errors.New("server: the module's task client cannot approve a plan")

func (l coreRepairsLane) Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	return l.client().Start(ctx, kind, req)
}

func (l coreRepairsLane) Get(ctx context.Context, id tasks.RunID) (tasks.RunView, error) {
	return l.client().Get(ctx, id)
}

func (l coreRepairsLane) ApprovePlan(ctx context.Context, id tasks.RunID, a tasks.ApproveRequest) (tasks.RunRef, error) {
	ap, ok := l.client().(tasks.PlanApprover)
	if !ok {
		return tasks.RunRef{}, errNoPlanApprover
	}
	return ap.ApprovePlan(ctx, id, a)
}

func (l coreRepairsLane) Rows(ctx context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error] {
	return l.rows().Rows(ctx, id)
}

func (l coreRepairsLane) Marks(ctx context.Context, id tasks.RunID) iter.Seq2[string, error] {
	return l.rows().Marks(ctx, id)
}

// Params reads the run's stored params: the run-store handle lists, and has no
// point read, so it lists the run's kind from the run's creation on.
func (l coreRepairsLane) Params(ctx context.Context, id tasks.RunID) (json.RawMessage, error) {
	v, err := l.client().Get(ctx, id)
	if err != nil {
		return nil, err
	}
	q := tasks.RunQuery{Kinds: []tasks.Kind{v.Kind}, RunFilter: tasks.RunFilter{Since: v.Created, Limit: 1000}}
	for rec, err := range l.rows().List(ctx, q) {
		if err != nil {
			return nil, err
		}
		if rec.ID == id {
			return rec.Params, nil
		}
	}
	return nil, tasks.ErrRunNotFound
}

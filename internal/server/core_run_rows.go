// file: internal/server/core_run_rows.go
// guid: 4d373345-ea89-4cee-8714-df58c66b7bab

package server

import (
	"context"
	"errors"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/kindrename"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/corerun"
)

// coreTaskClient returns the module client only when tasks run on core.
func (s *Server) coreTaskClient() tasks.Client {
	if s.tasksOnCore == nil || s.taskClient == nil {
		return nil
	}
	return s.taskClient()
}

// runRowsClient is the module client, or nil: what jobs are started through
// (starter) and per-book results are read through. Every result is a core run
// row since level 5 (TASK-08i), so reading one needs only the module client,
// not tasks running on core.
func (s *Server) runRowsClient() tasks.Client {
	if s.taskClient == nil {
		return nil
	}
	return s.taskClient()
}

// coreRunView checks the caller's access and the requested definition without
// reading raw run records. An absent or invisible run has no view.
func (s *Server) coreRunView(ctx context.Context, id, defID string) (*tasks.RunView, error) {
	if s.tasksOnCore == nil || s.taskClient == nil || !corerun.PlainID(id) {
		return nil, nil
	}
	t, ok := kindrename.Lookup(defID)
	if !ok {
		return nil, nil
	}
	c := s.taskClient()
	if c == nil {
		return nil, taskstart.ErrNoClient
	}
	v, err := c.Get(ctx, tasks.RunID(id))
	switch {
	case errors.Is(err, tasks.ErrRunNotFound), errors.Is(err, tasks.ErrNotPermitted):
		return nil, nil
	case err != nil:
		return nil, err
	case v.Kind != t.Kind && !(t.Kind == "books.metadata.candidate-fetch" && v.Kind == "books.retired.metadata-candidate-fetch"):
		return nil, nil
	}
	return &v, nil
}

// coreRunRow is the HEAD route's view of a core task run under the tasks flip:
// run id as a v2 row of defID, read as the request's caller (ctx), so core's
// view rule for the run's kind decides. It answers (nil, nil) for a run that
// does not exist, that the caller may not view, or whose kind is not defID's
// (rule R3 by kindrename.Lookup), which a route answers as it answers an absent
// v2 row. Off the flip it is (nil, nil) for every id.
//
// The row carries what the HEAD routes read: status (corerun.Status), progress,
// the current item as the progress message, params, result, error and times.
func (s *Server) coreRunRow(ctx context.Context, id, defID string) (*database.OperationV2Row, error) {
	if s.taskRows == nil {
		return nil, nil
	}
	v, err := s.coreRunView(ctx, id, defID)
	if err != nil || v == nil {
		return nil, err
	}
	row := &database.OperationV2Row{
		ID: id, DefID: defID, Status: corerun.Status(v.State),
		ProgressCurrent: v.Done, ProgressTotal: v.Total, ProgressMessage: v.Current,
		QueuedAt: v.Created,
	}
	if v.Actor.UserID != "" {
		u := v.Actor.UserID
		row.ActorUserID = &u
	}
	if !v.Started.IsZero() {
		at := v.Started
		row.StartedAt = &at
	}
	if !v.Finished.IsZero() {
		at := v.Finished
		row.CompletedAt = &at
	}
	rows := s.taskRows()
	if rows == nil {
		return nil, taskstart.ErrNoClient
	}
	for rec, err := range rows.List(ctx, tasks.RunQuery{Kinds: []tasks.Kind{v.Kind}, RunFilter: tasks.RunFilter{Since: v.Created, Limit: 1000}}) {
		if err != nil {
			return nil, err
		}
		if rec.ID != v.ID {
			continue
		}
		row.Params = string(rec.Params)
		if len(rec.Result) > 0 {
			r := string(rec.Result)
			row.ResultData = &r
		}
		if rec.Error != "" {
			e := rec.Error
			row.ErrorMessage = &e
		}
		break
	}
	return row, nil
}

// coreRecentRuns is the caller's view of core's newest runs (at most limit),
// as v1 Operations typed by kind, for the recent-operations panels
// (system.Handler.WithCoreRecentRuns). Client.Runs reads as the caller in ctx,
// so core's view rule leaves out the kinds the caller may not view; the
// current-item text, which may name a user, is blanked by core for a caller
// without the right to see it (RedactRunView). A failed read is an empty list:
// the panel shows the v2 window rather than failing the status call.
func (s *Server) coreRecentRuns(ctx context.Context, limit int) []database.Operation {
	c := s.coreTaskClient()
	if c == nil {
		return nil
	}
	var out []database.Operation
	for v, err := range c.Runs(ctx, tasks.RunQuery{RunFilter: tasks.RunFilter{Limit: limit}}) {
		if err != nil {
			coreRunsLog.Warn("recent operations: reading core runs failed: %s", logger.SanitizeLogValue(err.Error()))
			return nil
		}
		out = append(out, *coreRunAsOperation(v, string(v.Kind)))
	}
	return out
}

// coreRecentRunsHook is coreRecentRuns as a handler option: nil off the flip.
func (s *Server) coreRecentRunsHook() func(ctx context.Context, limit int) []database.Operation {
	if s.tasksOnCore == nil || s.taskClient == nil {
		return nil
	}
	return s.coreRecentRuns
}

// coreRunsLog logs the core-run fallbacks the HEAD routes read under the tasks flip.
var coreRunsLog = logger.New("server.core-runs")

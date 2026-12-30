// file: internal/server/core_repairs_lane.go
// guid: 6e1d9a38-2c75-4f04-8b6e-d3a0f7c92b15

package server

import (
	"context"
	"encoding/json"
	"errors"
	"iter"
	"strings"

	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/corerun"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	repairshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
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
	if s.taskClient == nil || s.taskRows == nil {
		return nil
	}
	return coreRepairsLane{client: s.taskClient, rows: s.taskRows}
}

var errNoRunRecords = errors.New("server: the module's task client cannot read a run's rows")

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

func (l coreRepairsLane) Outcomes(ctx context.Context, id tasks.RunID) iter.Seq2[repairs.RowResult, error] {
	r, ok := l.client().(tasks.CheckpointReader)
	if !ok {
		return func(yield func(repairs.RowResult, error) bool) { yield(repairs.RowResult{}, errNoRunRecords) }
	}
	return repairs.RowOutcomes(r.Checkpoints(ctx, id, repairs.RowOutcomePrefix))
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

// coreOpRuns is operations.CoreRuns: the operation routes' read of a core run
// under the tasks flip, through the module's task client (the caller's view
// rule) and its own-kinds run-store handle (the stored result).
type coreOpRuns struct {
	// points is read per request: the routes are wired before SetRestorePoints
	// binds the service, so a copy taken then is nil for good and hides every
	// restore offer. Nil, or answering nil, means no offer is shown.
	points   func() backup.RestorePoints
	lane     coreRepairsLane
	settings repairshandler.SettingsReader
}

// operationsCoreRuns is the operation routes' core handle; nil off the flip.
func (s *Server) operationsCoreRuns() operations.CoreRuns {
	if s.taskClient == nil || s.taskRows == nil {
		return nil
	}
	return coreOpRuns{points: func() backup.RestorePoints { return s.restorePoints }, lane: coreRepairsLane{client: s.taskClient, rows: s.taskRows}, settings: s.storeForWiring()}
}

func (r coreOpRuns) get(ctx context.Context, id string) (tasks.RunView, error) {
	if !corerun.PlainID(id) {
		return tasks.RunView{}, tasks.ErrRunNotFound
	}
	return r.lane.Get(ctx, tasks.RunID(id))
}

func (r coreOpRuns) Visible(ctx context.Context, id string) error {
	_, err := r.VisibleKind(ctx, id)
	return err
}

var _ handlers.ActivityCoreRunKinds = coreOpRuns{}

// VisibleKind is Visible naming the run's kind (handlers.ActivityCoreRunKinds),
// so the activity listing can judge every other run of that kind without
// reading it.
func (r coreOpRuns) VisibleKind(ctx context.Context, id string) (string, error) {
	v, err := r.get(ctx, id)
	if err != nil {
		return "", err
	}
	return string(v.Kind), nil
}

// Rows reads the run's rows by id, as the caller.
func (r coreOpRuns) Rows(ctx context.Context, id string, rowIDs []string) ([][]byte, error) {
	v, err := r.get(ctx, id)
	if err != nil {
		return nil, err
	}
	records, ok := r.lane.client().(tasks.RunRecords)
	if !ok {
		return nil, errNoRunRecords
	}
	out := make([][]byte, len(rowIDs))
	for i, rowID := range rowIDs {
		row, found, err := records.Row(ctx, v.ID, rowID)
		if err != nil {
			return nil, err
		}
		if found {
			out[i] = row.State
		}
	}
	return out, nil
}

// Result is the run's stored result and the HEAD definition it is served
// under. A Repairs apply's is rebuilt from its marks
// (repairshandler.CoreApplyResult), since the executor stores counts only, and
// is served as repairs.apply's. A books kind's is served under the HEAD def ID
// rule R3 names it by ("books." + ID); a run of a kind books did not register
// (a core kind) has none to serve here.
func (r coreOpRuns) Result(ctx context.Context, id string) (json.RawMessage, string, error) {
	v, err := r.get(ctx, id)
	if err != nil {
		return nil, "", err
	}
	if res, ok := repairshandler.CoreApplyResult(ctx, r.lane, r.settings, v); ok {
		if records, ok := r.lane.client().(tasks.RunRecords); ok {
			if data, found, e := records.Checkpoint(ctx, v.ID, taskkit.PointCheckpoint); e == nil && found {
				_ = json.Unmarshal(data, &res.RestorePoint)
			}
		}
		if res.RestorePoint != "" {
			if data, e := r.record(ctx, v); e == nil {
				var info pointResult
				if json.Unmarshal(r.liveResult(ctx, data), &info) == nil && info.Point == res.RestorePoint {
					res.RestoreOffer = info.Offer
				}
			}
		}
		raw, err := json.Marshal(res)
		return raw, repairs.ApplyOpID, err
	}
	defID, ok := strings.CutPrefix(string(v.Kind), "books.")
	if !ok {
		return nil, "", nil
	}
	raw, err := r.record(ctx, v)
	if errors.Is(err, tasks.ErrRunNotFound) {
		return nil, defID, nil
	}
	return r.liveResult(ctx, raw), defID, err
}

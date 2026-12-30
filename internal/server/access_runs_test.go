// file: internal/server/access_runs_test.go
// guid: 41f195e4-3a5b-486e-9f13-5f39afbfce18

package server

import (
	"context"
	"encoding/json"
	"iter"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/kindrename"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/mediacore/tasks"
)

// memRuns is a run store over a fixed set of runs, listed newest first as
// core's is.
type memRuns struct {
	mu   sync.Mutex
	recs []tasks.RunRecord
}

func (m *memRuns) add(recs ...tasks.RunRecord) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs = append(m.recs, recs...)
	slices.SortStableFunc(m.recs, func(a, b tasks.RunRecord) int { return b.Created.Compare(a.Created) })
}

func (m *memRuns) remove(id string) {
	m.mu.Lock()
	defer m.mu.Unlock()
	m.recs = slices.DeleteFunc(m.recs, func(r tasks.RunRecord) bool { return r.ID == tasks.RunID(id) })
}

func (m *memRuns) find(id tasks.RunID) (tasks.RunRecord, bool) {
	m.mu.Lock()
	defer m.mu.Unlock()
	i := slices.IndexFunc(m.recs, func(r tasks.RunRecord) bool { return r.ID == id })
	if i < 0 {
		return tasks.RunRecord{}, false
	}
	return m.recs[i], true
}

func (m *memRuns) match(q tasks.RunQuery, may func(tasks.Kind) bool) []tasks.RunRecord {
	m.mu.Lock()
	defer m.mu.Unlock()
	limit := q.Limit
	if limit == 0 {
		limit = 100
	}
	var out []tasks.RunRecord
	past := q.After == ""
	for _, r := range m.recs {
		if !past {
			past = r.ID == q.After
			continue
		}
		if len(q.Kinds) > 0 && !slices.Contains(q.Kinds, r.Kind) || len(q.States) > 0 && !slices.Contains(q.States, r.State) ||
			q.Parent != "" && r.Parent != q.Parent || r.Created.Before(q.Since) || !may(r.Kind) {
			continue
		}
		if out = append(out, r); len(out) == limit {
			break
		}
	}
	return out
}

func (m *memRuns) List(_ context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunRecord, error] {
	return func(yield func(tasks.RunRecord, error) bool) {
		for _, r := range m.match(q, func(tasks.Kind) bool { return true }) {
			if !yield(r, nil) {
				return
			}
		}
	}
}

func (m *memRuns) Run(_ context.Context, id tasks.RunID) (tasks.RunRecord, error) {
	return runOf(m.recs, id)
}

// runOf is a run store's point read over recs.
func runOf(recs []tasks.RunRecord, id tasks.RunID) (tasks.RunRecord, error) {
	for _, r := range recs {
		if r.ID == id {
			return r, nil
		}
	}
	return tasks.RunRecord{}, tasks.ErrRunNotFound
}

func (m *memRuns) Rows(context.Context, tasks.RunID) iter.Seq2[tasks.Row, error] {
	return func(func(tasks.Row, error) bool) {}
}

func (m *memRuns) Marks(context.Context, tasks.RunID) iter.Seq2[string, error] {
	return func(func(string, error) bool) {}
}

// accessRuns is core as the operation routes see it: a run store, and a task
// client that shows a run to a caller who may view its kind. A repairs kind
// asks for its fixer's permissions (every permission when the fixer is not
// registered any more, as core's stamp for a retired kind does), any other kind
// for library.view. A started revert runs at once.
type accessRuns struct {
	tasks.Client
	memRuns
	srv *Server
	// anyone shows every run to every caller.
	anyone bool
	// stored is the runs' own rows (class lists), by run and row id.
	stored database.OpRowReader
}

func (a *accessRuns) options() []ServerOption {
	return []ServerOption{
		WithTaskClient(func() tasks.Client { return a }),
		WithTaskRows(func() TaskRows { return a }),
	}
}

func (a *accessRuns) may(ctx context.Context, kind tasks.Kind) bool {
	if a.anyone {
		return true
	}
	need := []auth.Permission{auth.PermLibraryView}
	if fixer, ok := strings.CutPrefix(string(kind), repairs.KindPrefix); ok {
		need = auth.All()
		if f, registered := a.srv.repairFixers.Get(fixer); registered {
			need = repairs.RequiredPermissions(f)
		}
	}
	return !slices.ContainsFunc(need, func(p auth.Permission) bool { return !auth.Can(ctx, p) })
}

func (a *accessRuns) Get(ctx context.Context, id tasks.RunID) (tasks.RunView, error) {
	r, ok := a.find(id)
	if !ok {
		return tasks.RunView{}, tasks.ErrRunNotFound
	}
	if !a.may(ctx, r.Kind) {
		return tasks.RunView{}, tasks.ErrNotPermitted
	}
	return r.RunView, nil
}

func (a *accessRuns) Runs(ctx context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	return func(yield func(tasks.RunView, error) bool) {
		for _, r := range a.match(q, func(k tasks.Kind) bool { return a.may(ctx, k) }) {
			if !yield(r.RunView, nil) {
				return
			}
		}
	}
}

func (a *accessRuns) Row(_ context.Context, id tasks.RunID, rowID string) (tasks.Row, bool, error) {
	if a.stored == nil {
		return tasks.Row{}, false, nil
	}
	data, err := a.stored.GetOpRows(string(id), []string{rowID})
	if err != nil || data[0] == nil {
		return tasks.Row{}, false, err
	}
	return tasks.Row{ID: rowID, State: data[0]}, true, nil
}

func (a *accessRuns) Checkpoint(context.Context, tasks.RunID, string) ([]byte, bool, error) {
	return nil, false, nil
}

func (a *accessRuns) Start(_ context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	rec := tasks.RunRecord{RunView: tasks.RunView{ID: tasks.RunID("run-" + strings.ReplaceAll(string(kind), ".", "-") + time.Now().Format("150405-000000000")),
		Kind: kind, State: tasks.StateSucceeded, Created: time.Now().UTC()}, Params: req.Params}
	rec.ID = tasks.RunID(strings.ReplaceAll(string(rec.ID), ".", "-"))
	if kind == operationRevertKind {
		var p operationRevertParams
		if err := json.Unmarshal(req.Params, &p); err != nil {
			return tasks.RunRef{}, err
		}
		res, err := a.srv.revertOperation(p.OperationID, a.srv.revertActorOf(tasks.Actor{}))
		if err != nil {
			rec.State, rec.Error = tasks.StateFailed, err.Error()
		}
		if rec.Result, err = json.Marshal(operationRevertResult{Result: res}); err != nil {
			return tasks.RunRef{}, err
		}
	}
	a.add(rec)
	return tasks.RunRef{ID: rec.ID}, nil
}

// endedRun is a completed run of the job HEAD called defID, at at, with result.
func endedRun(t *testing.T, id, defID string, at time.Time, result string) tasks.RunRecord {
	t.Helper()
	target, ok := kindrename.Lookup(defID)
	require.True(t, ok, "%s maps to no kind", defID)
	return tasks.RunRecord{RunView: tasks.RunView{ID: tasks.RunID(id), Kind: target.Kind, State: tasks.StateSucceeded, Created: at, Finished: at},
		Result: json.RawMessage(result)}
}

// repairsRun is a completed trial run of fixer, at at, with result.
func repairsRun(id, fixer string, at time.Time, result string) tasks.RunRecord {
	return tasks.RunRecord{RunView: tasks.RunView{ID: tasks.RunID(id), Kind: tasks.Kind(repairs.KindPrefix + fixer), State: tasks.StateSucceeded, Created: at, Finished: at},
		Params: json.RawMessage(`{}`), Result: json.RawMessage(result)}
}

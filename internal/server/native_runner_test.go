// file: internal/server/native_runner_test.go
// guid: 66b64f4a-6dd5-49e0-835d-27682f9de3c6

package server

import (
	"context"
	"encoding/json"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
	maintjobs "github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/oklog/ulid/v2"
	"github.com/stretchr/testify/require"
)

// nativeRunner is a task client that runs the native kind a handler starts, in
// the Start call, over the server's real store: for tests that follow a request
// into the job. Core's own part (permissions, dedupe, queueing, locks) is not
// here. Errs and Results hold how each run ended.
type nativeRunner struct {
	taskstarttest.Client
	t    *testing.T
	defs []tasks.Definition
	Errs map[tasks.RunID]error
	// Results is what each run returned.
	Results map[tasks.RunID]any
	// Actor is who the runs act for.
	Actor tasks.Actor
}

// runNatively makes srv start its jobs on a nativeRunner.
func runNatively(t *testing.T, srv *Server) *nativeRunner {
	t.Helper()
	defs, _ := booksT7Lists(T7TaskInputs{Server: srv, StandDownKey: "books.library.scan"})
	jobs, err := maintjobs.Kinds(maintjobs.KindDeps{NewStore: func(tasks.Writer) maintjobs.Store {
		st, _ := database.AsCapability[maintjobs.Store](srv.storeForWiring())
		return st
	}}, nil)
	require.NoError(t, err)
	n := &nativeRunner{t: t, defs: append(defs, jobs...), Errs: map[tasks.RunID]error{}, Results: map[tasks.RunID]any{}}
	srv.taskClient = func() tasks.Client { return n }
	return n
}

func (n *nativeRunner) Start(ctx context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	n.t.Helper()
	if _, err := n.Client.Start(ctx, kind, req); err != nil {
		return tasks.RunRef{}, err
	}
	d := t7ByKind(n.t, n.defs, kind)
	r, ok := d.(interface {
		ExecutorRunners() (func(json.RawMessage) (any, error), *tasks.TaskSpec[any, json.RawMessage], *tasks.BatchSpec[any, any, json.RawMessage], *tasks.FixerSpec[any, any])
	})
	require.True(n.t, ok, "%T has no ExecutorRunners", d)
	decode, task, _, _ := r.ExecutorRunners()
	require.NotNil(n.t, task, "%s is not a Task", kind)
	p, err := decode(req.Params)
	if err != nil {
		return tasks.RunRef{}, err
	}
	mode := tasks.ModeLive
	if req.Mode == tasks.ModeRequestPreview {
		mode = tasks.ModePreview
	}
	id := tasks.RunID(ulid.Make().String())
	h := &nativeHost{t7Host: &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), kind), mode: mode, w: openWriter{}}, id: id, n: n}
	n.Results[id], n.Errs[id] = task.Run(tasks.NewRC(h), p)
	return tasks.RunRef{ID: id}, nil
}

type nativeHost struct {
	*t7Host
	id tasks.RunID
	n  *nativeRunner
}

func (h *nativeHost) Actor() tasks.Actor { return h.n.Actor }

// Enqueue runs the child in the call, as Start runs a run.
func (h *nativeHost) Enqueue(kind tasks.Kind, params any, _ ...tasks.StartOption) (tasks.RunRef, error) {
	raw, err := json.Marshal(params)
	if err != nil {
		return tasks.RunRef{}, err
	}
	return h.n.Start(context.Background(), kind, tasks.StartRequest{Params: raw})
}

func (h *nativeHost) RunID() tasks.RunID                      { return h.id }
func (h *nativeHost) StandDown(tasks.Key) (tasks.Hold, error) { return openHold{}, nil }

type openHold struct{}

func (openHold) Release()     {}
func (openHold) Renew() error { return nil }

// openWriter is the run's gate with nothing to refuse: it makes every write.
type openWriter struct{}

func (openWriter) Do(ctx context.Context, _ tasks.Write, fn func(context.Context) ([]tasks.Change, error)) error {
	_, err := fn(ctx)
	return err
}
func (openWriter) MarkRowApplied(context.Context, string)           {}
func (openWriter) RowApplied(context.Context, string) (bool, error) { return false, nil }

// runKindJSON runs one native kind of srv live, with params given as JSON the
// way a request body reaches it, and returns the run's id and how it ended.
func runKindJSON(t *testing.T, srv *Server, kind tasks.Kind, params string) (id string, result any, err error) {
	t.Helper()
	n := runNatively(t, srv)
	ref, err := n.Start(context.Background(), kind, tasks.StartRequest{Params: json.RawMessage(params)})
	require.NoError(t, err)
	return string(ref.ID), n.Results[ref.ID], n.Errs[ref.ID]
}

// file: internal/server/core_run_rows_test.go
// version: 1.0.1
// guid: d22c3e2f-7032-46bf-aa40-27635b375cbc
// last-edited: 2026-12-07

package server

import (
	"context"
	"encoding/json"
	"iter"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// viewClient is a tasks.Client whose Get answers from views (ErrRunNotFound
// for any other id, ErrNotPermitted for the ids in denied) and whose Runs lists
// views in order.
type viewClient struct {
	tasks.Client
	views  []tasks.RunView
	denied map[tasks.RunID]bool
	q      tasks.RunQuery
}

func (c *viewClient) Get(_ context.Context, id tasks.RunID) (tasks.RunView, error) {
	if c.denied[id] {
		return tasks.RunView{}, tasks.ErrNotPermitted
	}
	for _, v := range c.views {
		if v.ID == id {
			return v, nil
		}
	}
	return tasks.RunView{}, tasks.ErrRunNotFound
}

func (c *viewClient) Runs(_ context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	c.q = q
	return func(yield func(tasks.RunView, error) bool) {
		for _, v := range c.views {
			if !yield(v, nil) {
				return
			}
		}
	}
}

func flipServerWithClient(c tasks.Client, rows TaskRows) *Server {
	return &Server{
		tasksOnCore: func(context.Context, string, json.RawMessage, opsregistry.EnqueueOptions) (string, error) {
			return "", nil
		},
		taskClient: func() tasks.Client { return c },
		taskRows:   func() TaskRows { return rows },
	}
}

// A core run of the asked def reads as its v2 row, result and error included;
// a run of another kind, an unknown one and one the caller may not view read
// as absent; off the flip every id is absent.
func TestCoreRunRow_ReadsTheRunAsAV2Row(t *testing.T) {
	now := time.Now().UTC()
	imp := tasks.RunView{ID: "imp", Kind: "books.itunes.import", State: tasks.StateSucceeded, Done: 3, Total: 4, Current: "book 3",
		Created: now.Add(-time.Minute), Started: now.Add(-time.Minute), Finished: now, Actor: tasks.Actor{UserID: "u1"}}
	other := tasks.RunView{ID: "other", Kind: "books.library.scan", State: tasks.StateRunning}
	c := &viewClient{views: []tasks.RunView{imp, other}, denied: map[tasks.RunID]bool{"hidden": true}}
	rows := &fetchRows{recs: []tasks.RunRecord{{RunView: imp, Params: []byte(`{"a":1}`), Result: []byte(`{"ok":true}`), Error: "partial"}}}
	s := flipServerWithClient(c, rows)
	ctx := context.Background()

	row, err := s.coreRunRow(ctx, "imp", "itunes.import")
	require.NoError(t, err)
	require.NotNil(t, row)
	require.Equal(t, "itunes.import", row.DefID)
	require.Equal(t, "completed", row.Status)
	require.Equal(t, 3, row.ProgressCurrent)
	require.Equal(t, 4, row.ProgressTotal)
	require.Equal(t, "book 3", row.ProgressMessage)
	require.Equal(t, `{"a":1}`, row.Params)
	require.Equal(t, `{"ok":true}`, *row.ResultData)
	require.Equal(t, "partial", *row.ErrorMessage)
	require.Equal(t, "u1", *row.ActorUserID)
	require.NotNil(t, row.CompletedAt)

	for _, id := range []string{"other", "missing", "hidden", "../x"} {
		row, err := s.coreRunRow(ctx, id, "itunes.import")
		require.NoError(t, err, id)
		require.Nil(t, row, id)
	}
	row, err = (&Server{}).coreRunRow(ctx, "imp", "itunes.import")
	require.NoError(t, err)
	require.Nil(t, row)
}

// The recent panels read the caller's newest core runs, typed by kind.
func TestCoreRecentRuns_AreTheCallersNewestRuns(t *testing.T) {
	now := time.Now().UTC()
	c := &viewClient{views: []tasks.RunView{
		{ID: "r2", Kind: "books.library.scan", State: tasks.StateRunning, Created: now},
		{ID: "r1", Kind: "books.dedup.run-all", State: tasks.StateFailed, Created: now.Add(-time.Hour)},
	}}
	got := flipServerWithClient(c, &fetchRows{}).coreRecentRuns(context.Background(), 5)
	require.Equal(t, 5, c.q.Limit)
	require.Len(t, got, 2)
	require.Equal(t, "books.library.scan", got[0].Type)
	require.Equal(t, "running", got[0].Status)
	require.Equal(t, "failed", got[1].Status)
	require.Nil(t, (&Server{}).coreRecentRunsHook())
}

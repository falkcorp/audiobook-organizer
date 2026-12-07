// file: internal/server/asin_backfill_on_core_test.go
// version: 1.0.0
// guid: 7d3e9b25-6f41-4a8c-b2e7-90c5a1f4d368
// last-edited: 2026-12-06

package server

import (
	"context"
	"encoding/json"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	metafetchplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/metafetch"
)

type asinClient struct {
	tasks.Client
	kind  tasks.Kind
	req   tasks.StartRequest
	state tasks.RunState
}

func (c *asinClient) Start(_ context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	c.kind, c.req = kind, req
	return tasks.RunRef{ID: "run-1"}, nil
}

func (c *asinClient) Get(_ context.Context, id tasks.RunID) (tasks.RunView, error) {
	return tasks.RunView{ID: id, State: c.state}, nil
}

// A flush starts one live asin-backfill run for the books, with the no-match
// markers' retry window at zero; the queue holds while that run is queued.
func TestASINBackfillOnCore_StartsALiveRunAndReadsItsState(t *testing.T) {
	c := &asinClient{state: tasks.StateQueued}
	a := asinBackfillOnCore{client: func() tasks.Client { return c }}

	id, err := a.start(context.Background(), []string{"b1", "b2"})
	require.NoError(t, err)
	require.Equal(t, "run-1", id)
	require.Equal(t, metafetchplugin.ASINBackfillKind, c.kind)
	require.Equal(t, tasks.ModeRequestLive, c.req.Mode)
	var params map[string]any
	require.NoError(t, json.Unmarshal(c.req.Params, &params))
	require.Equal(t, map[string]any{"book_ids": []any{"b1", "b2"}, "retry_after_days": float64(0)}, params)

	st, err := a.status(id)
	require.NoError(t, err)
	require.Equal(t, "queued", st, "the queue's held status")
	c.state = tasks.StateRunning
	st, _ = a.status(id)
	require.NotEqual(t, "queued", st)
}

// Before the module's client is up there is nothing to start.
func TestASINBackfillOnCore_NoClientRefuses(t *testing.T) {
	a := asinBackfillOnCore{client: func() tasks.Client { return nil }}
	_, err := a.start(context.Background(), []string{"b1"})
	require.ErrorIs(t, err, errNoTaskClientForASIN)
	_, err = a.status("run-1")
	require.ErrorIs(t, err, errNoTaskClientForASIN)
}

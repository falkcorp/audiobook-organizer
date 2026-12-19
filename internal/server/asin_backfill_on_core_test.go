// file: internal/server/asin_backfill_on_core_test.go
// guid: 7d3e9b25-6f41-4a8c-b2e7-90c5a1f4d368

package server

import (
	"context"
	"encoding/json"
	"iter"
	"testing"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	dedupplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/dedup"
	metafetchplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/metafetch"
)

type asinClient struct {
	tasks.Client
	kind   tasks.Kind
	req    tasks.StartRequest
	query  tasks.RunQuery
	queued bool
}

func (c *asinClient) Start(_ context.Context, kind tasks.Kind, req tasks.StartRequest) (tasks.RunRef, error) {
	c.kind, c.req = kind, req
	if kind == metafetchplugin.ASINBackfillBooksKind {
		return tasks.RunRef{Debounced: true}, nil
	}
	return tasks.RunRef{ID: "run-1"}, nil
}

func (c *asinClient) Runs(_ context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunView, error] {
	c.query = q
	return func(yield func(tasks.RunView, error) bool) {
		if c.queued {
			yield(tasks.RunView{ID: "run-q", Kind: metafetchplugin.ASINBackfillBooksKind, State: tasks.StateQueued}, nil)
		}
	}
}

// A flush starts the held follow-on kind, live, with the books as Debounce
// subjects (not the scheduled walk kind, which the books system actor can never
// start); waiting reports a queued run of that kind.
func TestASINBackfillOnCore_StartsTheHeldFollowOnAndReadsQueued(t *testing.T) {
	c := &asinClient{}
	a := asinBackfillOnCore{client: func() tasks.Client { return c }}

	id, err := a.start(context.Background(), []string{"b1", "b2"})
	require.NoError(t, err)
	require.Empty(t, id, "a held start makes no run")
	require.Equal(t, metafetchplugin.ASINBackfillBooksKind, c.kind)
	require.Equal(t, tasks.ModeRequestLive, c.req.Mode)
	var params tasks.DebounceParams
	require.NoError(t, json.Unmarshal(c.req.Params, &params))
	require.Equal(t, []entity.Ref{
		{Module: "books", Kind: "books", ID: "b1"},
		{Module: "books", Kind: "books", ID: "b2"},
	}, params.Subjects)

	w, err := a.waiting()
	require.NoError(t, err)
	require.False(t, w)
	require.Equal(t, []tasks.Kind{metafetchplugin.ASINBackfillBooksKind}, c.query.Kinds)
	require.Equal(t, []tasks.RunState{tasks.StateQueued}, c.query.States)
	c.queued = true
	w, err = a.waiting()
	require.NoError(t, err)
	require.True(t, w, "the queue holds while a run of the kind is queued")
}

// Before the module's client is up there is nothing to start.
func TestASINBackfillOnCore_NoClientRefuses(t *testing.T) {
	a := asinBackfillOnCore{client: func() tasks.Client { return nil }}
	_, err := a.start(context.Background(), []string{"b1"})
	require.ErrorIs(t, err, errNoTaskClientForASIN)
	_, err = a.waiting()
	require.ErrorIs(t, err, errNoTaskClientForASIN)
}

// A dedup.signals save's re-band starts one live books.dedup.rescore run with
// the plugin's params (HEAD enqueued dedup.rescore through its registry).
func TestStartLiveOnCore_DedupRescore(t *testing.T) {
	c := &asinClient{}
	params := dedupplugin.RescoreRunParams("dedup.signals changed", "fp-1")
	id, err := startLiveOnCore(context.Background(), func() tasks.Client { return c }, dedupplugin.RescoreKind, params)
	require.NoError(t, err)
	require.Equal(t, "run-1", id)
	require.Equal(t, dedupplugin.RescoreKind, c.kind)
	require.Equal(t, tasks.ModeRequestLive, c.req.Mode)
	require.Equal(t, tasks.TriggerManual, c.req.Trigger)
	require.JSONEq(t, string(params), string(c.req.Params))
}

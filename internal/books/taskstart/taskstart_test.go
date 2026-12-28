// file: internal/books/taskstart/taskstart_test.go
// guid: d8190e21-67a7-4d8e-b93d-93313449ece0

package taskstart_test

import (
	"context"
	"encoding/json"
	"errors"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart/taskstarttest"
)

type ctxKey struct{}

func TestStart_SendsTheRequestAsStated(t *testing.T) {
	ctx := context.WithValue(t.Context(), ctxKey{}, "caller")
	for _, tc := range []struct {
		name string
		req  taskstart.Request
		want tasks.StartRequest
	}{
		{"live by default", taskstart.Request{Params: map[string]int{"limit": 3}},
			tasks.StartRequest{Mode: tasks.ModeRequestLive, Params: json.RawMessage(`{"limit":3}`)}},
		{"preview, raw params, plan and route", taskstart.Request{Params: json.RawMessage(`{"q":"a<b"}`), Preview: true, PlanRef: "plan-1", Route: "arm"},
			tasks.StartRequest{Mode: tasks.ModeRequestPreview, Params: json.RawMessage(`{"q":"a<b"}`), PlanRef: "plan-1", Route: "arm"}},
		{"no params", taskstart.Request{}, tasks.StartRequest{Mode: tasks.ModeRequestLive}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := &taskstarttest.Client{Ref: tasks.RunRef{ID: "run-1"}}
			tc.req.Kind, tc.want.Trigger = "books.test.kind", tasks.TriggerManual
			id, err := taskstart.New(c.Provider()).Start(ctx, tc.req)
			require.NoError(t, err)
			require.Equal(t, "run-1", id)
			require.Equal(t, []taskstarttest.Started{{Ctx: ctx, Kind: "books.test.kind", Req: tc.want}}, c.Starts())
		})
	}
}

func TestStart_HeldStartHasNoID(t *testing.T) {
	c := &taskstarttest.Client{Ref: tasks.RunRef{Debounced: true}}
	id, err := taskstart.New(c.Provider()).Start(t.Context(), taskstart.Request{Kind: "books.test.kind"})
	require.NoError(t, err)
	require.Empty(t, id)
}

// A mode key in the params is refused before anything starts: a dry_run that
// was silently dropped would run live.
func TestStart_RefusesModeKeys(t *testing.T) {
	c := &taskstarttest.Client{}
	for _, params := range []any{
		json.RawMessage(`{"dry_run":true}`), map[string]bool{"dryRun": true},
		struct{ Apply bool }{}, json.RawMessage(`{"DRY_RUN":false}`),
	} {
		_, err := taskstart.New(c.Provider()).Start(t.Context(), taskstart.Request{Kind: "books.test.kind", Params: params})
		require.ErrorIs(t, err, taskstart.ErrModeKey, "%v", params)
	}
	require.Empty(t, c.Starts())
}

func TestStart_Errors(t *testing.T) {
	for _, client := range []func() tasks.Client{nil, func() tasks.Client { return nil }} {
		_, err := taskstart.New(client).Start(t.Context(), taskstart.Request{Kind: "books.test.kind"})
		require.ErrorIs(t, err, taskstart.ErrNoClient)
	}
	refused := errors.New("refused")
	c := &taskstarttest.Client{Err: refused}
	_, err := taskstart.New(c.Provider()).Start(t.Context(), taskstart.Request{Kind: "books.test.kind"})
	require.ErrorIs(t, err, refused)
	require.ErrorContains(t, err, "books.test.kind")
}

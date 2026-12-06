// file: internal/server/handlers/operations/core_runs_test.go
// version: 1.0.0
// guid: 3c9e7a14-6b20-4f58-a1d3-8e5f2b7c0d96
// last-edited: 2026-12-06

package operations_test

import (
	"context"
	"encoding/json"
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	operationsmocks "github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations/mocks"
)

// fakeCoreRuns answers for the core run ids it holds; a refused id is one the
// caller may not view.
type fakeCoreRuns struct {
	results map[string]json.RawMessage
	refused map[string]bool
}

func (f fakeCoreRuns) Visible(_ context.Context, id string) error {
	if f.refused[id] {
		return tasks.ErrNotPermitted
	}
	if _, ok := f.results[id]; !ok {
		return tasks.ErrRunNotFound
	}
	return nil
}

func (f fakeCoreRuns) Result(ctx context.Context, id string) (json.RawMessage, error) {
	if err := f.Visible(ctx, id); err != nil {
		return nil, err
	}
	return f.results[id], nil
}

var _ operations.CoreRuns = fakeCoreRuns{}

// Under the flip a run id names no v2 row: the result comes from core, as the
// caller may view it.
func TestGetOperationResult_ReadsACoreRun(t *testing.T) {
	h, store, _, _, _, _ := newTestHandler(t)
	h.WithCoreRuns(fakeCoreRuns{
		results: map[string]json.RawMessage{"run-1": json.RawMessage(`{"merged":3}`), "run-2": nil},
		refused: map[string]bool{"run-3": true},
	})
	for _, id := range []string{"run-1", "run-2", "run-3", "run-none"} {
		store.EXPECT().GetOperationV2(id).Return(nil, nil)
	}

	w := getResult(t, h, "run-1")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Equal(t, map[string]any{"merged": float64(3)}, resultData(t, w))

	w = getResult(t, h, "run-2")
	require.Equal(t, http.StatusOK, w.Code, w.Body.String())
	require.Nil(t, resultData(t, w))

	require.Equal(t, http.StatusForbidden, getResult(t, h, "run-3").Code)
	require.Equal(t, http.StatusNotFound, getResult(t, h, "run-none").Code)
}

// The revert of a core run the caller may not view is refused before the
// journal is read.
func TestRevertOperation_RefusesACoreRunTheCallerMayNotView(t *testing.T) {
	store := operationsmocks.NewMockOperationsStore(t)
	store.EXPECT().GetOperationV2("op-1").Return(nil, nil)
	h := operations.New(store, nil, nil, nil, nil, nil, nil, nil,
		func(string, audiobooks.RevertActor) (*audiobooks.RevertResult, error) {
			t.Fatal("reverted a run the caller may not view")
			return nil, nil
		}).WithCoreRuns(fakeCoreRuns{refused: map[string]bool{"op-1": true}})
	w := postRevert(h)
	require.Equal(t, http.StatusForbidden, w.Code, w.Body.String())
}

// file: internal/operations/state_test.go
// guid: 5ba9af00-a5eb-4943-96d2-fd8cc5d761c7

package operations

import (
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"
)

type legacyState map[string][]byte

func (s legacyState) GetOperationState(id string) ([]byte, error)     { return s[id], nil }
func (s legacyState) SaveOperationState(id string, data []byte) error { s[id] = data; return nil }
func (s legacyState) DeleteOperationState(id string) error {
	delete(s, id)
	delete(s, id+":params")
	return nil
}

func TestCheckpointPrecedenceAndFence(t *testing.T) {
	host := taskstest.NewFakeRun(t.Context(), "books.test")
	rc := tasks.NewRC(host)
	ctx := WithCheckpoints(t.Context(), rc)
	store := legacyState{}
	const id = "run"
	require.NoError(t, SaveCheckpoint(t.Context(), store, id, "test", "scan", 1, 10))
	require.NoError(t, SaveJournal(nil, store, id+":params", 1))
	j, err := LoadJournal[int](rc, store, id+":params")
	require.NoError(t, err)
	require.Equal(t, 1, *j)
	require.NoError(t, SaveCheckpoint(ctx, store, id, "test", "scan", 2, 10))
	require.NoError(t, SaveJournal(rc, store, id+":params", 2))

	// A superseded attempt cannot redirect a refused write to legacy state.
	host.FailCheckpoints(tasks.ErrFenced)
	require.ErrorIs(t, SaveCheckpoint(ctx, store, id, "test", "scan", 3, 10), tasks.ErrFenced)
	require.ErrorIs(t, SaveJournal(rc, store, id+":params", 3), tasks.ErrFenced)
	require.ErrorIs(t, ClearState(ctx, store, id), tasks.ErrFenced)
	st, err := LoadCheckpoint(ctx, store, id)
	require.NoError(t, err)
	require.Equal(t, 2, st.PhaseIndex)
	j, err = LoadJournal[int](rc, store, id+":params")
	require.NoError(t, err)
	require.Equal(t, 2, *j)
	old, err := LoadCheckpoint(t.Context(), store, id)
	require.NoError(t, err)
	require.Equal(t, 1, old.PhaseIndex)
	require.JSONEq(t, "1", string(store[id+":params"]))

	host.FailCheckpoints(nil)
	require.NoError(t, ClearState(ctx, store, id))
	require.Empty(t, store)
	// Even if the old records reappear, a cleared checkpoint wins.
	store[id] = []byte("invalid")
	store[id+":params"] = []byte("invalid")
	st, err = LoadCheckpoint(ctx, store, id)
	require.NoError(t, err)
	require.Nil(t, st)
	j, err = LoadJournal[int](rc, store, id+":params")
	require.NoError(t, err)
	require.Nil(t, j)
}

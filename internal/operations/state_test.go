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

// TestCheckpointsOnlyAndFence: state lives only in the run's named
// checkpoints (level 5, TASK-08i, retired the legacy taskstate: family). With
// no checkpointer a save writes nothing and a load finds nothing; the legacy
// store is never touched, and a superseded attempt's refused write surfaces.
func TestCheckpointsOnlyAndFence(t *testing.T) {
	host := taskstest.NewFakeRun(t.Context(), "books.test")
	rc := tasks.NewRC(host)
	ctx := WithCheckpoints(t.Context(), rc)
	store := legacyState{}
	const id = "run"

	require.NoError(t, SaveCheckpoint(t.Context(), store, id, "test", "scan", 1, 10))
	require.NoError(t, SaveJournal(nil, store, id+":params", 1))
	st, err := LoadCheckpoint(t.Context(), store, id)
	require.NoError(t, err)
	require.Nil(t, st)
	require.Empty(t, store, "no checkpointer: nothing reaches the legacy store")

	require.NoError(t, SaveCheckpoint(ctx, store, id, "test", "scan", 2, 10))
	require.NoError(t, SaveJournal(rc, store, id+":params", 2))
	host.FailCheckpoints(tasks.ErrFenced)
	require.ErrorIs(t, SaveCheckpoint(ctx, store, id, "test", "scan", 3, 10), tasks.ErrFenced)
	require.ErrorIs(t, SaveJournal(rc, store, id+":params", 3), tasks.ErrFenced)
	require.ErrorIs(t, ClearState(ctx, store, id), tasks.ErrFenced)
	st, err = LoadCheckpoint(ctx, store, id)
	require.NoError(t, err)
	require.Equal(t, 2, st.PhaseIndex)
	j, err := LoadJournal[int](rc, store, id+":params")
	require.NoError(t, err)
	require.Equal(t, 2, *j)
	require.Empty(t, store)

	host.FailCheckpoints(nil)
	require.NoError(t, ClearState(ctx, store, id))
	// Legacy rows are never read, even if they reappear.
	store[id] = []byte("invalid")
	store[id+":params"] = []byte("invalid")
	st, err = LoadCheckpoint(ctx, store, id)
	require.NoError(t, err)
	require.Nil(t, st)
	j, err = LoadJournal[int](rc, store, id+":params")
	require.NoError(t, err)
	require.Nil(t, j)
}

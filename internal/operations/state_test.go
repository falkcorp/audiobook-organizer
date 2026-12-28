// file: internal/operations/state_test.go
// guid: 5ba9af00-a5eb-4943-96d2-fd8cc5d761c7

package operations

import (
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"
)

// TestCheckpointsOnlyAndFence: state lives only in the run's named
// checkpoints. With no checkpointer a save writes nothing and a load finds
// nothing, and a superseded attempt's refused write surfaces.
func TestCheckpointsOnlyAndFence(t *testing.T) {
	host := taskstest.NewFakeRun(t.Context(), "books.test")
	rc := tasks.NewRC(host)
	ctx := WithCheckpoints(t.Context(), rc)
	const id = "run"

	require.NoError(t, SaveCheckpoint(t.Context(), id, "test", "scan", 1, 10))
	require.NoError(t, SaveJournal(nil, 1))
	st, err := LoadCheckpoint(t.Context())
	require.NoError(t, err)
	require.Nil(t, st)

	require.NoError(t, SaveCheckpoint(ctx, id, "test", "scan", 2, 10))
	require.NoError(t, SaveJournal(rc, 2))
	host.FailCheckpoints(tasks.ErrFenced)
	require.ErrorIs(t, SaveCheckpoint(ctx, id, "test", "scan", 3, 10), tasks.ErrFenced)
	require.ErrorIs(t, SaveJournal(rc, 3), tasks.ErrFenced)
	require.ErrorIs(t, ClearState(ctx), tasks.ErrFenced)
	st, err = LoadCheckpoint(ctx)
	require.NoError(t, err)
	require.Equal(t, 2, st.PhaseIndex)
	j, err := LoadJournal[int](rc)
	require.NoError(t, err)
	require.Equal(t, 2, *j)

	host.FailCheckpoints(nil)
	require.NoError(t, ClearState(ctx))
	st, err = LoadCheckpoint(ctx)
	require.NoError(t, err)
	require.Nil(t, st)
	j, err = LoadJournal[int](rc)
	require.NoError(t, err)
	require.Nil(t, j)
}

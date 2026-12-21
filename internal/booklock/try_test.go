// file: internal/booklock/try_test.go
// guid: d9a52c69-fd7d-4a13-8255-a9aab3aa1089

package booklock

import (
	"context"
	"testing"

	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"
)

// Inside a run, TryHold takes a free set at once and refuses, holding
// nothing, a set with one book held by core ref OR by scan lock.
func TestTryHold_TakesFreeBooksAndRefusesHeldOnes(t *testing.T) {
	run := taskstest.NewFakeRun(context.Background(), "test.try-hold")
	ctx := run.RC().Context()

	rel, ok, err := TryHold(ctx, "th-1", "th-2")
	require.NoError(t, err)
	require.True(t, ok)

	// th-2 is held: a set naming it is refused and leaves th-3 free.
	_, ok, err = TryHold(ctx, "th-2", "th-3")
	require.NoError(t, err)
	require.False(t, ok)
	rel3, ok, err := TryHold(ctx, "th-3")
	require.NoError(t, err)
	require.True(t, ok, "a refused TryHold must not keep the books it did get")
	rel3()
	rel()

	// Held by core ref only (another run's item): refused.
	relCore, err := run.LockRefs(context.Background(), Ref("th-4"))
	require.NoError(t, err)
	_, ok, err = TryHold(ctx, "th-4")
	require.NoError(t, err)
	require.False(t, ok)
	relCore()

	// Held by scan lock only (the scanner): refused, and the core ref it
	// took first is given back.
	hold, err := Hold(context.Background(), "th-5")
	require.NoError(t, err)
	_, ok, err = TryHold(ctx, "th-5")
	require.NoError(t, err)
	require.False(t, ok)
	hold()
	relAll, ok, err := TryHold(ctx, "th-4", "th-5")
	require.NoError(t, err)
	require.True(t, ok)
	relAll()
}

// A cancelled caller is an error, not a busy book.
func TestTryHold_CancelledCallerIsAnError(t *testing.T) {
	run := taskstest.NewFakeRun(context.Background(), "test.try-hold")
	ctx, cancel := context.WithCancel(run.RC().Context())
	relCore, err := run.LockRefs(context.Background(), Ref("tc-1"))
	require.NoError(t, err)
	defer relCore()
	cancel()
	_, ok, err := TryHold(ctx, "tc-1")
	require.False(t, ok)
	require.ErrorIs(t, err, context.Canceled)
}

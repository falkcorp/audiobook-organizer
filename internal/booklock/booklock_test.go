// file: internal/booklock/booklock_test.go
// guid: e971b604-04bc-4534-b043-d765068c6b83

package booklock

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

func TestSetSortsAndDropsBlanks(t *testing.T) {
	require.Equal(t, []string{"a", "b"}, Set("b", "", "a", "b"))
	require.Empty(t, Set())
}

// Two holders of overlapping sets never both proceed: the second waits until
// the first releases, and a disjoint set never waits.
func TestHoldExcludesOverlapOnly(t *testing.T) {
	ctx := t.Context()
	rel, err := Hold(ctx, "x-1", "x-2")
	require.NoError(t, err)

	disjoint, err := Hold(ctx, "x-3")
	require.NoError(t, err)
	disjoint()

	short, cancel := context.WithTimeout(ctx, 50*time.Millisecond)
	defer cancel()
	_, err = Hold(short, "x-2", "x-4")
	require.ErrorIs(t, err, context.DeadlineExceeded)

	got := make(chan struct{})
	go func() {
		r, err := Hold(ctx, "x-4", "x-2")
		if err == nil {
			r()
		}
		close(got)
	}()
	select {
	case <-got:
		t.Fatal("overlapping Hold proceeded while x-2 was held")
	case <-time.After(30 * time.Millisecond):
	}
	rel()
	<-got
}

func TestTrackerHoldsUntilRelease(t *testing.T) {
	var tr Tracker
	rel, err := tr.Hold(t.Context(), "t-1", "t-2")
	require.NoError(t, err)
	require.True(t, tr.Holds("t-1"))
	require.False(t, tr.Holds("t-3"))
	rel()
	rel() // idempotent
	require.False(t, tr.Holds("t-1"))
}

func TestDoReleasesOnError(t *testing.T) {
	boom := context.Canceled
	require.ErrorIs(t, Do(t.Context(), []string{"d-1"}, func() error { return boom }), boom)
	r, err := Hold(t.Context(), "d-1")
	require.NoError(t, err)
	r()
}

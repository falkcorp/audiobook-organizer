// file: internal/booklock/listed_test.go
// guid: 7d012d4c-ddf1-4269-9852-03fa88580b3b

package booklock

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
)

// A listing that names a new book once the first set is held is read again
// under a hold that covers it: the returned listing is the one read under the
// hold, and every book it names is held until release.
func TestHoldListedWidensWhenTheListingGrows(t *testing.T) {
	calls := 0
	list := func() ([]string, error) {
		calls++
		if calls == 1 {
			return []string{"l-1"}, nil
		}
		return []string{"l-1", "l-2"}, nil
	}
	items, release, err := HoldListed(t.Context(), list, func(s string) string { return s })
	require.NoError(t, err)
	require.Equal(t, []string{"l-1", "l-2"}, items)
	require.Equal(t, 3, calls, "the first, the one under the narrow hold, the one under the widened hold")

	for _, id := range []string{"l-1", "l-2"} {
		short, cancel := context.WithTimeout(t.Context(), 20*time.Millisecond)
		_, herr := Hold(short, id)
		cancel()
		require.ErrorIs(t, herr, context.DeadlineExceeded, "%s must be held", id)
	}
	release()
	r, err := Hold(t.Context(), "l-1", "l-2")
	require.NoError(t, err)
	r()
}

// A listing that fails under the hold releases it.
func TestHoldListedReleasesOnListError(t *testing.T) {
	boom := errors.New("boom")
	calls := 0
	_, _, err := HoldListed(t.Context(), func() ([]string, error) {
		calls++
		if calls == 2 {
			return nil, boom
		}
		return []string{"le-1"}, nil
	}, func(s string) string { return s })
	require.ErrorIs(t, err, boom)
	r, err := Hold(t.Context(), "le-1")
	require.NoError(t, err)
	r()
}

// file: internal/plugins/metafetch/backfill_book_lock_test.go
// guid: a34977a9-daeb-42c3-a85c-c911b98d415e

package metafetch

import (
	"context"
	"testing"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/stretchr/testify/require"
	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
)

// parallelItems runs every item at once, like the native pool with enough
// workers: a book one item waits on must not hold up the others.
func parallelItems(ctx context.Context, _ tasks.Parallelism, n int, _ kindItemsOptions, fn func(context.Context, int) error) error {
	g, gctx := errgroup.WithContext(ctx)
	for i := range n {
		g.Go(func() error { return fn(gctx, i) })
	}
	return g.Wait()
}

// A metadata backfill (PerItem(books)) beside a job that holds one of its
// books: it writes every other book at once and waits only for the held one,
// whose write lands as soon as the holder lets go.
func TestBackfillBookLock_WaitsOnlyForTheHeldBook(t *testing.T) {
	s, fa, ids := genreFixture(t)
	const want = "Mystery, Thriller & Suspense; Literature & Fiction"

	release, err := booklock.Hold(context.Background(), ids["tagged"])
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			release()
		}
	}()

	type out struct {
		res genreBackfillResult
		err error
	}
	done := make(chan out, 1)
	go func() {
		env := genreBackfillEnv{
			kindEnv: kindEnv{
				Live:       true,
				Progress:   func(int, int, string) {},
				Items:      parallelItems,
				Checkpoint: func(any) error { return nil },
			},
			Store:     s,
			Writer:    s,
			NewClient: func() audibleIdentitySearcher { return fa },
		}
		res, err := genreBackfillCore(context.Background(), genreBackfillParams{}, env)
		done <- out{res, err}
	}()

	require.Eventually(t, func() bool { return genreOf(t, s, ids["empty"]) == want }, 5*time.Second, 10*time.Millisecond,
		"the book nobody holds is written while another is held")
	require.Never(t, func() bool { return genreOf(t, s, ids["tagged"]) != "Fiction" }, 300*time.Millisecond, 10*time.Millisecond,
		"the held book is not written under its holder")
	select {
	case <-done:
		t.Fatal("the backfill finished without the held book")
	default:
	}

	release()
	released = true
	select {
	case o := <-done:
		require.NoError(t, o.err)
		require.EqualValues(t, 2, o.res.Rewritten)
	case <-time.After(5 * time.Second):
		t.Fatal("the backfill did not finish after the book was released")
	}
	require.Equal(t, want, genreOf(t, s, ids["tagged"]))
}

// A book removed between the Audible lookup and the write is a counted skip,
// not an error.
func TestBackfillBookLock_GoneBookIsASkip(t *testing.T) {
	s, _, ids := genreFixture(t)
	release, gone, err := holdBackfillBook(context.Background(), s.GetBookByID, "no-such-book")
	require.NoError(t, err)
	require.True(t, gone)
	require.Nil(t, release, "nothing is held for a gone book")

	release, gone, err = holdBackfillBook(context.Background(), s.GetBookByID, ids["empty"])
	require.NoError(t, err)
	require.False(t, gone)
	release()
}

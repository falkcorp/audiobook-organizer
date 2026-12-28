// file: internal/server/dedup_merge_job_on_core_test.go
// guid: 77ccc408-2acb-46f0-add3-98a16be61b6e

package server

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
)

// The merge run is a valid live-only writer that shares dedup.book-merge's key,
// so it never runs beside a merge or a combine of the same books.
func TestDedupMergeJobNative_IsAValidWriterBesideBookMerge(t *testing.T) {
	d := (&Server{}).dedupMergeJobNative()
	assert.Equal(t, dedupMergeJobKind, d.Kind())
	assert.Empty(t, tasks.Problems(d))
	c := tasks.CommonOf(d)
	assert.False(t, c.Effects.IsReadOnly())
	assert.Equal(t, tasks.CommonOf((&Server{}).bookCombineNative(t7TestDeps(t), nil)).ConcurrencyKey, c.ConcurrencyKey)
	assert.Equal(t, dedupMergeJobOwnerRoute, c.Perms.OwnerRouteOnly)
}

// Without the tasks flip's client there is nothing to start, and the routes
// merge in the request.
func TestDedupMergeJobStarter_NilWithoutTheTaskClient(t *testing.T) {
	assert.Nil(t, (&Server{}).dedupMergeJobStarter())
}

// The merge run writes books only under each book's ref lock, so it declares
// PerItem(books) and dispatches beside a scan-process batch (row 26f); the
// rows keyed by the merged books (metadata_cache, indexes) go with them.
func TestDedupMergeJobNative_DeclaresBooksPerItem(t *testing.T) {
	eff := tasks.CommonOf((&Server{}).dedupMergeJobNative()).Effects
	assert.Equal(t, t7Res(bookres.Books, bookres.MetadataCache, bookres.Indexes), eff.PerItemSet())
}

// A merge waits for the scan lock of a book it merges, and only that book:
// a pair the scan is not holding merges at once.
func TestLockBooksForMerge_WaitsOnlyForTheScansBooks(t *testing.T) {
	s := &Server{}
	scan, err := scanlock.Books.LockSet(context.Background(), []string{"merge-lock-test-a"})
	require.NoError(t, err)

	rel, err := s.lockBooksForMerge(context.Background(), []string{"merge-lock-test-c", "merge-lock-test-d"})
	require.NoError(t, err, "a pair outside the scan's books merges at once")
	rel()

	got := make(chan func(), 1)
	go func() {
		r, err := s.lockBooksForMerge(context.Background(), []string{"merge-lock-test-a", "merge-lock-test-b"})
		if err == nil {
			got <- r
		}
	}()
	select {
	case <-got:
		t.Fatal("the merge took a book the scan holds")
	case <-time.After(50 * time.Millisecond):
	}
	scan.Release()
	select {
	case r := <-got:
		r()
	case <-time.After(5 * time.Second):
		t.Fatal("the merge never got the book after the scan let go")
	}
}

// A cancelled wait returns an error and holds nothing.
func TestLockBooksForMerge_CancelledWaitHoldsNothing(t *testing.T) {
	s := &Server{}
	scan, err := scanlock.Books.LockSet(context.Background(), []string{"merge-lock-test-e"})
	require.NoError(t, err)
	ctx, cancel := context.WithTimeout(context.Background(), 20*time.Millisecond)
	defer cancel()
	_, err = s.lockBooksForMerge(ctx, []string{"merge-lock-test-e", "merge-lock-test-f"})
	require.Error(t, err)
	scan.Release()
	h, ok := scanlock.Books.TryLockSet([]string{"merge-lock-test-f"})
	require.True(t, ok, "a failed lock must not keep the other book")
	h.Release()
}

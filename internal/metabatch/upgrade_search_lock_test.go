// file: internal/metabatch/upgrade_search_lock_test.go
// guid: e0ccf8b4-a071-4ee6-aa58-b314a7f6afba

package metabatch

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
)

// heldSearchFetcher records whether the book was locked while its search ran.
type heldSearchFetcher struct {
	*rankFetcher
	held *bool
}

func (h heldSearchFetcher) SearchMetadataForBook(id, q string, opts ...string) (*metafetch.SearchMetadataResponse, error) {
	if lk, free := scanlock.Books.TryLockSet([]string{id}); free {
		lk.Release()
	} else {
		*h.held = true
	}
	return h.rankFetcher.SearchMetadataForBook(id, q, opts...)
}

// The upgrade's search writes the book's answer-cache pointer row
// (metadata_cache), which books.scheduler.metadata-upgrade declares per item:
// so the search runs while the book is held, and the hold is released before
// the apply takes its own.
func TestUpgrade_TheSearchRunsUnderTheBooksLock(t *testing.T) {
	f := syntheticRankFixture()
	svc, fetcher := f.service(syntheticCandidate("Audible", 0.95))
	held := false
	svc.Fetcher = heldSearchFetcher{rankFetcher: fetcher, held: &held}
	out, err := svc.tryUpgradeBook(context.Background(), f.book.ID, "open_library")
	require.NoError(t, err)
	require.True(t, out.Upgraded, "the fixture no longer upgrades: %s", out.Reason)
	require.Equal(t, 1, fetcher.searches)
	require.True(t, held, "the search ran with the book unlocked")
	require.Zero(t, scanlock.Books.Held(), "a hold was left behind")
}

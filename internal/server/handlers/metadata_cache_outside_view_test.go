// file: internal/server/handlers/metadata_cache_outside_view_test.go
// guid: 2f6d8a14-b3c7-4e51-9a08-d4c1e7b52f63

package handlers

import (
	"context"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
)

// A cache row whose book is trashed or quarantined is outside the library's
// default view, the scope the ident chips count. The review panel used to
// count it in matched / applied / no_match anyway, so its numbers disagreed
// with the chips beside them. It now gets its own outside_view count and
// chip, stays listed (clickable, never deleted), and is not "unreviewable".
func TestGetCacheReviewResults_OutOfScopeBooksHaveTheirOwnChip(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := reviewSeed(t, 60)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)

	before, _ := serveReview(t, h, "all=true")
	var pending, applied string
	for _, r := range before.Data.Results {
		switch {
		case pending == "" && r.Status == "matched":
			pending = r.Book.ID
		case applied == "" && r.Status == "applied":
			applied = r.Book.ID
		}
	}
	require.NotEmpty(t, pending)
	require.NotEmpty(t, applied)
	require.Zero(t, before.Data.OutsideView)

	_, err := store.ModifyBook(pending, func(b *database.Book) error {
		yes := true
		b.MarkedForDeletion = &yes
		return nil
	})
	require.NoError(t, err)
	_, err = store.ModifyBook(applied, func(b *database.Book) error {
		now := time.Now()
		b.QuarantinedAt = &now
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, h.WarmReviewSnapshot(context.Background()))

	after, _ := serveReview(t, h, "all=true")
	require.Equal(t, 2, after.Data.OutsideView)
	require.Equal(t, before.Data.Matched-1, after.Data.Matched, "the trashed pending book leaves the pending count")
	require.Equal(t, before.Data.TotalApplied-1, after.Data.TotalApplied, "the quarantined applied book leaves the applied count")
	require.Equal(t, before.Data.Unreviewable, after.Data.Unreviewable, "out of scope is not unreviewable")
	for _, r := range after.Data.Results {
		require.NotEqual(t, pending, r.Book.ID)
		require.NotEqual(t, applied, r.Book.ID)
	}

	// The unreviewable listing equals its count: no outside_view rows in it.
	un, _ := serveReview(t, h, "all=true&bucket=unreviewable")
	// The bucket also serves the resolved-empty rows, which `unreviewable`
	// does not count (they have a verdict); nothing else.
	require.Equal(t, after.Data.Unreviewable+after.Data.ResolvedNoCandidates, len(un.Data.Results))
	for _, r := range un.Data.Results {
		require.NotEqual(t, unreviewableStatusOutsideView, r.Status)
	}

	// The chip lists exactly the rows it counts, and the rows are still there.
	page, _, _ := servePage(t, h, "chip=outside_view&limit=500")
	require.Equal(t, after.Data.OutsideView, page.Data.TotalCount)
	ids := map[string]bool{}
	for _, r := range page.Data.Results {
		ids[r.Book.ID] = true
	}
	require.Len(t, ids, after.Data.OutsideView)
	require.True(t, ids[pending] && ids[applied])
}

// A book merged into another one can still carry its primary flag. It is not a
// book anyone picks metadata for, so it leaves the review list for the chip.
func TestGetCacheReviewResults_MergedPrimaryBookLeavesTheReviewList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := reviewSeed(t, 60)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	before, _ := serveReview(t, h, "all=true")
	var pending string
	for _, r := range before.Data.Results {
		if r.Status == "matched" {
			pending = r.Book.ID
			break
		}
	}
	require.NotEmpty(t, pending)
	_, err := store.ModifyBook(pending, func(b *database.Book) error {
		into, primary := "survivor", true
		b.MergedIntoBookID, b.IsPrimaryVersion = &into, &primary
		return nil
	})
	require.NoError(t, err)
	require.NoError(t, h.WarmReviewSnapshot(context.Background()))

	after, _ := serveReview(t, h, "all=true")
	require.Equal(t, 1, after.Data.OutsideView)
	require.Equal(t, before.Data.Matched-1, after.Data.Matched)
	for _, r := range after.Data.Results {
		require.NotEqual(t, pending, r.Book.ID)
	}
}

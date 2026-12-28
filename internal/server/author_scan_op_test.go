// file: internal/server/author_scan_op_test.go
// guid: 5b0d7e32-9c41-4a86-b3f5-71e2a9c04d68

package server

import (
	"context"
	"encoding/json"
	"errors"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
)

// maintenance.author-dedup-scan (merged into dedup.author-scan, 04-P14a) once
// discarded GetAllAuthorBookCounts' error, ranked every group against an empty
// map and reported success. The test moved with the survivor: a failed count must
// fail the run.
func TestAuthorScanOp_FailsWhenBookCountsFail(t *testing.T) {
	countErr := errors.New("count backend unavailable")
	s := &Server{store: &database.MockStore{
		GetAllAuthorsFunc: func() ([]database.Author, error) {
			return []database.Author{{ID: 1, Name: "Alice Example"}, {ID: 2, Name: "Alice  Example"}}, nil
		},
		GetAllAuthorBookCountsFunc: func() (map[int]int, error) { return nil, countErr },
	}}
	reg := headops.New()
	require.NoError(t, s.RegisterAuthorDedupScanOp(reg))
	def, ok := reg.Def("dedup.author-scan")
	require.True(t, ok)

	err := def.Run(context.Background(), json.RawMessage(`{}`), &catalogTestReporter{})
	require.ErrorIs(t, err, countErr)
}

// A successful scan caches the groups the duplicates page reads back. This
// replaces the success test that went with the deleted maintenance copy.
func TestAuthorScanOp_SucceedsAndCachesGroups(t *testing.T) {
	s := &Server{
		store: &database.MockStore{
			GetAllAuthorsFunc: func() ([]database.Author, error) {
				return []database.Author{{ID: 1, Name: "Alice Example"}, {ID: 2, Name: "Alice  Example"},
					{ID: 3, Name: "Alice Example, Bob Sample"}}, nil
			},
			GetAllAuthorBookCountsFunc: func() (map[int]int, error) { return map[int]int{1: 3, 2: 1, 3: 2}, nil },
		},
		dedupCache: cache.NewWithLimit[gin.H]("dedup-test", time.Hour, 10),
	}
	reg := headops.New()
	require.NoError(t, s.RegisterAuthorDedupScanOp(reg))
	def, ok := reg.Def("dedup.author-scan")
	require.True(t, ok)

	require.NoError(t, def.Run(context.Background(), nil, &catalogTestReporter{}))

	got, ok := s.dedupCache.Get("author-duplicates")
	require.True(t, ok, "the scan must cache its groups under author-duplicates")
	require.Equal(t, 2, got["count"], "the pair, and the combined name as a split")
	require.Equal(t, []dedup.NameToFix{{Author: database.Author{ID: 3, Name: "Alice Example, Bob Sample"}, BookCount: 2,
		Reason: dedup.NameCombined}}, got["needs_split"])
}

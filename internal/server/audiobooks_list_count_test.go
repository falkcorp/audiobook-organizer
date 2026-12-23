// file: internal/server/audiobooks_list_count_test.go
// guid: 72e8d8d8-f10c-4f73-a884-e2ffa535e480

package server

import (
	"context"
	"testing"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// GET /audiobooks must report as `count` the number of books the same request
// lists across all its pages. With ?show_quarantined=true and no other filter
// it reported the PRIMARY count instead, leaving out every non-primary book it
// listed.
func TestAudiobookListCount_MatchesListedItems(t *testing.T) {
	srv, cleanup := setupTestServer(t)
	defer cleanup()

	yes, no := true, false
	now := time.Now()
	seed := []database.Book{
		{Title: "count primary", IsPrimaryVersion: &yes},
		{Title: "count nil primary"},
		{Title: "count alternate one", IsPrimaryVersion: &no},
		{Title: "count alternate two", IsPrimaryVersion: &no},
		{Title: "count quarantined", IsPrimaryVersion: &yes, QuarantinedAt: &now},
		{Title: "count trashed", IsPrimaryVersion: &yes, MarkedForDeletion: &yes},
	}
	for i := range seed {
		seed[i].FilePath = "/count/" + seed[i].Title + ".m4b"
		created, err := srv.Ops().CreateBook(&seed[i])
		require.NoError(t, err)
		// Read back: the case is only real if the flags were stored.
		got, err := srv.Ops().GetBookByID(created.ID)
		require.NoError(t, err)
		require.Equal(t, seed[i].IsPrimaryVersion != nil && !*seed[i].IsPrimaryVersion,
			got.IsPrimaryVersion != nil && !*got.IsPrimaryVersion, seed[i].Title)
		require.Equal(t, seed[i].QuarantinedAt != nil, got.QuarantinedAt != nil, seed[i].Title)
	}

	titleFilter := []audiobooks.FieldFilter{{Field: "title", Value: "count"}}
	for _, tc := range []struct {
		name            string
		filters         ListFilters
		showQuarantined bool
		want            int
	}{
		{name: "default", want: 4},
		{name: "show_quarantined", showQuarantined: true, want: 5},
		{name: "show_quarantined with a field filter", filters: ListFilters{FieldFilters: titleFilter}, showQuarantined: true, want: 5},
	} {
		t.Run(tc.name, func(t *testing.T) {
			// limit 1 as well as the whole set: a count that fell back to the
			// page length would pass the unpaginated request.
			for _, limit := range []int{100, 1} {
				resp, err := srv.buildAudiobookListResponse(context.Background(), limit, 0, "", nil, nil, tc.filters, tc.showQuarantined)
				require.NoError(t, err)
				assert.Len(t, resp["items"], min(limit, tc.want), "limit=%d", limit)
				assert.Equal(t, tc.want, resp["count"], "limit=%d", limit)
			}
		})
	}
}

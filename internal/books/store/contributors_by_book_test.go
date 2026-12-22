// file: internal/books/store/contributors_by_book_test.go
// guid: 6d2d7d3a-86c6-42cb-b8e5-18707672a4d4

package store

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"
)

// More than one chunk, so the pooled path runs: every book keeps its own
// credits in order, a vanished person is skipped, and each person is read once.
func TestContributorsByBookIDs_LargeSet(t *testing.T) {
	const books = contributorChunk*5 + 7
	ids := make([]string, books)
	index := map[string]int{}
	for i := range ids {
		ids[i] = fmt.Sprintf("b%04d", i)
		index[ids[i]] = i
	}
	var mu sync.Mutex
	reads := map[int]int{}

	got, err := contributorsByBookIDs(t.Context(), ids,
		func(id string) ([]BookAuthor, error) {
			i := index[id]
			if i == 3 {
				return nil, nil
			}
			return []BookAuthor{{AuthorID: i%300 + 1}, {AuthorID: 999}, {AuthorID: 1}}, nil
		},
		func(ba BookAuthor) int { return ba.AuthorID },
		func(id int) (*Author, error) {
			mu.Lock()
			reads[id]++
			mu.Unlock()
			if id == 999 {
				return nil, nil
			}
			return &Author{ID: id}, nil
		})
	require.NoError(t, err)
	require.Len(t, got, books)
	for i, id := range ids {
		if i == 3 {
			require.Contains(t, got, id)
			require.Empty(t, got[id])
			continue
		}
		require.Equal(t, []Author{{ID: i%300 + 1}, {ID: 1}}, got[id], id)
	}
	for id, n := range reads {
		require.Equal(t, 1, n, "author %d", id)
	}
}

func TestContributorsByBookIDs_StopsOnErrorAndCancel(t *testing.T) {
	ids := make([]string, contributorChunk*4)
	for i := range ids {
		ids[i] = fmt.Sprintf("b%04d", i)
	}
	boom := errors.New("boom")
	personID := func(ba BookAuthor) int { return ba.AuthorID }
	person := func(int) (*Author, error) { return nil, boom }

	_, err := contributorsByBookIDs(t.Context(), ids,
		func(string) ([]BookAuthor, error) { return []BookAuthor{{AuthorID: 7}}, nil }, personID, person)
	require.ErrorIs(t, err, boom)

	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	_, err = contributorsByBookIDs(ctx, ids,
		func(string) ([]BookAuthor, error) { return nil, nil }, personID, person)
	require.ErrorIs(t, err, context.Canceled)
}

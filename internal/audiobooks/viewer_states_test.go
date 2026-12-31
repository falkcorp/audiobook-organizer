// file: internal/audiobooks/viewer_states_test.go
// guid: 889c5deb-d31e-41b1-bcf1-116845a037d9

package audiobooks

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A library walk lists the viewer's rows once instead of reading one per book.
func TestViewerStateReader(t *testing.T) {
	ids, fin := stubIDs(500)
	for name, tc := range map[string]struct {
		n             int
		listErr       error
		points, lists int
	}{
		"few books":     {n: walkPointReadMax, points: walkPointReadMax},
		"a library":     {n: 500, points: walkPointReadMax, lists: 1},
		"a failed list": {n: 500, listErr: errors.New("undecodable row"), points: 500, lists: 1},
	} {
		t.Run(name, func(t *testing.T) {
			stub := &stateStub{finished: fin, listErr: tc.listErr}
			stateOf := NewAudiobookService(stub).viewerStateReader(context.Background(), "alice")
			for _, id := range ids[:tc.n] {
				require.Equal(t, fin[id], stateOf(id) != nil, id)
			}
			require.Equal(t, tc.points, stub.points)
			require.Equal(t, tc.lists, stub.lists)
		})
	}
}

// A finished book the window does not reach is still found, counted and paged; with
// the rows unreadable the search answers from the window, as it did before.
func TestSearchWithBleve_PerUserPastTheWindow(t *testing.T) {
	t.Cleanup(SetSearchPostFilterWindowForTesting(2))
	svc := wholeSendService(t)
	seen := map[string]bool{}
	for offset := range 4 {
		books, total, err := svc.searchWithBleve(context.Background(), "read_status:finished", 1, offset, "alice", nil, hydratePage)
		require.NoError(t, err)
		require.Equal(t, 3, total)
		for _, b := range books {
			seen[b.ID] = true
		}
	}
	require.Equal(t, map[string]bool{"b1": true, "b3": true, "b5": true}, seen)

	for q, want := range map[string]int{
		"read_status:unstarted": 2, "-read_status:finished": 3,
		"-read_status:finished -read_status:unstarted": 1, "author:kyle read_status:in_progress": 1,
	} {
		_, total, err := svc.searchWithBleve(context.Background(), q, 50, 0, "alice", nil, hydratePage)
		require.NoError(t, err, q)
		require.Equal(t, want, total, q)
	}

	broken := wholeSendServiceOver(t, func(st database.Store) database.Store {
		return &stateStub{Store: st, finished: map[string]bool{"b1": true, "b3": true, "b5": true}, listErr: errors.New("undecodable row")}
	})
	_, total, err := broken.searchWithBleve(context.Background(), "read_status:finished", 50, 0, "alice", nil, hydratePage)
	require.NoError(t, err)
	require.LessOrEqual(t, total, 2)
}

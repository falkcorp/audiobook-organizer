// file: internal/plugins/maintenance/review_hold_payload_check_test.go
// guid: b2bc3f60-4fc3-4100-bd53-e9bbba414cb9

package maintenance

import (
	"errors"
	"fmt"
	"testing"

	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

func TestReviewHoldPayloadCheck(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })

	add := func(n int, kind, payload string) database.ReviewItem {
		t.Helper()
		it, err := store.UpsertReviewItem(database.ReviewItem{
			Kind: kind, DedupKey: fmt.Sprintf("hold-%d", n), Summary: "hold", Payload: payload,
		})
		require.NoError(t, err)
		return it
	}
	// The bad holds are the oldest, so a listing cut at the default 50 would
	// miss them.
	decided := add(0, "regroup.multidisc", "{not json")
	_, err = store.DecideReviewItem(decided.ID, database.ReviewStatusRejected, "", decided.UpdatedAt)
	require.NoError(t, err)
	pending := add(1, "regroup.multidisc", `{"folder":"a"}trailing`)
	other := add(2, "regroup.anthology", "[")
	add(3, "regroup.anthology", "")
	for i := 4; i < 64; i++ {
		add(i, "regroup.ambiguous", `{"folder":"gotham"}`)
	}

	def := reviewHoldPayloadCheckDef(store, nil)
	taskstest.Conformance(t, def)
	require.True(t, tasks.CommonOf(def).Effects.IsReadOnly())
	for _, mode := range []tasks.Mode{tasks.ModePreview, tasks.ModeLive} {
		raw, _, err := runT6G1Full(t, def, mode, nil, "", nil)
		require.NoError(t, err)
		res, err := checkReviewHoldPayloads(store)
		require.NoError(t, err)
		require.Contains(t, string(raw), `"bad":3`)
		require.Equal(t, 64, res.Scanned)
		require.Equal(t, 3, res.Bad)
		require.Equal(t, 1, res.Empty)
		require.False(t, res.Truncated)
		require.Equal(t, map[string]int{"regroup.multidisc": 2, "regroup.anthology": 1}, res.BadByKind)
		got := map[string]string{}
		for _, b := range res.Items {
			require.NotEmpty(t, b.Error)
			got[b.ID] = b.Status
		}
		require.Equal(t, map[string]string{
			decided.ID: database.ReviewStatusRejected,
			pending.ID: database.ReviewStatusPending,
			other.ID:   database.ReviewStatusPending,
		}, got)
		require.Equal(t, "64 review holds checked, 3 with an unreadable payload", tasks.ResultSummary(res))
	}
}

func TestReviewHoldPayloadCheckCapsTheListNotTheCount(t *testing.T) {
	items := make([]database.ReviewItem, reviewHoldPayloadCheckCap+2)
	for i := range items {
		items[i] = database.ReviewItem{ID: fmt.Sprintf("%04d", i), Kind: "regroup.multidisc", Payload: "{"}
	}
	res, err := checkReviewHoldPayloads(&database.MockStore{
		ListReviewItemsFunc: func(database.ReviewFilter) ([]database.ReviewItem, int, error) {
			return items, len(items), nil
		},
	})
	require.NoError(t, err)
	require.Equal(t, len(items), res.Bad)
	require.Len(t, res.Items, reviewHoldPayloadCheckCap)
	require.True(t, res.Truncated)
}

func TestReviewHoldPayloadCheckFailsOnAListError(t *testing.T) {
	def := reviewHoldPayloadCheckDef(&database.MockStore{
		ListReviewItemsFunc: func(database.ReviewFilter) ([]database.ReviewItem, int, error) {
			return nil, 0, errors.New("pebble closed")
		},
	}, nil)
	_, _, err := runT6G1Full(t, def, tasks.ModeLive, nil, "", nil)
	require.ErrorContains(t, err, "pebble closed")
}

// file: internal/metafetch/publisher_record_test.go
// guid: 75d3defb-dd81-43cc-be3f-4bef576a9ba9

package metafetch

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// An apply whose publisher is a merged-away spelling stores the merged name, and
// its history holds what was stored, so undoing the apply still takes it off.
func TestApply_MergedPublisherSpellingUndoes(t *testing.T) {
	st, aid := repairOptsStore(t)
	mk := func(title, pub string) {
		_, err := st.CreateBook(&database.Book{Title: title, FilePath: "/lib/" + title, Publisher: &pub})
		require.NoError(t, err)
	}
	mk("one", "Synthetic Audio")
	mk("two", "Synthetic Media")
	_, err := st.ReconcilePublishers(context.Background())
	require.NoError(t, err)
	keep, err := st.FindPublisher("Synthetic Audio")
	require.NoError(t, err)
	lose, err := st.FindPublisher("Synthetic Media")
	require.NoError(t, err)
	plan, err := st.PlanPublisherMerge(keep.ID, []int{lose.ID}, "")
	require.NoError(t, err)
	require.NoError(t, st.ApplyPublisherMerge(plan))

	svc := NewService(st)
	id := mkRepairOptsBook(t, st, aid, "")
	cand := repairOptsCand()
	cand.Publisher = "SYNTHETIC MEDIA"
	_, err = svc.ApplyMetadataCandidateWithOptions(id, cand, []string{"publisher"}, ApplyOptions{BatchID: "b"})
	require.NoError(t, err)
	b, err := st.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b.Publisher)
	require.Equal(t, "Synthetic Audio", *b.Publisher)

	res, err := svc.UndoApplyBatch(id, "b")
	require.NoError(t, err)
	require.NotContains(t, res.ChangedSince, "publisher")
	b, err = st.GetBookByID(id)
	require.NoError(t, err)
	require.True(t, b.Publisher == nil || *b.Publisher == "")
}

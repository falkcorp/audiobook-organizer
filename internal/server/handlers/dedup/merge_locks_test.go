// file: internal/server/handlers/dedup/merge_locks_test.go
// guid: 173a9145-d84e-409c-93a1-c7fb229e33cb

package deduphandler_test

import (
	"context"
	"errors"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	deduphandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/dedup"
)

// recordingLocks wires a lock hook that records each call and whether a lock
// is held, so a test can check the merge ran inside it.
type recordingLocks struct {
	calls [][]string
	held  bool
	err   error
}

func (r *recordingLocks) wire(h *deduphandler.Handler) {
	h.SetMergeBookLocks(func(_ context.Context, ids []string) (func(), error) {
		r.calls = append(r.calls, append([]string(nil), ids...))
		if r.err != nil {
			return nil, r.err
		}
		r.held = true
		return func() { r.held = false }, nil
	})
}

// A pair's merge runs holding both books' locks, and lets them go after.
func TestRunMergeJob_MergesAPairUnderItsBookLocks(t *testing.T) {
	h, d := newHandler(t)
	locks := &recordingLocks{}
	locks.wire(h)
	id, aID, bID := insertCandidate(t, d.es, "book-a", "book-b")
	trashed := true
	d.store.EXPECT().GetBookByID(bID).Return(&database.Book{ID: bID, MarkedForDeletion: &trashed}, nil)
	allowLabelCaptureReads(d)
	var heldDuringMerge bool
	d.engine.EXPECT().MergeJournaled(id, aID, bID, "", mock.Anything).
		Run(func(int64, string, string, string, string) { heldDuringMerge = locks.held }).
		Return(&merge.Result{PrimaryID: aID}, "journal-1", nil).Once()
	d.engine.EXPECT().CleanupCandidatesAfterMerge([]string{bID}).Return(0).Once()

	res, err := h.RunMergeJob(context.Background(), deduphandler.MergeJobParams{
		Scope: deduphandler.MergeScopeCandidates, CandidateIDs: []int64{id},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Merged)
	assert.Equal(t, [][]string{{aID, bID}}, locks.calls)
	assert.True(t, heldDuringMerge, "the merge must run inside the lock")
	assert.False(t, locks.held, "the lock must be released after the merge")
}

// A pair whose books cannot be locked (the run was cancelled while it
// waited) is reported failed and not merged; it stays pending for next time.
func TestRunMergeJob_LockFailureLeavesThePairPending(t *testing.T) {
	h, d := newHandler(t)
	locks := &recordingLocks{err: errors.New("context canceled")}
	locks.wire(h)
	allowLabelCaptureReads(d)
	id, _, _ := insertCandidate(t, d.es, "book-a", "book-b")

	res, err := h.RunMergeJob(context.Background(), deduphandler.MergeJobParams{
		Scope: deduphandler.MergeScopeCandidates, CandidateIDs: []int64{id},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Merged)
	require.Len(t, res.Failures, 1)
	assert.Contains(t, res.Failures[0].Reason, "could not lock")
	c, err := d.es.GetCandidateByID(id)
	require.NoError(t, err)
	assert.Equal(t, "pending", c.Status)
}

// A cluster merge locks every book in the cluster at once.
func TestRunMergeJob_ClusterLocksEveryBook(t *testing.T) {
	h, d := newHandler(t)
	locks := &recordingLocks{}
	locks.wire(h)
	d.store.EXPECT().GetBookByID(mock.Anything).Return(&database.Book{ID: "x"}, nil).Maybe()
	var heldDuringMerge bool
	d.engine.EXPECT().MergeBooksJournaled(int64(0), mock.Anything, mock.Anything, mock.Anything).
		Run(func(int64, []string, string, string) { heldDuringMerge = locks.held }).
		Return(&merge.Result{PrimaryID: "id1"}, []string{"t"}, nil).Once()
	d.engine.EXPECT().CleanupCandidatesAfterMerge(mock.Anything).Return(0).Maybe()

	_, err := h.RunMergeJob(context.Background(), deduphandler.MergeJobParams{
		Scope: deduphandler.MergeScopeCluster, BookIDs: []string{"id1", "id2", "id3"},
	}, nil)
	require.NoError(t, err)
	require.Len(t, locks.calls, 1)
	assert.ElementsMatch(t, []string{"id1", "id2", "id3"}, locks.calls[0])
	assert.True(t, heldDuringMerge)
	assert.False(t, locks.held)
}

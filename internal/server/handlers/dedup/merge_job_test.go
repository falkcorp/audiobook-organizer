// file: internal/server/handlers/dedup/merge_job_test.go
// guid: 926a7a3d-45df-44b4-b8ba-64838657095a

package deduphandler_test

import (
	"context"
	"encoding/json"
	"net/http"
	"strconv"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/mock"
	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	deduphandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/dedup"
)

// withStarter wires a recording starter, as the server does under the tasks flip.
func withStarter(h *deduphandler.Handler) *[]deduphandler.MergeJobParams {
	var got []deduphandler.MergeJobParams
	h.SetMergeJobStarter(func(_ context.Context, raw json.RawMessage) (string, error) {
		var p deduphandler.MergeJobParams
		if err := json.Unmarshal(raw, &p); err != nil {
			return "", err
		}
		got = append(got, p)
		return "run-1", nil
	})
	return &got
}

func startedRunID(t *testing.T, body []byte) string {
	t.Helper()
	var env struct {
		Data struct {
			OperationID string `json:"operation_id"`
		} `json:"data"`
	}
	require.NoError(t, json.Unmarshal(body, &env))
	return env.Data.OperationID
}

// With a starter wired, the single Merge answers 202 with a run and merges
// nothing in the request (the engine mock has no expectation).
func TestLinkDedupCandidate_StartsAMergeRun(t *testing.T) {
	h, d := newHandler(t)
	got := withStarter(h)
	id, aID, _ := insertCandidate(t, d.es, "book-a", "book-b")

	w := doReq(t, h.LinkDedupCandidate, http.MethodPost, "/api/v1/dedup/candidates/1/link",
		map[string]string{"keep_id": aID}, ginID(id))
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	assert.Equal(t, "run-1", startedRunID(t, w.Body.Bytes()))
	require.Len(t, *got, 1)
	assert.Equal(t, deduphandler.MergeJobParams{Scope: deduphandler.MergeScopeCandidates, CandidateIDs: []int64{id}, KeepID: aID}, (*got)[0])
}

// A wrong keep_id is still refused in the request, before any run exists.
func TestLinkDedupCandidate_RefusesABadKeepBeforeTheRun(t *testing.T) {
	h, d := newHandler(t)
	got := withStarter(h)
	id, _, _ := insertCandidate(t, d.es, "book-a", "book-b")
	w := doReq(t, h.LinkDedupCandidate, http.MethodPost, "/api/v1/dedup/candidates/1/link",
		map[string]string{"keep_id": "someone-else"}, ginID(id))
	assert.Equal(t, http.StatusBadRequest, w.Code)
	assert.Empty(t, *got)
}

// Bulk merge resolves and checks the confirmed filter in the request, then
// hands the run exactly the pairs it resolved.
func TestBulkLinkDedupCandidates_StartsARunWithTheResolvedPairs(t *testing.T) {
	h, d := newHandler(t)
	got := withStarter(h)
	d.store.EXPECT().GetBookByID(mock.Anything).Return(&database.Book{ID: "x"}, nil).Maybe()
	id1, _, _ := insertCandidate(t, d.es, "book-a", "book-b")
	id2, _, _ := insertCandidate(t, d.es, "book-c", "book-d")

	w := doReq(t, h.BulkLinkDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/bulk-link",
		map[string]any{"expected_total": 2, "keep_side": "a"}, nil)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Len(t, *got, 1)
	assert.Equal(t, deduphandler.MergeScopeBulk, (*got)[0].Scope)
	assert.Equal(t, "a", (*got)[0].KeepSide)
	assert.ElementsMatch(t, []int64{id1, id2}, (*got)[0].CandidateIDs)
}

func TestLinkSelectedDedupCandidates_StartsOneRun(t *testing.T) {
	h, _ := newHandler(t)
	got := withStarter(h)
	w := doReq(t, h.LinkSelectedDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/link-selected",
		map[string]any{"candidate_ids": []int64{3, 4, 3, 0}}, nil)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Len(t, *got, 1)
	assert.Equal(t, []int64{3, 4}, (*got)[0].CandidateIDs)
}

func TestLinkSelectedDedupCandidates_RefusesAnEmptyList(t *testing.T) {
	h, _ := newHandler(t)
	withStarter(h)
	w := doReq(t, h.LinkSelectedDedupCandidates, http.MethodPost, "/api/v1/dedup/candidates/link-selected",
		map[string]any{"candidate_ids": []int64{}}, nil)
	assert.Equal(t, http.StatusBadRequest, w.Code)
}

func TestLinkDedupCluster_StartsAMergeRun(t *testing.T) {
	h, _ := newHandler(t)
	got := withStarter(h)
	w := doReq(t, h.LinkDedupCluster, http.MethodPost, "/api/v1/dedup/candidates/link-cluster",
		map[string]any{"book_ids": []string{"id1", "id2"}, "primary_book_id": "id2"}, nil)
	require.Equal(t, http.StatusAccepted, w.Code, w.Body.String())
	require.Len(t, *got, 1)
	assert.Equal(t, deduphandler.MergeJobParams{Scope: deduphandler.MergeScopeCluster, BookIDs: []string{"id1", "id2"}, PrimaryBookID: "id2"}, (*got)[0])
}

// The run merges, drops the caches, reads the merged-away book back, closes a
// leftover pair that still names it, and reports all of it.
func TestRunMergeJob_MergesClearsCachesAndProvesTheLoserGone(t *testing.T) {
	h, d := newHandler(t)
	id, aID, bID := insertCandidate(t, d.es, "book-a", "book-b")
	// A second pair names the loser; the merge's own sweep is a mock, so the
	// proof step is what closes it.
	leftover, _, _ := insertCandidate(t, d.es, "book-b", "book-z")
	trashed := true
	// Registered before the label reads' catch-all, so the read-back sees the trashed loser.
	d.store.EXPECT().GetBookByID(bID).Return(&database.Book{ID: bID, MarkedForDeletion: &trashed}, nil)
	allowLabelCaptureReads(d)
	d.engine.EXPECT().MergeJournaled(id, aID, bID, "", mock.Anything).
		Return(&merge.Result{PrimaryID: aID}, "journal-1", nil).Once()
	d.engine.EXPECT().CleanupCandidatesAfterMerge([]string{bID}).Return(0).Once()
	var cleared []string
	h.SetAfterMerge(func(ids []string) { cleared = ids })

	var lastMsg string
	res, err := h.RunMergeJob(context.Background(), deduphandler.MergeJobParams{
		Scope: deduphandler.MergeScopeCandidates, CandidateIDs: []int64{id},
	}, func(_, _ int, msg string) { lastMsg = msg })
	require.NoError(t, err)
	assert.Equal(t, 1, res.Requested)
	assert.Equal(t, 1, res.Merged)
	assert.True(t, res.CachesCleared)
	assert.Equal(t, []string{bID}, cleared)
	assert.Equal(t, []string{bID}, res.MergedAwayBookIDs)
	assert.Equal(t, 1, res.Verify.Checked)
	assert.Equal(t, 1, res.Verify.Gone)
	assert.Empty(t, res.Verify.StillLive)
	assert.Equal(t, 1, res.Verify.StalePairsClosed)
	assert.Contains(t, lastMsg, "Merged 1 of 1")
	assert.Contains(t, lastMsg, "1 of 1 merged-away books confirmed gone")

	c, err := d.es.GetCandidateByID(leftover)
	require.NoError(t, err)
	assert.Equal(t, "merged", c.Status)
	c, err = d.es.GetCandidateByID(id)
	require.NoError(t, err)
	assert.Equal(t, "merged", c.Status)
}

// Linking a pair as versions leaves the loser live but non-primary. It is not
// "gone", yet a pending pair still naming it can no longer be acted on, so the
// proof step closes that pair too (2026-12-20: a linked loser kept showing up
// in the Dupes queue).
func TestRunMergeJob_ClosesPairsNamingALinkedNonPrimaryLoser(t *testing.T) {
	h, d := newHandler(t)
	id, aID, bID := insertCandidate(t, d.es, "book-a", "book-b")
	leftover, _, _ := insertCandidate(t, d.es, "book-b", "book-z")
	notPrimary := false
	d.store.EXPECT().GetBookByID(bID).Return(&database.Book{ID: bID, IsPrimaryVersion: &notPrimary}, nil)
	allowLabelCaptureReads(d)
	d.engine.EXPECT().MergeJournaled(id, aID, bID, mock.Anything, mock.Anything).
		Return(&merge.Result{PrimaryID: aID}, "journal-1", nil).Once()
	d.engine.EXPECT().CleanupCandidatesAfterMerge([]string{bID}).Return(0).Once()

	res, err := h.RunMergeJob(context.Background(), deduphandler.MergeJobParams{
		Scope: deduphandler.MergeScopeCandidates, CandidateIDs: []int64{id},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Verify.Gone)
	assert.Equal(t, []string{bID}, res.Verify.StillLive)
	assert.Equal(t, 1, res.Verify.StalePairsClosed)
	c, err := d.es.GetCandidateByID(leftover)
	require.NoError(t, err)
	assert.Equal(t, "merged", c.Status)
}

// A refusal is counted with its reason and the pair stays pending.
func TestRunMergeJob_ReportsARefusalWithItsReason(t *testing.T) {
	h, d := newHandler(t)
	allowLabelCaptureReads(d)
	id, aID, bID := insertCandidate(t, d.es, "book-a", "book-b")
	d.engine.EXPECT().MergeJournaled(id, aID, bID, "", mock.Anything).
		Return(nil, "", &merge.SoftDeletedInputError{BookID: aID}).Once()

	res, err := h.RunMergeJob(context.Background(), deduphandler.MergeJobParams{
		Scope: deduphandler.MergeScopeCandidates, CandidateIDs: []int64{id},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Merged)
	assert.Equal(t, 1, res.Refused)
	require.Len(t, res.Failures, 1)
	assert.Equal(t, id, res.Failures[0].CandidateID)
	assert.NotEmpty(t, res.Failures[0].Reason)
	c, err := d.es.GetCandidateByID(id)
	require.NoError(t, err)
	assert.Equal(t, "pending", c.Status)
}

// A bulk run leaves a pair decided after the confirmation alone.
func TestRunMergeJob_BulkSkipsAPairDecidedSinceConfirmation(t *testing.T) {
	h, d := newHandler(t)
	id, _, _ := insertCandidate(t, d.es, "book-a", "book-b")
	require.NoError(t, d.es.UpdateCandidateStatus(id, "dismissed"))
	d.store.EXPECT().GetBookByID(mock.Anything).Return(&database.Book{ID: "x"}, nil).Maybe()

	res, err := h.RunMergeJob(context.Background(), deduphandler.MergeJobParams{
		Scope: deduphandler.MergeScopeBulk, CandidateIDs: []int64{id},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Merged)
	assert.Equal(t, 1, res.Refused)
	assert.Contains(t, res.Failures[0].Reason, "dismissed")
}

func ginID(id int64) gin.Params {
	return gin.Params{{Key: "id", Value: strconv.FormatInt(id, 10)}}
}

// A run started again after a restart skips the pairs it already merged.
func TestRunMergeJob_SkipsAPairAlreadyMerged(t *testing.T) {
	h, d := newHandler(t)
	id, _, _ := insertCandidate(t, d.es, "book-a", "book-b")
	require.NoError(t, d.es.UpdateCandidateStatus(id, "merged"))

	res, err := h.RunMergeJob(context.Background(), deduphandler.MergeJobParams{
		Scope: deduphandler.MergeScopeCandidates, CandidateIDs: []int64{id},
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 0, res.Merged)
	assert.Equal(t, 1, res.AlreadyMerged)
	assert.Empty(t, res.Failures)
}

// A cluster run leaves out books already in the trash, and merges nothing when
// only one live book is left.
func TestRunMergeJob_ClusterLeavesOutTrashedBooks(t *testing.T) {
	h, d := newHandler(t)
	trashed := true
	d.store.EXPECT().GetBookByID("id1").Return(&database.Book{ID: "id1"}, nil)
	d.store.EXPECT().GetBookByID("id2").Return(&database.Book{ID: "id2", MarkedForDeletion: &trashed}, nil)
	d.store.EXPECT().GetBookByID("id3").Return(&database.Book{ID: "id3"}, nil)
	d.engine.EXPECT().MergeBooksJournaled(int64(0), []string{"id1", "id3"}, "", mock.Anything).
		Return(&merge.Result{PrimaryID: "id1"}, []string{"j"}, nil).Once()

	res, err := h.RunMergeJob(context.Background(), deduphandler.MergeJobParams{
		Scope: deduphandler.MergeScopeCluster, BookIDs: []string{"id1", "id2", "id3"}, PrimaryBookID: "id2",
	}, nil)
	require.NoError(t, err)
	assert.Equal(t, 1, res.Merged)
	assert.Equal(t, []string{"id3"}, res.MergedAwayBookIDs)
}

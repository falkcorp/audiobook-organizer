// file: internal/server/handlers/metadata_cache_actionable_test.go
// guid: e755d9fd-93c2-4169-99b8-4afea5c9caf9

package handlers

import (
	"context"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
)

func pageIDs(p pageResp) []string {
	out := []string{}
	for _, r := range p.Data.Results {
		out = append(out, r.Book.ID)
	}
	return out
}

// The count the badge shows and the list the cards come from are one filter,
// and every row it leaves out is one that needs nothing: rejected by the owner,
// or already in the needs-attention list because its apply broke.
func TestReviewPreset_CountIsTheList(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	require.NoError(t, h.WarmReviewSnapshot(context.Background()))

	all, _, _ := servePage(t, h, "preset=actionable&limit=500")
	ids := pageIDs(all)
	require.GreaterOrEqual(t, len(ids), 3, "the fixture must hold enough pending matches to take two away")
	for i, r := range all.Data.Results {
		require.Equal(t, "matched", r.Status)
		if i > 0 {
			require.GreaterOrEqual(t, all.Data.Results[i-1].Candidate.Score, r.Candidate.Score, "best first")
		}
	}
	n, err := h.CountActionable(context.Background())
	require.NoError(t, err)
	require.Equal(t, len(ids), n)

	rejected, stuck := all.Data.Results[0], ids[1]
	key := metafetch.RejectedCandidateStoreKey(rejected.Book.ID, rejected.Candidate.Source, rejected.Candidate.Title)
	require.NoError(t, store.SetRaw(key, metafetch.RejectionValue(nil, nil)))
	h.SetOutcomes(fakeFailedReader{failed: map[outcomes.Stage]map[string]outcomes.Reason{
		outcomes.StageCandidateApply: {stuck: outcomes.ReasonApplyError, ids[2]: outcomes.ReasonGateRefused},
	}})
	after, _, _ := servePage(t, h, "preset=actionable&limit=500")
	require.ElementsMatch(t, ids[2:], pageIDs(after), "a gate refusal is an answer, so that book stays")
	n, err = h.CountActionable(context.Background())
	require.NoError(t, err)
	require.Equal(t, len(ids)-2, n)

	broke, _, _ := servePage(t, h, "chip=apply_stuck&limit=500")
	require.Equal(t, []string{stuck}, pageIDs(broke))
	n, err = h.CountStuckApplies(context.Background())
	require.NoError(t, err)
	require.Equal(t, 1, n)
}

func TestReviewPreset_Refusals(t *testing.T) {
	for _, params := range []map[string]string{
		{"preset": "everything"},
		{"preset": "actionable", "chip": "matched"},
		{"preset": "actionable", "bucket": "unreviewable"},
	} {
		_, err := parseReviewQuery(func(k string) string { return params[k] })
		require.Error(t, err, "%v", params)
	}
}

func TestCountActionable_ColdSnapshotIsNotReady(t *testing.T) {
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	hold := make(chan struct{})
	t.Cleanup(func() { close(hold) })
	h.SetBackgroundRunner(context.Background(), func(fn func()) bool {
		go func() { <-hold }()
		return true
	})
	_, err := h.CountActionable(context.Background())
	require.ErrorIs(t, err, ErrReviewNotReady)
}

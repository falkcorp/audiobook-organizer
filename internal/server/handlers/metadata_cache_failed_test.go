// file: internal/server/handlers/metadata_cache_failed_test.go
// guid: 9a4d6c28-3e71-4b05-8f92-b1c7d0e5a346

package handlers

import (
	"context"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
)

type fakeFailedReader struct {
	failed map[outcomes.Stage]map[string]outcomes.Reason
}

func (f fakeFailedReader) Failures(string, outcomes.Stage, int) ([]outcomes.Entry, error) {
	return nil, nil
}
func (f fakeFailedReader) ArchiveSummaries(string) (map[outcomes.Stage]outcomes.ArchiveSummary, error) {
	return nil, nil
}
func (f fakeFailedReader) Archived(string, outcomes.Stage) ([]outcomes.Entry, error) { return nil, nil }
func (f fakeFailedReader) Last(string) (map[outcomes.Stage]outcomes.Entry, error)    { return nil, nil }
func (f fakeFailedReader) FailedBooks(st outcomes.Stage) (map[string]outcomes.Reason, error) {
	return f.failed[st], nil
}

var _ outcomes.Reader = fakeFailedReader{}

// The failed chips count the in-scope panel rows whose book's latest outcome
// in the stage group failed, and clicking one lists exactly those rows. A
// failed book with no row in the panel (here a book id the cache never saw) is
// not counted, so the count is never larger than the list behind it.
func TestReview_FailedChipsCountAndListTheSameRows(t *testing.T) {
	gin.SetMode(gin.TestMode)
	store, svc := goldenReviewStore(t)
	h := NewMetadataCacheHandler(store, svc, nil, taskstart.Starter{}, nil)
	h.SetOutcomes(fakeFailedReader{failed: map[outcomes.Stage]map[string]outcomes.Reason{
		outcomes.StageTagWrite:         {goldenBookID(1): outcomes.ReasonWriteError, goldenBookID(2): outcomes.ReasonPartialFailure},
		outcomes.StageVerifyAfterWrite: {goldenBookID(2): outcomes.ReasonVerifyMismatch},
		outcomes.StageCandidateApply:   {goldenBookID(3): outcomes.ReasonGateRefused, "not-in-the-panel": outcomes.ReasonApplyError},
	}})
	require.NoError(t, h.WarmReviewSnapshot(context.Background()))

	page, _, _ := servePage(t, h, "limit=500")
	failed, ok := page.Data.Facets["failed"].(map[string]any)
	require.True(t, ok, "facets carries the failed block")
	require.EqualValues(t, 2, failed["files"], "two books failed a files-group stage (one failed two stages: counted once)")
	require.EqualValues(t, 1, failed["apply"], "the id the panel does not hold is not counted")
	require.EqualValues(t, 0, failed["search"])

	files, _, _ := servePage(t, h, "chip=failed_files&limit=500")
	require.Equal(t, 2, files.Data.TotalCount)
	got := []string{}
	for _, r := range files.Data.Results {
		got = append(got, r.Book.ID)
	}
	require.ElementsMatch(t, []string{goldenBookID(1), goldenBookID(2)}, got)

	// A changed failure set is a different list, never the cached one.
	h.SetOutcomes(fakeFailedReader{failed: map[outcomes.Stage]map[string]outcomes.Reason{
		outcomes.StageCoverEmbed: {goldenBookID(5): outcomes.ReasonEmbedError},
	}})
	again, _, _ := servePage(t, h, "chip=failed_files&limit=500")
	require.Equal(t, 1, again.Data.TotalCount)
}

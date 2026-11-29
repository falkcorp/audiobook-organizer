// file: internal/server/handlers/metadata/outcome_record_test.go
// version: 1.0.0
// guid: 4b8e2d60-7f13-4c95-a0d8-3e6a1c9f5b27
// last-edited: 2026-11-29

package metadatahandler

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
)

type stubReader struct {
	recent   []outcomes.Entry
	archived []outcomes.Entry
	sums     map[outcomes.Stage]outcomes.ArchiveSummary
}

func (s stubReader) Failures(_ string, st outcomes.Stage, _ int) ([]outcomes.Entry, error) {
	var out []outcomes.Entry
	for _, e := range s.recent {
		if st == "" || e.Stage == st {
			out = append(out, e)
		}
	}
	return out, nil
}
func (s stubReader) ArchiveSummaries(string) (map[outcomes.Stage]outcomes.ArchiveSummary, error) {
	return s.sums, nil
}
func (s stubReader) Archived(string, outcomes.Stage) ([]outcomes.Entry, error) {
	return s.archived, nil
}
func (s stubReader) Last(string) (map[outcomes.Stage]outcomes.Entry, error) {
	return map[outcomes.Stage]outcomes.Entry{outcomes.StageTagWrite: s.recent[0]}, nil
}
func (s stubReader) FailedBooks(outcomes.Stage) (map[string]outcomes.Reason, error) { return nil, nil }

func getOutcomes(t *testing.T, h *Handler, query string, perms ...auth.Permission) (int, map[string]any) {
	t.Helper()
	w := httptest.NewRecorder()
	c, _ := gin.CreateTestContext(w)
	c.Params = gin.Params{{Key: "id", Value: "b1"}}
	c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/audiobooks/b1/outcomes?"+query, nil)
	c.Request = c.Request.WithContext(auth.WithPermissions(c.Request.Context(), perms))
	h.GetBookOutcomes(c)
	var body map[string]any
	_ = json.Unmarshal(w.Body.Bytes(), &body)
	return w.Code, body
}

func TestGetBookOutcomes(t *testing.T) {
	gin.SetMode(gin.TestMode)
	now := time.Now()
	r := stubReader{
		recent:   []outcomes.Entry{{BookID: "b1", Stage: outcomes.StageTagWrite, Result: outcomes.ResultFailed, Reason: outcomes.ReasonWriteError, At: now, Detail: "disk full"}},
		archived: []outcomes.Entry{{BookID: "b1", Stage: outcomes.StageTagWrite, Result: outcomes.ResultFailed, Reason: outcomes.ReasonWriteError, At: now.Add(-90 * 24 * time.Hour)}},
		sums:     map[outcomes.Stage]outcomes.ArchiveSummary{outcomes.StageTagWrite: {Count: 41}},
	}
	h := &Handler{}

	code, _ := getOutcomes(t, h, "")
	assert.Equal(t, http.StatusServiceUnavailable, code, "no ledger is unavailable, not an empty history")

	h.SetOutcomeReader(r)
	code, body := getOutcomes(t, h, "")
	require.Equal(t, http.StatusOK, code)
	data := body["data"].(map[string]any)
	assert.Len(t, data["recent_failures"], 1)
	assert.Equal(t, float64(41), data["archive"].(map[string]any)["tag_write"].(map[string]any)["count"])
	assert.NotContains(t, data, "archived", "the default load never decodes an archive")

	code, body = getOutcomes(t, h, "archived=tag_write")
	require.Equal(t, http.StatusOK, code)
	assert.Len(t, body["data"].(map[string]any)["archived"], 1)

	// A guest key (library.view only) sees stage, result, reason and time, never
	// the failure text, op id or file id; settings.manage sees them.
	_, guest := getOutcomes(t, h, "archived=tag_write", auth.PermLibraryView)
	row := guest["data"].(map[string]any)["archived"].([]any)[0].(map[string]any)
	assert.NotContains(t, row, "detail")
	assert.Contains(t, row, "reason")
	_, guest = getOutcomes(t, h, "", auth.PermLibraryView)
	g := guest["data"].(map[string]any)
	assert.NotContains(t, g["recent_failures"].([]any)[0], "detail")
	assert.NotContains(t, g["latest"].(map[string]any)["tag_write"], "detail")
	_, admin := getOutcomes(t, h, "", auth.PermSettingsManage)
	assert.Equal(t, "disk full", admin["data"].(map[string]any)["recent_failures"].([]any)[0].(map[string]any)["detail"])

	code, _ = getOutcomes(t, h, "archived=bogus")
	assert.Equal(t, http.StatusBadRequest, code)
	code, _ = getOutcomes(t, h, "stage=bogus")
	assert.Equal(t, http.StatusBadRequest, code)
}

type recordingRecorder struct{ got []outcomes.Entry }

func (r *recordingRecorder) Record(_ context.Context, e outcomes.Entry) error {
	r.got = append(r.got, e)
	return nil
}

func TestCandidateApplyReason(t *testing.T) {
	assert.Equal(t, outcomes.ReasonOwnerRejected, candidateApplyReason(&errOwnerRejected{}))
	assert.Equal(t, outcomes.ReasonOwnerRejected, candidateApplyReason(metafetch.ErrOwnerRejectedNotApplied))
	assert.Equal(t, outcomes.ReasonGateRefused, candidateApplyReason(&errASINConflict{}))
	assert.Equal(t, outcomes.ReasonRenameBlocks, candidateApplyReason(&errRenameWouldFail{errors.New("x")}))
	assert.Equal(t, outcomes.ReasonApplyError, candidateApplyReason(errors.New("db down")))
}

func TestRecordCandidateApply(t *testing.T) {
	rec := &recordingRecorder{}
	h := &Handler{outcomes: rec}
	h.recordCandidateApply(context.Background(), "b1", nil)
	h.recordCandidateApply(context.Background(), "b1", errors.New("db down"))
	require.Len(t, rec.got, 2)
	assert.Equal(t, outcomes.ResultOK, rec.got[0].Result)
	assert.Equal(t, outcomes.ResultFailed, rec.got[1].Result)
	assert.Equal(t, outcomes.ReasonApplyError, rec.got[1].Reason)
	(&Handler{}).recordCandidateApply(context.Background(), "b1", nil) // nil recorder: no panic
}

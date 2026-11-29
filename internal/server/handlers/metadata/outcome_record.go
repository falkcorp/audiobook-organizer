// file: internal/server/handlers/metadata/outcome_record.go
// version: 1.0.1
// guid: 8e2b4c71-0a5d-4f93-b6e8-1d7c3a9f5e20
// last-edited: 2026-11-29

package metadatahandler

import (
	"context"
	"errors"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
)

// SetOutcomes installs the per-book outcome ledger the single-book apply
// records its verdict to. A nil recorder records nothing.
func (h *Handler) SetOutcomes(r outcomes.Recorder) { h.outcomes = r }

// candidateApplyReason maps a single-book apply refusal or failure onto the
// closed candidate_apply reason set (it is a metric label, so never free text).
func candidateApplyReason(err error) outcomes.Reason {
	var asin *errASINConflict
	var rejected *errOwnerRejected
	var rename *errRenameWouldFail
	switch {
	case errors.As(err, &rejected), errors.Is(err, metafetch.ErrOwnerRejectedNotApplied):
		return outcomes.ReasonOwnerRejected
	case errors.As(err, &asin):
		return outcomes.ReasonGateRefused
	case errors.As(err, &rename):
		return outcomes.ReasonRenameBlocks
	default:
		return outcomes.ReasonApplyError
	}
}

var outcomeRecordLog = logger.New("metadata.outcomes")

// recordCandidateApply writes one candidate_apply entry for a single-book apply.
func (h *Handler) recordCandidateApply(ctx context.Context, id string, err error) {
	if h.outcomes == nil {
		return
	}
	e := outcomes.Entry{BookID: id, Stage: outcomes.StageCandidateApply, Result: outcomes.ResultOK}
	if err != nil {
		e.Result = outcomes.ResultFailed
		e.Reason = candidateApplyReason(err)
		e.Detail = err.Error()
	}
	if rerr := h.outcomes.Record(ctx, e); rerr != nil {
		outcomeRecordLog.Warn("outcome ledger: record failed for book %s stage %s: %s",
			logger.SanitizeLogValue(id), logger.SanitizeLogValue(string(outcomes.StageCandidateApply)), logger.SanitizeLogValue(rerr.Error()))
	}
}

// SetOutcomeReader installs the ledger reader behind GET /audiobooks/:id/outcomes.
// Without one the endpoint answers 503 (the history is unavailable, not empty).
func (h *Handler) SetOutcomeReader(r outcomes.Reader) { h.outcomeReader = r }

// bookOutcomeRow is one ledger entry as the book page shows it.
type bookOutcomeRow struct {
	Stage  outcomes.Stage  `json:"stage"`
	Result outcomes.Result `json:"result"`
	Reason outcomes.Reason `json:"reason,omitempty"`
	At     time.Time       `json:"at"`
	OpID   string          `json:"op_id,omitempty"`
	Detail string          `json:"detail,omitempty"`
	FileID string          `json:"file_id,omitempty"`
}

// outcomeRowOf builds the served row. Detail (the scrubbed error text, a file's
// base name) is included only when withDetail is set: a guest key holds
// library.view and must see the stage, result, reason and time, nothing more.
// Op ids and file ids are likewise admin context, so they go with it.
func outcomeRowOf(e outcomes.Entry, withDetail bool) bookOutcomeRow {
	r := bookOutcomeRow{Stage: e.Stage, Result: e.Result, Reason: e.Reason, At: e.At}
	if withDetail {
		r.OpID, r.Detail, r.FileID = e.OpID, e.Detail, e.FileID
	}
	return r
}

// canSeeOutcomeDetail is the permission that gates the system and operation
// logs (settings.manage); the failure text is the same class of data.
func canSeeOutcomeDetail(c *gin.Context) bool {
	return auth.Can(c.Request.Context(), auth.PermSettingsManage)
}

// maxArchivedRows bounds one "show older" response; the archive holds every
// folded entry, and the summary (count, first and last seen, count by reason)
// is always in the response regardless.
const maxArchivedRows = 500

// handleGetBookOutcomes handles GET /api/v1/audiobooks/:id/outcomes.
//
// It returns, per stage, the latest outcome (ok or failed), the recent failure
// rows (the ledger's individual rows, newest first) and the archive summary of
// older folded entries. The folded entries themselves come only with
// ?archived=<stage>, so the book page's default load never decodes an archive.
// ?stage=<stage> narrows the recent rows to one stage (the page's deep link).
func (h *Handler) handleGetBookOutcomes(c *gin.Context) {
	id := c.Param("id")
	if h.outcomeReader == nil {
		httputil.RespondWithServiceUnavailable(c, "the outcome ledger is not available")
		return
	}
	withDetail := canSeeOutcomeDetail(c)
	if arch := c.Query("archived"); arch != "" {
		st := outcomes.Stage(arch)
		if !st.Valid() {
			httputil.RespondWithBadRequest(c, "archived must be a known stage")
			return
		}
		all, err := h.outcomeReader.Archived(id, st)
		if err != nil {
			httputil.InternalError(c, "failed to read the archived outcomes", err)
			return
		}
		total := len(all)
		if len(all) > maxArchivedRows {
			all = all[:maxArchivedRows]
		}
		rows := make([]bookOutcomeRow, 0, len(all))
		for _, e := range all {
			rows = append(rows, outcomeRowOf(e, withDetail))
		}
		httputil.RespondWithOK(c, gin.H{"stage": st, "archived": rows, "archived_total": total, "truncated": total > len(rows)})
		return
	}
	var only outcomes.Stage
	if s := c.Query("stage"); s != "" {
		only = outcomes.Stage(s)
		if !only.Valid() {
			httputil.RespondWithBadRequest(c, "stage must be a known stage")
			return
		}
	}
	recent, err := h.outcomeReader.Failures(id, only, 0)
	if err != nil {
		httputil.InternalError(c, "failed to read the outcome history", err)
		return
	}
	last, err := h.outcomeReader.Last(id)
	if err != nil {
		httputil.InternalError(c, "failed to read the latest outcomes", err)
		return
	}
	sums, err := h.outcomeReader.ArchiveSummaries(id)
	if err != nil {
		httputil.InternalError(c, "failed to read the outcome archive", err)
		return
	}
	rows := make([]bookOutcomeRow, 0, len(recent))
	for _, e := range recent {
		rows = append(rows, outcomeRowOf(e, withDetail))
	}
	latest := map[outcomes.Stage]bookOutcomeRow{}
	for st, e := range last {
		latest[st] = outcomeRowOf(e, withDetail)
	}
	httputil.RespondWithOK(c, gin.H{"latest": latest, "recent_failures": rows, "archive": sums})
}

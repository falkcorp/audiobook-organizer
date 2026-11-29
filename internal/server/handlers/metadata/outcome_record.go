// file: internal/server/handlers/metadata/outcome_record.go
// version: 1.0.0
// guid: 8e2b4c71-0a5d-4f93-b6e8-1d7c3a9f5e20
// last-edited: 2026-11-29

package metadatahandler

import (
	"context"
	"errors"
	"log/slog"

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
		slog.Warn("outcome ledger: record failed", "book_id", logger.SanitizeLogValue(id),
			"stage", string(outcomes.StageCandidateApply), "err", logger.SanitizeLogValue(rerr.Error()))
	}
}

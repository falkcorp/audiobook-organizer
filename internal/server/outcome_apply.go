// file: internal/server/outcome_apply.go
// version: 1.0.2
// guid: 3d7f0a52-9c14-4e68-a1b7-5e2c8d9f4b36
// last-edited: 2026-11-29

package server

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
)

// applyOutcomeEntry maps one batch-apply verdict onto a candidate_apply ledger
// entry. ok is false for verdicts that are not an apply attempt at all: a book
// with no cached candidates is a search matter, one already applied or missing
// is nothing to record. A gate refusal keeps its gate code in Detail so the
// History view says which leg refused; the reason stays the closed
// gate_refused code because it is also a metric label.
func applyOutcomeEntry(id string, out applyOutcome) (outcomes.Entry, bool) {
	e := outcomes.Entry{BookID: id, Stage: outcomes.StageCandidateApply}
	if out.Applied {
		e.Result = outcomes.ResultOK
		return e, true
	}
	e.Result = outcomes.ResultFailed
	switch out.Reason {
	case applySkipGateBlocked:
		e.Reason = outcomes.ReasonGateRefused
		if out.Gate != nil {
			e.Detail = out.Gate.Reason
		}
	case applySkipApplyFailed, applySkipDecodeFailed, applySkipAuthorsUnreadable:
		e.Reason = outcomes.ReasonApplyError
		e.Detail = out.Reason
		if out.Err != nil {
			e.Detail += ": " + out.Err.Error()
		}
	case applySkipStaleCandidate:
		e.Reason = outcomes.ReasonCandidateStale
	case applySkipMarkedNoMatch:
		e.Reason = outcomes.ReasonOwnerRejected
	case applySkipBookRetired:
		e.Reason = outcomes.ReasonBookRetired
	case applySkipFileWorkWouldFail:
		e.Reason = outcomes.ReasonRenameBlocks
		if out.Err != nil {
			e.Detail = out.Err.Error()
		}
	default:
		return outcomes.Entry{}, false
	}
	return e, true
}

// recordApplyOutcome writes the verdict to the ledger; a nil recorder drops it.
func recordApplyOutcome(ctx context.Context, rec outcomes.Recorder, id string, out applyOutcome) {
	if rec == nil {
		return
	}
	if e, ok := applyOutcomeEntry(id, out); ok {
		e.OpID = outcomes.OpIDFrom(ctx)
		if err := rec.Record(ctx, e); err != nil {
			logOutcomeFailure(id, err)
		}
	}
}

var outcomeApplyLog = logger.New("server.outcome-apply")

func logOutcomeFailure(id string, err error) {
	outcomeApplyLog.Warn("outcome ledger: record failed for book %s stage %s: %s",
		logger.SanitizeLogValue(id), logger.SanitizeLogValue(string(outcomes.StageCandidateApply)), logger.SanitizeLogValue(err.Error()))
}

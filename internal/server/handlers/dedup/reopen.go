// file: internal/server/handlers/dedup/reopen.go
// version: 1.0.0
// guid: 6c1e9a47-2f3b-4d58-8e07-b4a5d91c3f62
// last-edited: 2026-12-07

package deduphandler

import (
	"errors"

	"github.com/gin-gonic/gin"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/applycap"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
)

// ReopenDedupCandidates handles POST /api/v1/dedup/candidates/reopen.
//
// Body: {"candidate_ids": [1, 2, ...]}
//
// Sets each listed DISMISSED candidate back to pending, whoever dismissed it.
// bulk-reject/revert undoes only a dismissal a bulk dismiss made (it needs that
// dismiss's undo record); a pair dismissed one at a time or by a maintenance
// op (the 2026-07-18 exact triage purge) had no way back to the review queue.
// Owner decision 2026-12-07: re-open the July dismissals whose two books share
// an ISBN or ASIN, which the old triage classifier had called title leaks.
//
// The write is guarded (dismissed -> pending only; a pinned manual candidate
// is refused by ReclassifyCandidate). A not_dup label the dismissal left is
// removed, because the verdict it records is the one being withdrawn and a
// pending pair carrying it would feed the label set a decision nobody holds
// any more; each removed label is returned in the response so the caller can
// keep it. Any other label (true_dup, unsure) is kept.
func (h *Handler) ReopenDedupCandidates(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}
	var body struct {
		CandidateIDs []int64 `json:"candidate_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body: "+err.Error())
		return
	}
	if len(body.CandidateIDs) == 0 {
		httputil.RespondWithBadRequest(c, "candidate_ids is required")
		return
	}
	if ex := applycap.Refuse("dedup/reopen", len(body.CandidateIDs), config.AppConfig.BulkApplyMaxItems); ex != nil {
		httputil.RespondWithApplyCapExceeded(c, ex)
		return
	}
	type failure struct {
		CandidateID int64  `json:"candidate_id"`
		Reason      string `json:"reason"`
	}
	type clearedLabel struct {
		CandidateID int64  `json:"candidate_id"`
		Label       string `json:"label"`
		LabelSource string `json:"label_source"`
		LabelReason string `json:"label_reason"`
		DecidedAt   string `json:"decided_at,omitempty"`
	}
	var failures []failure
	var cleared []clearedLabel
	reopened := []int64{}
	for _, id := range body.CandidateIDs {
		if err := es.ReclassifyCandidate(id, "dismissed", "pending"); err != nil {
			reason := err.Error()
			switch {
			case errors.Is(err, database.ErrManualCandidateProtected):
				reason = "pinned manual candidate; left alone"
			case errors.Is(err, database.ErrCandidateStatusChanged):
				reason = "not dismissed (or no longer exists): " + err.Error()
			}
			failures = append(failures, failure{CandidateID: id, Reason: reason})
			continue
		}
		reopened = append(reopened, id)
		ex, err := es.GetLabeledExample(id)
		if err != nil || ex == nil || ex.Label != labelNotDup {
			continue
		}
		if err := es.DeleteLabeledExample(id); err != nil {
			failures = append(failures, failure{CandidateID: id,
				Reason: "re-opened, but its not_dup label was not removed: " + err.Error()})
			continue
		}
		cleared = append(cleared, clearedLabel{CandidateID: id, Label: ex.Label,
			LabelSource: ex.LabelSource, LabelReason: ex.LabelReason, DecidedAt: ex.DecidedAt})
	}
	if len(reopened) > 0 {
		h.markDuplicatesFlaggedDirty("reopen_candidates")
	}
	bulkRejectLog.Info("dedup reopen: reopened=%d labels_cleared=%d failed=%d", len(reopened), len(cleared), len(failures))
	httputil.RespondWithOK(c, gin.H{
		"attempted":      len(body.CandidateIDs),
		"reopened":       len(reopened),
		"failed":         len(failures),
		"failures":       failures,
		"reopened_ids":   reopened,
		"cleared_labels": cleared,
	})
}

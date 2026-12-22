// file: internal/server/handlers/metadata_cache_actionable.go
// guid: 227ee504-6193-4f70-9704-20546cfe92b7

package handlers

import (
	"context"
	"errors"
	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
)

// reviewPresetActionable (preset=actionable) is the one definition of "a match
// that needs a decision": the unified review queue's Metadata section lists it
// and GET /review/summary counts it, so the badge can never disagree with the
// cards behind it.
const reviewPresetActionable = "actionable"

// reviewChipApplyStuck lists the books whose latest candidate apply broke while
// it ran. It is narrower than failed_apply, which also holds every refusal by
// the apply gate and every candidate that went stale: those are answers, not
// failures, and there can be thousands of them.
const reviewChipApplyStuck = "apply_stuck"

// stuckApplyReasons are the candidate_apply reasons that mean the job itself
// failed. A gate refusal, a stale candidate, an owner rejection and a retired
// book are left out: nothing about them is fixed by looking at the failure.
var stuckApplyReasons = map[outcomes.Reason]struct{}{
	outcomes.ReasonApplyError:   {},
	outcomes.ReasonRenameBlocks: {},
	outcomes.ReasonOther:        {},
}

// setActionable switches on the filters the preset stands for. The caller's own
// narrowing (title, source, minimum score, sort) still applies on top.
func (q *ReviewQuery) setActionable() {
	q.Actionable = true
	q.HideApplied, q.HideRejected, q.HideSkipped, q.HideNoMatch = true, true, true, true
	q.HideRuntime, q.HideMultiBook = true, true
	if q.Sort == reviewSortDefault {
		q.Sort = reviewSortConfidence
	}
}

// actionableRow reports whether r still needs a decision: a pending match the
// owner has not rejected and whose last apply did not break (that book is in
// the needs-attention section instead, so it is counted once).
func (q *ReviewQuery) actionableRow(r *reviewableRow) bool {
	if r.status != reviewStatusMatched {
		return false
	}
	id := r.row.sum.BookID
	if _, ok := q.stuck[id]; ok {
		return false
	}
	return !q.rejected[id].HasCandidate(r.row.cand)
}

// prepareReviewQuery fills the parts of q that live outside the snapshot (the
// outcome ledger, the owner's rejections) and folds them into the evaluation
// key, since neither moves a cache generation.
func (h *MetadataCacheHandler) prepareReviewQuery(q *ReviewQuery) error {
	switch {
	case q.Chip == reviewChipApplyStuck:
		ids := h.stuckApplyIDs()
		q.failed = idSet(ids)
		q.normalized += "|failed=" + failedKey(ids)
	case failedChipGroup(q.Chip) != "":
		ids := h.failedIDs(failedChipGroup(q.Chip))
		q.failed = idSet(ids)
		q.normalized += "|failed=" + failedKey(ids)
	case q.Actionable:
		rejected, digest, err := metafetch.LoadAllRejectedCandidatesDigest(h.store)
		if err != nil {
			return err
		}
		ids := h.stuckApplyIDs()
		q.rejected, q.stuck = rejected, idSet(ids)
		q.normalized += "|rejected=" + digest + "|stuck=" + failedKey(ids)
	}
	return nil
}

func idSet(ids []string) map[string]struct{} {
	out := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		out[id] = struct{}{}
	}
	return out
}

// stuckApplyIDs is the sorted ids behind the apply_stuck chip. Like failedIDs, a
// read error is a logged empty set.
func (h *MetadataCacheHandler) stuckApplyIDs() []string {
	if h.outcomes == nil {
		return nil
	}
	m, err := h.outcomes.FailedBooks(outcomes.StageCandidateApply)
	if err != nil {
		metadataCacheLog.Warn("review: stuck-apply read: %v", err)
		return nil
	}
	ids := []string{}
	for id, reason := range m {
		if _, ok := stuckApplyReasons[reason]; ok {
			ids = append(ids, id)
		}
	}
	slices.Sort(ids)
	return ids
}

// ErrReviewNotReady means the review snapshot is still being built (or its last
// build failed and is backing off), so there is no count to give yet.
var ErrReviewNotReady = errors.New("the review list is still loading")

// CountActionable is how many matches preset=actionable lists. It never waits
// on a cold snapshot build: ErrReviewNotReady then.
func (h *MetadataCacheHandler) CountActionable(ctx context.Context) (int, error) {
	return h.countReview(ctx, map[string]string{"preset": reviewPresetActionable})
}

// CountStuckApplies is how many books chip=apply_stuck lists.
func (h *MetadataCacheHandler) CountStuckApplies(ctx context.Context) (int, error) {
	return h.countReview(ctx, map[string]string{"chip": reviewChipApplyStuck})
}

func (h *MetadataCacheHandler) countReview(ctx context.Context, params map[string]string) (int, error) {
	// The unified queue is the owner's (SummaryHandler answers no one else).
	ctx = audience.WithResolver(ctx, func() audience.Audience { return audience.Everything })
	q, err := parseReviewQuery(func(k string) string { return params[k] })
	if err != nil {
		return 0, err
	}
	if err := h.prepareReviewQuery(q); err != nil {
		return 0, err
	}
	l, err := h.reviewQueryListWith(ctx, q, h.reviewSnapshotNoWait)
	if _, backoff := errors.AsType[*reviewBuildBackoffError](err); backoff || errors.Is(err, errReviewSnapshotBuilding) {
		return 0, ErrReviewNotReady
	}
	if err != nil {
		return 0, err
	}
	return len(l.refs), nil
}

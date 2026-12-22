// file: internal/server/handlers/dedup/merge_job.go
// guid: 3c7e9a51-0b2d-4f86-9e14-a65d2f8c07b3

package deduphandler

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/applycap"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

// MergeJobKind is the task kind every review-queue merge runs under once a
// starter is wired (SetMergeJobStarter): the single-pair Merge, Merge selected,
// Merge everything matching this filter, and a cluster's Merge.
//
// The owner, 2026-12-20: "There's no operation when I try and dedup merge which
// means I get no feedback, and it should invalidate the cache and rescan those
// so that we can prove they're gone." Before this the merges ran inside the
// HTTP request, so a merge left no run in Activity, the bell said nothing, and
// what it did was only in the server log. As a run it shows in Activity with
// its counts, its end is announced, and its last step re-reads every book it
// merged away to prove each is gone (MergeJobVerify).
const MergeJobKind = "books.dedup.candidate-merge"

// Merge job scopes: which request the run is doing.
const (
	MergeScopeCandidates = "candidates" // one or more pairs by id, each as the single Merge does it
	MergeScopeBulk       = "bulk"       // a confirmed filter's pairs, with the bulk guards
	MergeScopeCluster    = "cluster"    // a cluster's books folded into one
)

// MergeJobParams are the kind's params. The HTTP routes check the request and
// resolve a bulk filter to its candidate ids before they start the run, so a
// refused request fails the call instead of queueing a run that can only fail.
type MergeJobParams struct {
	Scope         string   `json:"scope"`
	CandidateIDs  []int64  `json:"candidate_ids,omitempty"`
	KeepID        string   `json:"keep_id,omitempty"`
	KeepSide      string   `json:"keep_side,omitempty"`
	BookIDs       []string `json:"book_ids,omitempty"`
	PrimaryBookID string   `json:"primary_book_id,omitempty"`
}

// MergeJobFailure is one pair (or the cluster) that was not merged, and why.
type MergeJobFailure struct {
	CandidateID int64  `json:"candidate_id,omitempty"`
	Reason      string `json:"reason"`
}

// MergeJobMerge is one merge that landed: the pair (0 for a cluster) and which
// book kept the group's flag and the losers' user state.
type MergeJobMerge struct {
	CandidateID int64 `json:"candidate_id,omitempty"`
	merge.FlagOutcome
}

// MergeJobVerify is the run's proof step: every book the run merged away is
// read back, and every pending pair that still names one is counted (and
// closed, since it can no longer be acted on).
type MergeJobVerify struct {
	// Checked is how many merged-away books were read back.
	Checked int `json:"checked"`
	// Gone is how many of those are deleted or in the trash.
	Gone int `json:"gone"`
	// StillLive names merged-away books that still read as live books.
	StillLive []string `json:"still_live,omitempty"`
	// StalePairsClosed is pending pairs that still named a merged-away book,
	// now marked merged.
	StalePairsClosed int `json:"stale_pairs_closed"`
	// Error is set when the check itself could not run to the end.
	Error string `json:"error,omitempty"`
}

// MergeJobResult is the run's Result, and the source of its toast.
type MergeJobResult struct {
	RestoreOffer *taskkit.Offer `json:"restore_offer,omitempty"`
	RestorePoint string         `json:"restore_point,omitempty"`
	Scope        string         `json:"scope"`
	Requested    int            `json:"requested"`
	Merged       int            `json:"merged"`
	// AlreadyMerged is pairs whose book a previous merge had already folded away.
	AlreadyMerged int `json:"already_merged"`
	// Refused is pairs the merge or a review-queue guard turned down.
	Refused int `json:"refused"`
	// Failed is pairs whose merge errored.
	Failed            int               `json:"failed"`
	Failures          []MergeJobFailure `json:"failures,omitempty"`
	Merges            []MergeJobMerge   `json:"merges,omitempty"`
	MergedAwayBookIDs []string          `json:"merged_away_book_ids,omitempty"`
	// CandidatesUpdated is a cluster merge's pairs marked merged.
	CandidatesUpdated int            `json:"candidates_updated,omitempty"`
	CachesCleared     bool           `json:"caches_cleared"`
	Verify            MergeJobVerify `json:"verify"`
}

// MergeJobStarter starts one MergeJobKind run as the request's caller and
// returns its run id.
type MergeJobStarter func(ctx context.Context, params json.RawMessage) (string, error)

// SetMergeJobStarter routes the merge endpoints through a MergeJobKind run.
// nil keeps them in the request (tests, and a server without the task client).
func (h *Handler) SetMergeJobStarter(f MergeJobStarter) { h.startMergeJob = f }

// SetAfterMerge is called once a merge run has merged anything, with the books
// it merged away: the server drops its list, facet, author, series and dedup
// caches there, so the merged-away books leave every page at once.
func (h *Handler) SetAfterMerge(f func(mergedAway []string)) { h.afterMerge = f }

// SetMergeBookLocks sets how a merge locks the books it may write: the
// server takes each book's core ref (inside a merge run) and its scan lock
// (internal/scanlock), for the books and their version groups, so a merge
// runs beside the library scan and waits only on the books the scan holds.
func (h *Handler) SetMergeBookLocks(f func(ctx context.Context, ids []string) (func(), error)) {
	h.lockBooks = f
}

// lockForMerge takes the merge's book locks; nil hook, nothing to lock.
func (h *Handler) lockForMerge(ctx context.Context, ids ...string) (func(), error) {
	if h.lockBooks == nil {
		return func() {}, nil
	}
	return h.lockBooks(ctx, ids)
}

// startMergeRun answers a merge request with 202 and the run id, the shape
// POST /audiobooks/combine answers with. ok is false when no starter is wired
// and the caller should merge in the request instead.
func (h *Handler) startMergeRun(c *gin.Context, p MergeJobParams) (ok bool) {
	if h.startMergeJob == nil {
		return false
	}
	raw, err := json.Marshal(p)
	if err != nil {
		httputil.InternalError(c, "failed to encode the merge job", err)
		return true
	}
	id, err := h.startMergeJob(c.Request.Context(), raw)
	if err != nil {
		httputil.InternalError(c, "failed to start the merge job", err)
		return true
	}
	httputil.RespondWithSuccess(c, 202, gin.H{
		"operation_id": id,
		"id":           id,
		"type":         MergeJobKind,
		"status":       "queued",
		"scope":        p.Scope,
	})
	return true
}

// candidateMergeOutcome is what merging one candidate came to.
type candidateMergeOutcome struct {
	// status: "merged", "already_merged", "refused" or "failed".
	status string
	result *merge.Result
	err    error
}

// mergeOneCandidate is the single Merge: the journaled merge, the stale-pair
// sweep, the status write, the event and the gold label. keepID must already
// be checked against the pair. A non-book candidate (or a server without the
// merge service) is only marked merged, as it always was.
func (h *Handler) mergeOneCandidate(ctx context.Context, candidate *database.DedupCandidate, keepID string) candidateMergeOutcome {
	es := h.embeddingStore
	id := candidate.ID
	// Snapshot the feature example BEFORE the merge: MergeBooks absorbs/deletes one
	// side, after which the snapshot can no longer load that book. Best-effort.
	labelExample := h.snapshotCandidateExample(candidate)

	var mergeResult *merge.Result
	if candidate.EntityType == "book" && h.mergeService != nil {
		// Refuse rather than merge irreversibly. Merging through
		// MergeService.MergeBooks writes no journal entry, so there would be
		// nothing for UnmergeAuto to revert to.
		if h.dedupEngine == nil {
			return candidateMergeOutcome{status: "failed",
				err: errors.New("dedup engine not available; refusing to merge because the undo journal cannot be written")}
		}
		// No keep id (Merge selected, or a client that sent none): keep the
		// book the card recommends (keep_choice.go), not merge.ElectPrimary's
		// pick, so chapters count and the merge does what the card said.
		if keepID == "" {
			k, refusal, kerr := h.keepForMerge(ctx, *candidate, "")
			switch {
			case kerr != nil:
				return candidateMergeOutcome{status: "failed", err: fmt.Errorf("could not decide which book to keep: %w", kerr)}
			case refusal != "":
				return candidateMergeOutcome{status: "refused", err: errors.New(refusal)}
			}
			keepID = k
		}
		release, lockErr := h.lockForMerge(ctx, candidate.EntityAID, candidate.EntityBID)
		if lockErr != nil {
			return candidateMergeOutcome{status: "failed", err: fmt.Errorf("could not lock the pair's books: %w", lockErr)}
		}
		res, journalKey, mergeErr := h.dedupEngine.MergeJournaled(
			id, candidate.EntityAID, candidate.EntityBID, keepID, "dedup:merge-survivor:manual")
		release()
		if mergeErr != nil {
			// MAYDEPLOY-B2: one of the books no longer exists (a previous merge
			// already absorbed it): the candidate is stale. Typed match only, so a
			// store I/O error that mentions "not found" is not read as one.
			if _, ok := errors.AsType[*merge.BookNotFoundError](mergeErr); ok {
				if statusErr := es.UpdateCandidateStatus(id, "merged"); statusErr != nil {
					logger.WarnCtx(ctx, "dedup merge already-merged: failed to update candidate status", "candidate_id", id, "err", statusErr)
				}
				h.publishDedupMerged(ctx, topics.DedupMergedV1{
					EntityAID:     candidate.EntityAID,
					EntityBID:     candidate.EntityBID,
					EntityType:    candidate.EntityType,
					CandidateID:   id,
					AlreadyMerged: true,
				})
				logger.InfoCtx(ctx, "dedup merge skipped: source book already merged away",
					"candidate_id", id,
					"entity_a", candidate.EntityAID,
					"entity_b", candidate.EntityBID,
					"err", logger.SanitizeLogValue(fmt.Sprint(mergeErr)),
				)
				return candidateMergeOutcome{status: "already_merged", err: mergeErr}
			}
			// A typed refusal of the caller's choice (file-less keep_id, a
			// soft-deleted participant, a book awaiting its deep scan). The
			// candidate stays pending.
			if merge.IsRefusal(mergeErr) {
				logger.WarnCtx(ctx, "dedup merge refused", "candidate_id", id, "err", logger.SanitizeLogValue(fmt.Sprint(mergeErr)))
				return candidateMergeOutcome{status: "refused", err: mergeErr}
			}
			return candidateMergeOutcome{status: "failed", err: mergeErr}
		}
		logger.InfoCtx(ctx, "dedup merge journaled", "candidate_id", id, "journal", journalKey, "winner", res.PrimaryID)
		mergeResult = res

		// MAYDEPLOY-B3: any other pending pair that names a merged-away book is
		// now stale; mark it merged so the lane drops it.
		if res != nil {
			h.dedupEngine.CleanupCandidatesAfterMerge(mergedAwayOf(res.PrimaryID, candidate.EntityAID, candidate.EntityBID))
		}
	}

	if err := es.UpdateCandidateStatus(id, "merged"); err != nil {
		return candidateMergeOutcome{status: "failed", result: mergeResult,
			err: fmt.Errorf("the books were merged but the pair's status could not be written: %w", err)}
	}

	h.publishDedupMerged(ctx, topics.DedupMergedV1{
		EntityAID:   candidate.EntityAID,
		EntityBID:   candidate.EntityBID,
		EntityType:  candidate.EntityType,
		CandidateID: id,
	})

	// Capture the user's merge as a gold true_dup label (best-effort).
	h.recordHumanLabel(labelExample, labelTrueDup, labelReasonUserMerge)
	return candidateMergeOutcome{status: "merged", result: mergeResult}
}

// mergedAwayOf is a pair's or cluster's books other than the survivor.
func mergedAwayOf(primaryID string, ids ...string) []string {
	var out []string
	for _, id := range ids {
		if id != "" && id != primaryID && !slices.Contains(out, id) {
			out = append(out, id)
		}
	}
	return out
}

// bulkMergeOutcome is a filter-scoped merge's tally.
type bulkMergeOutcome struct {
	merged     int
	refused    int
	failed     int
	failures   []MergeJobFailure
	merges     []MergeJobMerge
	mergedAway []string
}

// bulkMergeCandidates merges a resolved filter's pairs with the bulk guards:
// same-path and manual pairs are review-queue-only, directly and through a chain
// of other links (linkGuard), and each pair is re-read before its merge.
// progress (may be nil) hears each pair.
func (h *Handler) bulkMergeCandidates(ctx context.Context, candidates []database.DedupCandidate, keepSide string, progress func(done int, msg string)) (bulkMergeOutcome, error) {
	es := h.embeddingStore
	var out bulkMergeOutcome
	guard, gerr := newLinkGuard(es, h.store)
	if gerr != nil {
		return out, fmt.Errorf("failed to load the review-queue-only guard for bulk link: %w", gerr)
	}
	linked := newLinkComponents()
	refuse := func(id int64, why string) {
		out.refused++
		out.failures = append(out.failures, MergeJobFailure{CandidateID: id, Reason: why})
	}
	for i, cand := range candidates {
		if progress != nil {
			progress(i, fmt.Sprintf("Merging pair %d of %d", i+1, len(candidates)))
		}
		if why, refused := guard.pairRefusal(cand); refused {
			refuse(cand.ID, why)
			continue
		}
		if why, refused := guard.setRefusal(linked.joined(cand.EntityAID, cand.EntityBID)); refused {
			refuse(cand.ID, why)
			continue
		}
		// The list is a snapshot; a human may have pinned or decided this pair
		// since. Re-read it right before the merge.
		if why, refused := guard.recheck(cand); refused {
			refuse(cand.ID, why)
			continue
		}
		// No keep_side: each pair keeps the book its card recommends
		// (keep_choice.go). A pair held for a manual pick is refused, left
		// pending, and listed with the card's reason.
		keepID, refusal, kerr := h.keepForMerge(ctx, cand, keepSide)
		if kerr != nil {
			out.failed++
			out.failures = append(out.failures, MergeJobFailure{CandidateID: cand.ID, Reason: "could not decide which book to keep: " + kerr.Error()})
			continue
		}
		if refusal != "" {
			refuse(cand.ID, refusal)
			continue
		}
		labelExample := h.snapshotCandidateExample(&cand)
		release, lockErr := h.lockForMerge(ctx, cand.EntityAID, cand.EntityBID)
		if lockErr != nil {
			out.failed++
			out.failures = append(out.failures, MergeJobFailure{CandidateID: cand.ID, Reason: "could not lock the pair's books: " + lockErr.Error()})
			continue
		}
		// Journaled (DA-02), pairwise, so the undo entry carries the candidate id.
		mergeRes, _, mergeErr := h.dedupEngine.MergeJournaled(cand.ID, cand.EntityAID, cand.EntityBID, keepID, "dedup:merge-source:bulk-filter")
		release()
		if mergeErr != nil {
			out.failed++
			out.failures = append(out.failures, MergeJobFailure{CandidateID: cand.ID, Reason: mergeErr.Error()})
			logger.InfoCtx(context.Background(), "dedup bulk merge candidate failed", "cand", cand.ID, "mergeErr", mergeErr)
			continue
		}
		out.merges = append(out.merges, MergeJobMerge{CandidateID: cand.ID, FlagOutcome: mergeRes.FlagOutcome()})
		if mergeRes != nil {
			out.mergedAway = append(out.mergedAway, mergedAwayOf(mergeRes.PrimaryID, cand.EntityAID, cand.EntityBID)...)
		}
		linked.union(cand.EntityAID, cand.EntityBID)
		if err := es.UpdateCandidateStatus(cand.ID, "merged"); err != nil {
			// The books were merged; only the pair's row is behind. Count it
			// merged, since the destructive action already happened.
			logger.InfoCtx(context.Background(), "dedup bulk merge candidate merged but status update failed", "cand", cand.ID, "err", err)
		}
		out.merged++
		h.recordHumanLabel(labelExample, labelTrueDup, labelReasonUserMerge)
	}
	logger.InfoCtx(context.Background(), "dedup bulk merge complete", "merged", out.merged, "refused", out.refused, "failed", out.failed, "total", len(candidates))
	return out, nil
}

// clusterMergeOutcome is a cluster merge's result.
type clusterMergeOutcome struct {
	result         *merge.Result
	updated        int
	failedIDs      []int64
	candidatesErr  string
	mergedAwayBook []string
}

// mergeClusterBooks folds a cluster's books into one (journaled, one undo
// entry per loser) and marks every pending pair inside the cluster merged.
func (h *Handler) mergeClusterBooks(ctx context.Context, bookIDs []string, primaryBookID string) (clusterMergeOutcome, error) {
	es := h.embeddingStore
	var out clusterMergeOutcome
	release, err := h.lockForMerge(ctx, bookIDs...)
	if err != nil {
		return out, fmt.Errorf("could not lock the cluster's books: %w", err)
	}
	mergeResult, _, err := h.dedupEngine.MergeBooksJournaled(0, bookIDs, primaryBookID, "dedup:merge-source:cluster")
	release()
	if err != nil {
		return out, err
	}
	out.result = mergeResult
	if mergeResult != nil {
		out.mergedAwayBook = mergedAwayOf(mergeResult.PrimaryID, bookIDs...)
	}
	inCluster := make(map[string]struct{}, len(bookIDs))
	for _, id := range bookIDs {
		inCluster[id] = struct{}{}
	}
	candidates, _, listErr := es.ListCandidates(database.CandidateFilter{
		EntityType: "book",
		Status:     "pending",
		Limit:      100000,
	})
	// The books are already linked by here, so a failure to mark the pairs is
	// reported, not returned: the caller must learn which pairs still read pending.
	out.failedIDs = []int64{}
	if listErr != nil {
		clusterLog.Warn("dedup cluster merge: listing candidates to mark merged failed: %v", listErr)
		out.candidatesErr = "could not list the pairs to mark merged"
	} else {
		for _, cand := range candidates {
			_, aIn := inCluster[cand.EntityAID]
			_, bIn := inCluster[cand.EntityBID]
			if !aIn || !bIn {
				continue
			}
			if err := h.writeCandidateStatus(es, cand.ID, "merged"); err != nil {
				clusterLog.Warn("dedup cluster merge: marking pair %d merged failed: %v", cand.ID, err)
				out.failedIDs = append(out.failedIDs, cand.ID)
				continue
			}
			out.updated++
		}
	}
	clusterLog.Info("dedup cluster merge: linked %d books, marked %d candidate row(s) merged", len(bookIDs), out.updated)
	return out, nil
}

// RunMergeJob is MergeJobKind's body. progress (may be nil) hears each step.
// The error is non-nil only when nothing could be attempted; per-pair failures
// are in the result.
func (h *Handler) RunMergeJob(ctx context.Context, p MergeJobParams, progress func(done, total int, msg string)) (MergeJobResult, error) {
	res := MergeJobResult{Scope: p.Scope}
	if progress == nil {
		progress = func(int, int, string) {}
	}
	es := h.embeddingStore
	if es == nil {
		return res, errors.New("embedding store not available")
	}
	if h.dedupEngine == nil {
		return res, errors.New("dedup engine not available; refusing to merge because the undo journal cannot be written")
	}
	var mergedAway []string
	switch p.Scope {
	case MergeScopeCandidates:
		res.Requested = len(p.CandidateIDs)
		for i, id := range p.CandidateIDs {
			if ctx.Err() != nil {
				res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: "the run was cancelled before this pair"})
				res.Failed++
				continue
			}
			progress(i, res.Requested+1, fmt.Sprintf("Merging pair %d of %d", i+1, res.Requested))
			cand, err := es.GetCandidateByID(id)
			switch {
			case err != nil:
				res.Failed++
				res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: "could not read the pair: " + err.Error()})
				continue
			case cand == nil:
				res.Failed++
				res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: "the pair no longer exists"})
				continue
			}
			// A pair already decided is left alone: a run resumed after a
			// restart re-reads its pairs and skips the ones it merged.
			switch cand.Status {
			case "merged":
				res.AlreadyMerged++
				continue
			case "pending":
			default:
				res.Refused++
				res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: "the pair was already decided (" + cand.Status + ")"})
				continue
			}
			keep := ""
			if len(p.CandidateIDs) == 1 {
				keep = p.KeepID
			}
			if keep != "" && keep != cand.EntityAID && keep != cand.EntityBID {
				res.Refused++
				res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: "the book to keep is not one of this pair's books"})
				continue
			}
			o := h.mergeOneCandidate(ctx, cand, keep)
			switch o.status {
			case "merged":
				res.Merged++
				if o.result != nil {
					res.Merges = append(res.Merges, MergeJobMerge{CandidateID: id, FlagOutcome: o.result.FlagOutcome()})
					mergedAway = append(mergedAway, mergedAwayOf(o.result.PrimaryID, cand.EntityAID, cand.EntityBID)...)
				}
			case "already_merged":
				res.AlreadyMerged++
			case "refused":
				res.Refused++
				res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: o.err.Error()})
			default:
				res.Failed++
				res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: o.err.Error()})
			}
		}
	case MergeScopeBulk:
		res.Requested = len(p.CandidateIDs)
		// Re-read each pair: anything decided since the reviewer confirmed is
		// left alone and reported, never merged over.
		cands := make([]database.DedupCandidate, 0, len(p.CandidateIDs))
		for _, id := range p.CandidateIDs {
			cand, err := es.GetCandidateByID(id)
			switch {
			case err != nil:
				res.Failed++
				res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: "could not read the pair: " + err.Error()})
			case cand == nil:
				res.Failed++
				res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: "the pair no longer exists"})
			case cand.Status != "pending":
				res.Refused++
				res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: "the pair was decided (" + cand.Status + ") after the merge was confirmed"})
			default:
				cands = append(cands, *cand)
			}
		}
		o, err := h.bulkMergeCandidates(ctx, cands, p.KeepSide, func(done int, msg string) { progress(done, len(cands)+1, msg) })
		if err != nil {
			return res, err
		}
		res.Merged, res.Refused, res.Failed = o.merged, res.Refused+o.refused, res.Failed+o.failed
		res.Failures = append(res.Failures, o.failures...)
		res.Merges = o.merges
		mergedAway = o.mergedAway
	case MergeScopeCluster:
		res.Requested = len(p.BookIDs)
		// Books already in the trash were merged by an earlier pass of this run
		// (resumed after a restart) or by someone else: leave them out, and
		// merge nothing when one live book is left.
		live, trashed, err := h.liveBooks(p.BookIDs)
		if err != nil {
			return res, err
		}
		if len(live) < 2 {
			res.AlreadyMerged = len(trashed)
			mergedAway = trashed
			break
		}
		primary := p.PrimaryBookID
		if !slices.Contains(live, primary) {
			primary = ""
		}
		progress(0, 2, fmt.Sprintf("Merging %d books into one", len(live)))
		o, err := h.mergeClusterBooks(ctx, live, primary)
		if err != nil {
			res.Failed = 1
			res.Failures = append(res.Failures, MergeJobFailure{Reason: err.Error()})
			break
		}
		res.Merged = len(o.mergedAwayBook)
		res.CandidatesUpdated = o.updated
		if o.result != nil {
			res.Merges = append(res.Merges, MergeJobMerge{FlagOutcome: o.result.FlagOutcome()})
		}
		for _, id := range o.failedIDs {
			res.Failures = append(res.Failures, MergeJobFailure{CandidateID: id, Reason: "merged, but the pair's status could not be written"})
		}
		if o.candidatesErr != "" {
			res.Failures = append(res.Failures, MergeJobFailure{Reason: o.candidatesErr})
		}
		mergedAway = o.mergedAwayBook
	default:
		return res, fmt.Errorf("%s: unknown scope %q", MergeJobKind, p.Scope)
	}

	res.MergedAwayBookIDs = dedupeStrings(mergedAway)
	if len(res.MergedAwayBookIDs) > 0 || res.AlreadyMerged > 0 {
		progress(res.Requested, res.Requested+1, "Clearing caches and checking the merged books are gone")
		if h.afterMerge != nil {
			h.afterMerge(res.MergedAwayBookIDs)
			res.CachesCleared = true
		}
		if h.markDuplicatesFlaggedDirty != nil {
			h.markDuplicatesFlaggedDirty("dedup merge job")
		}
		res.Verify = h.verifyMergedAway(res.MergedAwayBookIDs)
	}
	progress(res.Requested+1, res.Requested+1, mergeJobSummary(res))
	return res, nil
}

// liveBooks splits ids into the books still live and those already deleted
// or in the trash.
func (h *Handler) liveBooks(ids []string) (live, gone []string, err error) {
	for _, id := range ids {
		b, err := h.store.GetBookByID(id)
		if err != nil {
			return nil, nil, fmt.Errorf("read book %s: %w", id, err)
		}
		if b == nil || b.IsSoftDeleted() {
			gone = append(gone, id)
			continue
		}
		live = append(live, id)
	}
	return live, gone, nil
}

// verifyMergedAway reads every merged-away book back and closes any pending
// pair that still names one. It is the "prove they're gone" step.
func (h *Handler) verifyMergedAway(ids []string) MergeJobVerify {
	var v MergeJobVerify
	for _, id := range ids {
		v.Checked++
		b, err := h.store.GetBookByID(id)
		if err != nil {
			v.Error = fmt.Sprintf("could not read book %s: %v", id, err)
			continue
		}
		// Linking a pair as versions keeps the loser as a live non-primary
		// member, and a merge marks it merged-into: neither is in the trash,
		// but neither is a book a pending pair can act on any more. Before
		// 2026-12-20 only a trashed loser had its pairs closed, so a linked
		// loser kept showing up in the Dupes queue ("The Long Way Home").
		awayNow := b == nil || b.IsSoftDeleted() || b.IsRetired() ||
			(b.IsPrimaryVersion != nil && !*b.IsPrimaryVersion)
		if b == nil || b.IsSoftDeleted() {
			v.Gone++
		} else {
			v.StillLive = append(v.StillLive, id)
		}
		pending, _, err := h.embeddingStore.ListCandidates(database.CandidateFilter{
			EntityType: "book",
			Status:     "pending",
			EntityID:   id,
			Limit:      100000,
		})
		if err != nil {
			v.Error = fmt.Sprintf("could not list pairs naming book %s: %v", id, err)
			continue
		}
		if !awayNow {
			continue
		}
		for _, c := range pending {
			if err := h.writeCandidateStatus(h.embeddingStore, c.ID, "merged"); err != nil {
				v.Error = fmt.Sprintf("could not close pair %d: %v", c.ID, err)
				continue
			}
			v.StalePairsClosed++
		}
	}
	return v
}

func dedupeStrings(in []string) []string {
	var out []string
	for _, s := range in {
		if s != "" && !slices.Contains(out, s) {
			out = append(out, s)
		}
	}
	return out
}

// mergeJobSummary is the run's last progress line: what a person reads in
// Activity without opening the result.
func mergeJobSummary(r MergeJobResult) string {
	s := fmt.Sprintf("Merged %d of %d", r.Merged, r.Requested)
	if r.AlreadyMerged > 0 {
		s += fmt.Sprintf(", %d already merged", r.AlreadyMerged)
	}
	if r.Refused > 0 {
		s += fmt.Sprintf(", %d refused", r.Refused)
	}
	if r.Failed > 0 {
		s += fmt.Sprintf(", %d failed", r.Failed)
	}
	if r.Verify.Checked > 0 {
		s += fmt.Sprintf("; %d of %d merged-away books confirmed gone", r.Verify.Gone, r.Verify.Checked)
	}
	return s
}

// LinkSelectedDedupCandidates handles POST /api/v1/dedup/candidates/link-selected:
// the lane's "Merge selected" as one run (each pair merged as the single Merge
// merges it). Body {"candidate_ids": [...]}. 202 with the run id once a starter
// is wired; without one the pairs are merged in the request and the result is
// the run's Result.
func (h *Handler) LinkSelectedDedupCandidates(c *gin.Context) {
	if h.embeddingStore == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}
	if h.dedupEngine == nil {
		httputil.RespondWithServiceUnavailable(c,
			"dedup engine not available; refusing to merge because the undo journal cannot be written")
		return
	}
	var body struct {
		CandidateIDs []int64 `json:"candidate_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body: "+err.Error())
		return
	}
	ids := make([]int64, 0, len(body.CandidateIDs))
	for _, id := range body.CandidateIDs {
		if id > 0 && !slices.Contains(ids, id) {
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		httputil.RespondWithBadRequest(c, "candidate_ids must name at least one pair")
		return
	}
	if h.refuseHiddenCandidates(c, ids...) {
		return
	}
	if ex := applycap.Refuse("dedup/link-selected", len(ids), h.bulkApplyCap()); ex != nil {
		httputil.RespondWithApplyCapExceeded(c, ex)
		return
	}
	p := MergeJobParams{Scope: MergeScopeCandidates, CandidateIDs: ids}
	if h.startMergeRun(c, p) {
		return
	}
	res, err := h.RunMergeJob(c.Request.Context(), p, nil)
	if err != nil {
		httputil.InternalError(c, "failed to merge the selected pairs", err)
		return
	}
	httputil.RespondWithOK(c, res)
}

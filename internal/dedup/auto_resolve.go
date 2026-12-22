// file: internal/dedup/auto_resolve.go
// guid: 6d1e9b52-4f70-4c83-a2b9-1e5c8d0f7a34

package dedup

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/dataset"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

// autoResolveSampleCapDefault bounds the per-run sample list in the dry-run
// (and apply) report so the payload stays small regardless of corpus size.
const autoResolveSampleCapDefault = 50

// autoResolveMaxMergesDefault is the default hard cap on merges performed in a
// single apply=true call.
const autoResolveMaxMergesDefault = 200

// autoResolvePrimaryKinds is the allow-list of PRIMARY signal kinds that count
// toward the "≥2 distinct corroborating signal kinds" Tier-1 eligibility rule.
// Supporting kinds (duration, folder) and the weaker embedding/fuzzy kinds are
// intentionally excluded — a CERTAIN band alone is not sufficient; the design
// (02-dedup, CONS-10 lesson) requires two independent strong signals or a
// whole-book-signature true_dup label.
var autoResolvePrimaryKinds = map[unified.SignalKind]bool{
	unified.SigExactFile:     true,
	unified.SigExactAcoustID: true,
	unified.SigISBNASIN:      true,
	unified.SigMetaSrcHash:   true,
}

// DistinctAutoResolvePrimaryKinds returns the distinct PRIMARY signal kinds
// present in signals that count toward the Tier-1 "≥2 distinct corroborating
// signals" rule, in a stable sorted order. Kinds with Confidence == 0 do not
// count (a signal that contributed nothing is not corroboration).
//
// It is EXPORTED so a REPORTING caller measures eligibility with the exact
// rule autoResolveEligible enforces: dedup.breakdown-backfill's band histogram
// uses it to answer "how many CERTAIN rows rest on a single strong signal".
// A hand-copied allow-list in the reporting op would silently drift from this
// one the moment a kind is added or re-weighted — the same failure shape as a
// plugin guard that restates its registration contract (#2625), which is why
// the rule is called rather than repeated.
func DistinctAutoResolvePrimaryKinds(signals []unified.Signal) []unified.SignalKind {
	seen := make(map[unified.SignalKind]bool, len(signals))
	out := make([]unified.SignalKind, 0, len(signals))
	for _, sig := range signals {
		if sig.Confidence > 0 && autoResolvePrimaryKinds[sig.Kind] && !seen[sig.Kind] {
			seen[sig.Kind] = true
			out = append(out, sig.Kind)
		}
	}
	slices.Sort(out)
	return out
}

// AutoResolveMaxMerges is the cap an apply run uses for a max_merges param of
// n: n itself, or the default for n <= 0. A caller that keeps its own count of
// the cap across a resume (AutoResolveCap) resolves it with this, so the two
// cannot disagree.
func AutoResolveMaxMerges(n int) int {
	if n <= 0 {
		return autoResolveMaxMergesDefault
	}
	return n
}

// AutoResolveCap is a merge budget the caller keeps across attempts of one run
// (runcap.Budget): Take spends a slot before a merge and returns
// runcap.ErrExhausted (any error for which IsExhausted is true) when the cap is
// spent; Refund gives the slot back when the pair was not merged after all, as
// the cap counts SUCCESSFUL merges. Any other Take error stops the pass before
// the merge: the slot could not be recorded.
type AutoResolveCap interface {
	Take() error
	Refund() error
	IsExhausted(err error) bool
}

// AutoResolveResult is the report returned by AutoResolveCertain. In dry-run
// mode Merged is 0 and Samples enumerates the eligible pairs that WOULD merge.
type AutoResolveResult struct {
	Checked    int                 `json:"checked"`     // CERTAIN pending candidates examined
	Eligible   int                 `json:"eligible"`    // passed every Tier-1 guard
	Merged     int                 `json:"merged"`      // merges performed (0 when dry-run)
	SkippedCap int                 `json:"skipped_cap"` // eligible pairs left unmerged because max_merges was hit
	DryRun     bool                `json:"dry_run"`
	Samples    []AutoResolveSample `json:"samples"`
	// RefusedITunes counts eligible pairs the merge refused because a book has a
	// file under the active iTunes library (merge.ErrITunesProtected). The
	// candidate stays pending; it is neither merged nor a failure.
	RefusedITunes int `json:"refused_itunes"`

	// The remaining fields are the dry run's reviewable plan and are empty on an
	// apply run (auto_resolve_plan.go).
	//
	// MaxMerges is the number of SUCCESSFUL merges after which an apply run stops.
	// It is not "the Plan's first MaxMerges entries": a pair apply skips or that
	// fails does not count, so apply can reach pairs ranked past it
	// (AutoResolveApplyDescription).
	MaxMerges int `json:"max_merges"`
	// Plan lists, in the order apply visits them, the eligible pairs a run would
	// merge, up to autoResolvePlanCap; PlanTruncated is how many more there were.
	Plan          []AutoResolvePlanEntry `json:"plan,omitempty"`
	PlanTruncated int                    `json:"plan_truncated,omitempty"`
	// PlannedByGuard counts every eligible pair by the clause that admitted it.
	PlannedByGuard map[string]int `json:"planned_by_guard,omitempty"`
	// Refused lists, up to autoResolveRefusedCap, the candidates a guard stopped
	// and which guard; RefusedByGuard counts every refusal, listed or not.
	Refused          []AutoResolvePlanEntry `json:"refused,omitempty"`
	RefusedTruncated int                    `json:"refused_truncated,omitempty"`
	RefusedByGuard   map[string]int         `json:"refused_by_guard,omitempty"`
}

// AutoResolveSample is one eligible candidate, for the dry-run/apply report.
type AutoResolveSample struct {
	CandidateID int64  `json:"candidate_id"`
	BookAID     string `json:"book_a_id"`
	BookBID     string `json:"book_b_id"`
	TitleA      string `json:"title_a"`
	TitleB      string `json:"title_b"`
	Band        string `json:"band"`
	Reason      string `json:"reason"` // why this pair is Tier-1 eligible
	Merged      bool   `json:"merged"` // true only on the apply path once the merge succeeded
	WinnerID    string `json:"winner_id,omitempty"`
}

// AutoResolveCertain runs the Tier-1 (Band CERTAIN) auto-resolution pass.
//
// Dry-run (apply=false, the default caller contract) never calls MergeBooks: it
// counts eligible pairs and returns a capped sample with per-pair reasons. This
// always works regardless of the AutoResolveEnabled kill switch so an operator
// can produce the audit report before anything is greenlit.
//
// Apply (apply=true) requires config.AppConfig.Dedup.AutoResolveEnabled to be
// true — otherwise it returns an error with zero merges. Eligible pairs are
// merged via the existing mergeService.MergeBooks + CleanupCandidatesAfterMerge
// path, the survivor is tagged dedup:merge-survivor:auto-certain, and a reversal
// journal entry is written per merge. The run stops after maxMerges merges and
// reports how many eligible pairs were skipped due to the cap.
//
// budget, when not nil, replaces the per-call count of maxMerges: it is the
// caller's count of the same cap over every attempt of the run, so a run
// resumed after a restart merges only what the cap has left
// (plugins/dedup.autoResolveCore). maxMerges is still the cap the result and
// the plan report.
func (de *Engine) AutoResolveCertain(ctx context.Context, apply bool, maxMerges, sampleCap int, budget AutoResolveCap) (AutoResolveResult, error) {
	if sampleCap <= 0 {
		sampleCap = autoResolveSampleCapDefault
	}
	maxMerges = AutoResolveMaxMerges(maxMerges)

	res := AutoResolveResult{DryRun: !apply}

	if de == nil || de.embedStore == nil || de.bookStore == nil {
		return res, fmt.Errorf("auto-resolve: dedup engine not fully initialised (embed/book store nil)")
	}

	// Apply path is gated behind the global kill switch. This check lives here
	// in the engine (not only the op wrapper) so calling the method directly
	// cannot bypass the greenlight gate. Dry-run is exempt.
	if apply && !config.AppConfig.Dedup.AutoResolveEnabled {
		return res, fmt.Errorf("auto-resolve: apply=true requested but dedup.auto_resolve_enabled is false — owner greenlight required")
	}
	if apply && de.mergeService == nil {
		return res, fmt.Errorf("auto-resolve: apply=true requested but merge service is unavailable (embeddings/merge disabled in this build)")
	}

	candidates, _, err := de.embedStore.ListCandidates(database.CandidateFilter{
		EntityType: "book",
		Status:     "pending",
		Band:       unified.BandCertain,
		Limit:      1_000_000,
	})
	if err != nil {
		return res, fmt.Errorf("auto-resolve: list candidates: %w", err)
	}

	// The reviewable dry-run plan (auto_resolve_plan.go). It is filled only on a
	// dry run, adds no read and no write per candidate, and the apply path never
	// touches it.
	plan := newAutoResolvePlan(!apply, autoResolvePlanCap, autoResolveRefusedCap)

	for _, c := range candidates {
		select {
		case <-ctx.Done():
			return res, ctx.Err()
		default:
		}
		res.Checked++

		if err := func() error {
			// An apply holds the pair and their version groups (holdBooks)
			// BEFORE it reads them, and keeps them held through the recheck,
			// the merge and the winner's tag, so nothing rewrites either book
			// between what this pass decides on and what it writes. A dry
			// run writes nothing and locks nothing. Without a locker on ctx
			// (the HTTP path) the hold is a no-op.
			pctx := ctx
			if apply {
				hctx, release, herr := de.holdBooks(ctx, c.EntityAID, c.EntityBID)
				if herr != nil {
					if cerr := ctx.Err(); cerr != nil {
						return cerr
					}
					logger.WarnCtx(ctx, "dedup auto-resolve skipped a pair: its books could not be locked",
						"candidate", c.ID, "a", c.EntityAID, "b", c.EntityBID, "err", herr)
					return nil
				}
				defer release()
				pctx = hctx
			}

			bookA, errA := de.bookStore.GetBookByID(c.EntityAID)
			bookB, errB := de.bookStore.GetBookByID(c.EntityBID)
			if errA != nil || errB != nil || bookA == nil || bookB == nil {
				// Conservative: cannot judge a pair whose books we can't load.
				plan.refuse(c, autoResolveDecision{Guard: guardBookUnreadable, Reason: "a book of the pair could not be loaded"})
				return nil
			}
			// Skip a pair whose book was already merged away earlier in this same
			// run (candidates are snapshotted once up front; a shared book across
			// two CERTAIN pairs would otherwise be double-merged). GetBookByID does
			// not filter soft-deleted rows, so check the flag explicitly.
			if bookSoftDeleted(bookA) || bookSoftDeleted(bookB) {
				plan.refuse(c, autoResolveDecision{Guard: guardBookSoftDeleted, Reason: "a book of the pair is already in the trash"})
				return nil
			}

			decision := de.autoResolveEligible(c, bookA, bookB)
			eligible, reason := decision.Eligible, decision.Reason
			if !eligible {
				plan.refuse(c, decision)
				return nil
			}
			res.Eligible++

			sample := AutoResolveSample{
				CandidateID: c.ID,
				BookAID:     c.EntityAID,
				BookBID:     c.EntityBID,
				TitleA:      bookA.Title,
				TitleB:      bookB.Title,
				Band:        c.Band,
				Reason:      reason,
			}

			if !apply {
				if len(res.Samples) < sampleCap {
					res.Samples = append(res.Samples, sample)
				}
				plan.add(c, decision)
				return nil
			}

			// Apply path. A slot of the cap is spent BEFORE the merge (and given
			// back when the pair is not merged), so a run killed between the two
			// has under-spent its cap on resume, never over-spent it.
			if budget == nil {
				if res.Merged >= maxMerges {
					res.SkippedCap++
					return nil
				}
			} else if terr := budget.Take(); terr != nil {
				if budget.IsExhausted(terr) {
					res.SkippedCap++
					return nil
				}
				return fmt.Errorf("auto-resolve: %w", terr)
			}
			// notMerged gives the slot back for a pair that did not merge after all.
			notMerged := func() error {
				if budget == nil {
					return nil
				}
				if rerr := budget.Refund(); rerr != nil {
					return fmt.Errorf("auto-resolve: %w", rerr)
				}
				return nil
			}

			// The candidate list is a snapshot taken at the start of the pass; a
			// human may have pinned or decided this pair since. Re-check the row
			// as it stands now (automated_guard.go).
			if why, refused := RecheckAutomatedMerge(de.embedStore, c.ID, "pending", bookA, bookB); refused {
				logger.InfoCtx(ctx, "dedup auto-resolve skipped a pair at merge time",
					"candidate", c.ID, "reason", why)
				if rerr := notMerged(); rerr != nil {
					return rerr
				}
				return nil
			}

			winnerID, mergeErr := de.autoMergeCertain(pctx, c)
			if errors.Is(mergeErr, merge.ErrITunesProtected) {
				res.RefusedITunes++
				logger.WarnCtx(ctx, "dedup auto-resolve refused: a book has a file under the active iTunes library",
					"candidate", c.ID, "a", c.EntityAID, "b", c.EntityBID, "err", mergeErr)
				if rerr := notMerged(); rerr != nil {
					return rerr
				}
				return nil
			}
			if mergeErr != nil {
				logger.ErrorCtx(ctx, "dedup auto-resolve merge failed",
					"candidate", c.ID, "a", c.EntityAID, "b", c.EntityBID, "err", mergeErr)
				if rerr := notMerged(); rerr != nil {
					return rerr
				}
				return nil
			}
			res.Merged++
			sample.Merged = true
			sample.WinnerID = winnerID
			if len(res.Samples) < sampleCap {
				res.Samples = append(res.Samples, sample)
			}
			return nil
		}(); err != nil {
			return res, err
		}
	}

	plan.finish(&res, maxMerges)
	logger.InfoCtx(ctx, "dedup auto-resolve pass complete",
		"dry_run", res.DryRun, "checked", res.Checked, "eligible", res.Eligible,
		"merged", res.Merged, "skipped_cap", res.SkippedCap)
	return res, nil
}

// Guard identifiers: which rule of autoResolveEligible decided a pair. They are
// stored in the dry-run plan, so they are stable strings, not display text.
const (
	guardBookUnreadable       = "book_unreadable"
	guardBookSoftDeleted      = "book_soft_deleted"
	guardAutomatedRefusal     = "automated_refusal"
	guardBand                 = "band"
	guardNoBreakdown          = "no_breakdown"
	guardSuppressors          = "suppressors"
	guardPairEligibility      = "pair_eligibility"
	guardPlausibleAudio       = "plausible_audio"
	guardIdentifiersConflict  = "identifiers_conflict"
	guardAudioDisagrees       = "audio_disagrees"
	guardCorroborationSignals = "corroboration_signals"
	// guardCorroborationLabel admits a pair on a stored label only when the
	// deterministic rule wrote it: exact dataset.ReasonWholeBookSignatureMatch,
	// LabelSource "rule" and SignatureRelation "match".
	guardCorroborationLabel        = "corroboration_signature_label"
	guardCorroborationInsufficient = "corroboration_insufficient"
)

// autoResolveDecision is the outcome of the Tier-1 rules for one pair: whether
// it is eligible, the human reason (unchanged text), and the guard that decided.
// For an eligible pair Guard names the corroboration clause that admitted it, as
// every earlier guard only ever refuses.
type autoResolveDecision struct {
	Eligible bool
	Reason   string
	Guard    string
}

// autoResolveEligible implements the Tier-1 eligibility rules (02-dedup design).
// The decision is Eligible only when EVERY guard holds. The Reason is surfaced in
// the audit sample so an operator can see why each pair qualified; Guard names
// the rule that decided, for the stored dry-run plan.
func (de *Engine) autoResolveEligible(c database.DedupCandidate, bookA, bookB *database.Book) autoResolveDecision {
	// A pair a human enqueued or pinned, and two book rows at the same
	// cleaned path, are review-queue-only by owner decision: no automated
	// path may merge them, however strong the score (automated_guard.go).
	if why, refused := AutomatedResolutionRefusal(c, bookA, bookB); refused {
		return autoResolveDecision{Reason: why, Guard: guardAutomatedRefusal}
	}
	if c.Band != unified.BandCertain {
		return autoResolveDecision{Reason: "band is not CERTAIN", Guard: guardBand}
	}
	// A nil breakdown is a pre-T015 legacy row with nothing to audit — never
	// auto-merge it.
	if c.ScoreBreakdown == nil {
		return autoResolveDecision{Reason: "no score breakdown (legacy row)", Guard: guardNoBreakdown}
	}
	if len(c.ScoreBreakdown.Suppressors) > 0 {
		return autoResolveDecision{Reason: "score has active suppressors: " + strings.Join(c.ScoreBreakdown.Suppressors, ","), Guard: guardSuppressors}
	}
	// The stored list above is retained for legacy rows, but it CANNOT be relied
	// on: no production path populates it. unified.ComposeScore is the only
	// writer, and every live caller passes nil (engine.go, rescore.go,
	// calibrate_composite.go); the scan deletes a suppressed pair outright rather
	// than scoring it, so a suppressed pair never acquires a stored breakdown at
	// all. Empty is the only value the current code can persist, which made the
	// check above pass vacuously on every row in the library.
	//
	// So evaluate the predicate live. PairEligibility is pure and does no I/O,
	// and both books are already in hand here, so this costs nothing. It also
	// catches a pair that became suppressed AFTER its score was written.
	if ok, suppressors := PairEligibility(bookA, bookB); !ok {
		return autoResolveDecision{Reason: "pair is suppressed: " + strings.Join(suppressors, ","), Guard: guardPairEligibility}
	}

	// Both sides must look like real audio, and their identifiers must not
	// actively disagree. These are independent of the signal-corroboration
	// check and are kept as separate guards.
	if !hasPlausibleAudio(bookA) || !hasPlausibleAudio(bookB) {
		return autoResolveDecision{Reason: "at least one side lacks plausible audio", Guard: guardPlausibleAudio}
	}
	if identifiersConflict(bookA, bookB) {
		return autoResolveDecision{Reason: "identifiers conflict between the two books", Guard: guardIdentifiersConflict}
	}
	if why := de.audioAgainstMerge(bookA, bookB); why != "" {
		return autoResolveDecision{Reason: why, Guard: guardAudioDisagrees}
	}

	// Corroboration: ≥2 distinct primary signal kinds with Confidence>0, OR a
	// whole-book-signature true_dup labeled example.
	// Sorted by DistinctAutoResolvePrimaryKinds, so the audit reason string is
	// deterministic for the same evidence (it used to depend on Go's random
	// map-iteration order).
	distinct := DistinctAutoResolvePrimaryKinds(c.ScoreBreakdown.Signals)
	if len(distinct) >= 2 {
		kinds := make([]string, 0, len(distinct))
		for _, k := range distinct {
			kinds = append(kinds, string(k))
		}
		return autoResolveDecision{
			Eligible: true,
			Reason:   fmt.Sprintf("%d distinct primary signals: %s", len(distinct), strings.Join(kinds, "+")),
			Guard:    guardCorroborationSignals,
		}
	}

	// Fallback: a whole-book-signature oracle label. Reuse the already-labeled
	// example — do not recompute. It counts only when the deterministic rule
	// wrote it: the exact shared reason (not a substring of free text a human or
	// LLM-judge label could also carry), LabelSource "rule", and
	// SignatureRelation "match". GetLabeledExample errors are non-fatal: log
	// and fall through to the (failed) count-based decision.
	if ex, err := de.embedStore.GetLabeledExample(c.ID); err != nil {
		slog.Warn("dedup auto-resolve: GetLabeledExample failed", "candidate", c.ID, "err", err)
	} else if ex != nil && ex.Label == "true_dup" &&
		ex.LabelReason == dataset.ReasonWholeBookSignatureMatch &&
		ex.LabelSource == "rule" && ex.SignatureRelation == "match" {
		return autoResolveDecision{Eligible: true, Reason: "whole-book-signature true_dup label", Guard: guardCorroborationLabel}
	}

	return autoResolveDecision{
		Reason: fmt.Sprintf("insufficient corroboration (%d primary signal kind(s), no whole-book-signature label)", len(distinct)),
		Guard:  guardCorroborationInsufficient,
	}
}

// autoMergeCertain performs a single Tier-1 merge for an eligible candidate,
// mirroring Engine.ApplyVerdicts' auto-merge shape and additionally: cleaning up
// residual candidates, and writing a reversal journal entry. Returns the
// surviving primary book ID.
//
// Reversibility rail (must exist BEFORE the destructive act): a PROVISIONAL
// journal entry — candidate id + the predicted winner/loser — is written before
// MergeBooks. A provisional-write failure is a HARD error for this pair: the
// merge is skipped so we never perform an irreversible merge with no undo key. A
// crash between the two writes leaves the provisional breadcrumb (candidate +
// both book IDs) pointing at the pair; MergeBooks' own book_ver snapshots are on
// disk, so an operator can still recover. After the merge succeeds we PATCH the
// SAME journal key with the authoritative winner/loser + snapshot timestamps; a
// patch failure is logged (the provisional entry already stands) rather than
// unwinding a completed merge.
func (de *Engine) autoMergeCertain(ctx context.Context, c database.DedupCandidate) (string, error) {
	tag := "dedup:merge-survivor:auto-certain"

	// The baseline capture, provisional-journal write, merge, and journal patch
	// all live in MergeJournaled now. They used to live here, which meant this
	// was the only reversible merge in the system; the review lane's merge
	// wrote no journal at all. Sharing the sequence is what makes
	// reversibility a property of the engine instead of a habit of one caller.
	result, _, err := de.mergeJournaled(ctx, c.ID, c.EntityAID, c.EntityBID, "", tag)
	if err != nil {
		return "", err
	}

	winnerID := result.PrimaryID
	loserID := c.EntityAID
	if loserID == winnerID {
		loserID = c.EntityBID
	}

	// Mark the candidate merged so it drops off the pending/review tab.
	if err := de.updateCandidateStatus(ctx, c.ID, "merged"); err != nil {
		slog.Error("dedup auto-resolve: mark candidate merged failed", "candidate", c.ID, "err", err)
	}

	// Tag the survivor with the auto-certain provenance suffix (distinct from
	// the LLM-verdict :llm-auto suffix so the two tiers are filterable apart).
	if err := de.ensureSingletonBookTag(ctx,
		de.bookStore, winnerID, "dedup:merge-survivor", tag, "system",
	); err != nil {
		slog.Error("dedup auto-resolve: tag survivor failed", "winner", winnerID, "err", err)
	}

	// Clean up residual pending candidates referencing either merged-away book
	// so they don't drift into the stale-candidate backlog.
	de.cleanupCandidatesAfterMerge(ctx, []string{loserID})

	slog.Info("dedup auto-resolve merged CERTAIN pair",
		"candidate", c.ID, "winner", winnerID, "loser", loserID)
	return winnerID, nil
}

// bookSoftDeleted reports whether a book has been soft-deleted (marked for
// deletion) — e.g. as a merge loser. GetBookByID returns such rows unfiltered.
func bookSoftDeleted(b *database.Book) bool {
	return b.IsSoftDeleted()
}

// newestSnapshotNanos returns the UnixNano of the newest existing book_ver
// snapshot for a book. A book with no snapshot is a real answer: 0 with a nil
// error. A failure to list the snapshots is returned and never turned into 0,
// because the value is recorded as the merge's baseline and 0 is a legitimate
// baseline: a swallowed error would read as "the book had no snapshot".
func (de *Engine) newestSnapshotNanos(bookID string) (int64, error) {
	snaps, err := de.bookStore.GetBookSnapshots(bookID, 1)
	if err != nil {
		return 0, err
	}
	if len(snaps) == 0 {
		return 0, nil
	}
	return snaps[0].Timestamp.UnixNano(), nil
}

// preMergeSnapshotNanos returns the UnixNano of the earliest book_ver snapshot
// strictly newer than baselineNanos, i.e. the pre-merge book record written by
// MergeBooks' first write. It returns 0 with a nil error when there is none (a
// replayed merge of an already soft-deleted loser writes no new snapshot), and
// never turns a failure to list the snapshots into 0: the result is journaled,
// and a recorded 0 means "nothing to restore".
func (de *Engine) preMergeSnapshotNanos(bookID string, baselineNanos int64) (int64, error) {
	snaps, err := de.bookStore.GetBookSnapshots(bookID, 0)
	if err != nil {
		return 0, fmt.Errorf("list snapshots of book %s: %w", bookID, err)
	}
	// The same lookup the snapshot prune uses to keep this snapshot while the
	// journal entry is still provisional (store.SnapshotPins), shared so the one
	// kept and the one named here cannot drift apart.
	nanos := make([]int64, len(snaps))
	for i, snap := range snaps {
		nanos[i] = snap.Timestamp.UnixNano()
	}
	return database.EarliestSnapshotAbove(baselineNanos, nanos), nil
}

// UnmergeAuto reverses a Tier-1 auto-merge recorded in the journal at journalKey
// by reverting both the winner and loser books to their pre-merge book_ver
// snapshots (restoring IsPrimaryVersion / VersionGroupID / MarkedForDeletion),
// after first putting back the siblings the merge carried along with this
// loser through the merge's sibling-move journal
// (merge.Service.UndoSiblingMoveForLoser), and finally handing the primary on
// in every group the undo touched and marking the entry undone.
//
// It refuses, writing nothing, an entry whose loser (or, when it has a
// pre-merge snapshot, winner) row no longer exists, an entry still marked Provisional (its merge
// failed, or the post-merge patch could not be written, so the entry records
// no snapshot to revert to and no siblings), an entry already undone
// (UndoneAt; a replay would revert any later merge of the same books), an entry
// closed because its merge never wrote anything (AbortedAt), an entry whose pre-merge snapshot (either side's) no longer exists, naming every
// missing one, and an entry whose sibling undo the sibling-move journal refuses.
//
// The sibling restore goes through the journal, not the entry's own sibling
// list, so its refusals apply here too: once an undo has put a sibling back, a
// repeat UnmergeAuto does not move it again, and a sibling a later merge moved
// into the same group again is left alone. Undoing one loser's entry restores
// only the siblings that left with that loser.
//
// After the reverts, versionprimary.EnsureSinglePrimary runs on the loser's
// group, the winner's group and the merge's group: the reverts write each
// book's whole pre-merge row, flag included, with no regard for what the
// group's other members did since, so a group can come back with two
// primaries or none.
//
// SCOPE LIMIT: this restores the BOOK RECORD state only. It does NOT reverse the
// external-ID reassignment (loser→winner) that MergeBooks performed, nor any
// enqueued iTunes write-back removals. It exists so the "reversibility" safety
// rail is buildable ahead of any human sign-off; a follow-on task wires it into
// an admin "undo merge" endpoint that can also handle external-ID restoration.
// It is deliberately NOT called by AutoResolveCertain / the op path.
func (de *Engine) UnmergeAuto(journalKey string) error {
	if de == nil || de.embedStore == nil || de.bookStore == nil {
		return fmt.Errorf("unmerge-auto: engine not fully initialised")
	}
	entry, err := de.embedStore.GetAutoMergeJournalEntry(journalKey)
	if err != nil {
		return fmt.Errorf("unmerge-auto: read journal: %w", err)
	}
	if entry == nil {
		return fmt.Errorf("unmerge-auto: no journal entry at %s", journalKey)
	}
	if entry.UndoneAt != 0 {
		return fmt.Errorf("unmerge-auto: journal entry %s was already undone at %s; replaying it could revert a later merge of these books, nothing reverted",
			journalKey, time.Unix(0, entry.UndoneAt).UTC().Format(time.RFC3339))
	}
	if entry.AbortedAt != 0 {
		return fmt.Errorf("unmerge-auto: journal entry %s is closed: its merge was refused before it wrote anything, so there is nothing to undo; nothing reverted", journalKey)
	}
	if entry.Provisional {
		// A provisional row's LoserID is the loser of the winner PREDICTED before
		// the merge, so when the prediction was wrong it names the live winner.
		// Name every book of the merge instead and let the operator pick the one
		// that is in the trash.
		return fmt.Errorf("unmerge-auto: journal entry %s was never finalized (the merge failed, or its post-merge record could not be written); nothing reverted. This merge involved books %s; restore whichever of them is in the trash, and undo any sibling moves with the sibling-move journal the merge logged",
			journalKey, strings.Join(provisionalEntryBookIDs(entry), ", "))
	}
	if len(entry.Siblings) > 0 && entry.SiblingJournalID == "" {
		return fmt.Errorf("unmerge-auto: journal entry %s lists %d moved sibling(s) but no sibling-move journal; nothing reverted", journalKey, len(entry.Siblings))
	}
	if entry.SiblingJournalID != "" && de.mergeService == nil {
		return fmt.Errorf("unmerge-auto: merge service not initialised; the siblings of %s cannot be restored, nothing reverted", journalKey)
	}

	// Every book a revert below writes must still exist BEFORE anything is
	// touched. A trash purge that deleted the loser (it is kept while this
	// entry is open: see audiobooks' undoHold) would otherwise leave the
	// siblings moved back and then fail on the loser, a half-applied undo
	// that a retry cannot finish.
	//
	// A side that is the shell of a retired version cannot take a whole-row
	// revert either (it would un-trash the shell and clear its merged-into link
	// while its files stay retired under the other book), so that is refused
	// here too, before the sibling undo, the first write; the store refuses the
	// same revert itself as a backstop.
	//
	// The snapshot each revert restores from must also still exist. The snapshot
	// prune used to delete them (it now keeps every one a live journal row names:
	// books/store/snapshot_pins.go), and an undo that found one missing only after
	// the siblings were moved back and the loser reverted left a half-applied
	// merge that no retry could finish. Every missing snapshot is named in one
	// refusal.
	var missingSnapshots []string
	for _, side := range []struct {
		role    string
		id      string
		need    bool
		reverts bool
		ts      int64
	}{
		{"loser", entry.LoserID, true, entry.LoserPreMergeTS != 0, entry.LoserPreMergeTS},
		{"winner", entry.WinnerID, entry.WinnerPreMergeTS != 0, entry.WinnerPreMergeTS != 0, entry.WinnerPreMergeTS},
	} {
		if !side.need {
			continue
		}
		b, gerr := de.bookStore.GetBookByID(side.id)
		if gerr != nil {
			return fmt.Errorf("unmerge-auto: read %s %s: %w; nothing reverted", side.role, side.id, gerr)
		}
		if b == nil {
			return fmt.Errorf("unmerge-auto: %s %s no longer exists (it was purged from the trash), so this merge cannot be undone; nothing reverted", side.role, side.id)
		}
		if !side.reverts {
			continue // nothing is reverted for this side
		}
		if err := database.RefuseRetiredShell(de.bookStore, side.id, "unmerge the "+side.role); err != nil {
			return fmt.Errorf("unmerge-auto: %w; nothing reverted", err)
		}
		snapKey := fmt.Sprintf("book_ver:%s:%d", side.id, side.ts)
		if _, verr := de.bookStore.GetBookAtVersion(side.id, time.Unix(0, side.ts)); verr != nil {
			if errors.Is(verr, database.ErrBookVersionNotFound) {
				missingSnapshots = append(missingSnapshots, fmt.Sprintf("%s (%s %s)", snapKey, side.role, side.id))
				continue
			}
			return fmt.Errorf("unmerge-auto: read the pre-merge snapshot %s of %s %s: %w; nothing reverted", snapKey, side.role, side.id, verr)
		}
	}
	if len(missingSnapshots) > 0 {
		return fmt.Errorf("unmerge-auto: the pre-merge snapshot(s) this merge restores from no longer exist: %s; this merge cannot be undone from its journal, nothing reverted",
			strings.Join(missingSnapshots, ", "))
	}

	var errs []string
	// The siblings first: their undo is the one that can be refused (already
	// undone by another path, or superseded by a later merge), and a refusal
	// must leave the two books unreverted too.
	if entry.SiblingJournalID != "" {
		res, err := de.mergeService.UndoSiblingMoveForLoser(entry.SiblingJournalID, entry.LoserID)
		if errors.Is(err, merge.ErrSiblingUndoRefused) {
			return fmt.Errorf("unmerge-auto: siblings (journal %s): %w; nothing reverted", entry.SiblingJournalID, err)
		}
		if err != nil {
			errs = append(errs, fmt.Sprintf("siblings (journal %s): %v", entry.SiblingJournalID, err))
		} else {
			for _, id := range slices.Sorted(maps.Keys(res.MovedOn)) {
				errs = append(errs, fmt.Sprintf("sibling %s: moved to version group %s since the merge; left there", id, res.MovedOn[id]))
			}
		}
	}
	groups := map[string]bool{}
	if entry.IntoGroupID != "" {
		groups[entry.IntoGroupID] = true
	}
	revertFailed := false
	revert := func(role, id string, ts int64) {
		if ts == 0 {
			errs = append(errs, fmt.Sprintf("%s %s: no pre-merge snapshot recorded", role, id))
			return
		}
		// Under the merge lock every retire holds, around this one call only:
		// the store refuses a retired shell under the book's write stripe, but a
		// retire commits under the shell's owner stripe and the merge lock, so
		// without the lock it could land between that check and the commit and
		// the whole-row revert would revive the shell. Lock order: merge lock,
		// then the book's write stripe (the retired-row reads are lock-free, no
		// owner stripe is taken). The lock is not reentrant, so it is NOT held
		// across the rest of UnmergeAuto: the sibling undo
		// (UndoSiblingMoveForLoser), ClearGroupRedirect and the primary
		// hand-off all take it themselves.
		b, err := func() (*database.Book, error) {
			merge.LockMergeRMW()
			defer merge.UnlockMergeRMW()
			return de.bookStore.RevertBookToVersion(id, time.Unix(0, ts))
		}()
		if err != nil {
			revertFailed = true
			errs = append(errs, fmt.Sprintf("%s %s: %v", role, id, err))
			return
		}
		if b != nil && b.VersionGroupID != nil && *b.VersionGroupID != "" {
			groups[*b.VersionGroupID] = true
			if role == "loser" && entry.IntoGroupID != "" && *b.VersionGroupID != entry.IntoGroupID {
				// The loser is back in its old group, which therefore has a
				// live member again: drop the redirect the merge left on it.
				merge.ClearGroupRedirect(de.bookStore, *b.VersionGroupID, entry.IntoGroupID)
			}
		}
	}
	revert("loser", entry.LoserID, entry.LoserPreMergeTS)
	revert("winner", entry.WinnerID, entry.WinnerPreMergeTS)
	handOffRetiredPrimaries(context.Background(), de.bookStore, groups)

	// Marked undone unless a revert failed: a failed revert is retried by
	// running UnmergeAuto again (as UndoCombine's undo_failed is), and the
	// retry is safe on the sibling side because the journal skips siblings
	// it already resolved. A side with no pre-merge snapshot is not a
	// failure; there is nothing a retry could revert it to.
	if !revertFailed {
		entry.UndoneAt = time.Now().UnixNano()
		if _, err := de.putJournal(context.Background(), *entry); err != nil {
			errs = append(errs, fmt.Sprintf("journal entry not marked undone (a repeat would not be refused): %v", err))
		}
	}

	if len(errs) > 0 {
		return fmt.Errorf("unmerge-auto: %s", strings.Join(errs, "; "))
	}
	slog.Info("dedup auto-resolve unmerged", "journal", journalKey,
		"winner", entry.WinnerID, "loser", entry.LoserID, "siblings", len(entry.Siblings))
	return nil
}

// provisionalEntryBookIDs lists every book a provisional journal row's merge
// involved: its Participants when it has them, else its LoserID alone (a row
// written before Participants existed).
func provisionalEntryBookIDs(entry *database.AutoMergeJournalEntry) []string {
	ids := make([]string, 0, len(entry.Participants)+1)
	for _, p := range entry.Participants {
		if p.BookID != "" {
			ids = append(ids, p.BookID)
		}
	}
	if len(ids) == 0 {
		ids = append(ids, entry.LoserID)
	}
	return ids
}

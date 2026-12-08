// file: internal/plugins/dedup/breakdown_backfill_head_test.go
// version: 1.0.0
// guid: 6a33d638-7c78-430b-a930-34a0a2d5aa9f
// last-edited: 2026-12-07

// Package dedup — op dedup.breakdown-backfill.
//
// # Why this op exists
//
// 9,950 of ~10,362 exact-layer pending candidates on prod are pre-T015 rows
// with NO ScoreBreakdown. One data gap disables two tools at once:
//   - Engine.Rescore ("stored signal sets only") explicitly skips
//     nil-breakdown rows, so they can never be re-banded, and
//   - maintenance.dedup-exact-triage classifies every nil-breakdown row as
//     TriageClassUnknown, so the whole backlog lands in the manual-review
//     bucket.
//
// This op recomputes each nil-breakdown PENDING candidate's unified signal set
// and composed score with the engine's EXISTING scorer
// (Engine.ScorePairsForBook → the same collectors + unified.ComposeScore the
// operational scan uses via the shared collectPairSignals helper — no scorer
// fork) and persists it onto the candidate via UpdateCandidateScores, one
// batch per A-group, with one SyncCandidateWrites at the end.
//
// # Deliberate divergences from the operational scan
//
//  1. The work list is the existing pending candidates themselves — no new
//     pairs are ever created, and no lifecycle work (eligibility delete,
//     status change) is performed. Only ScoreBreakdown/Band/FormulaVersion
//     are written; Layer/Similarity/Status are untouched.
//  2. The `Band == ""` below-band skip is BYPASSED: a below-band breakdown is
//     still a breakdown — ANY breakdown beats none for triage/calibration.
//  3. The embedding cosine is NOT recomputable offline (it comes from the
//     stored candidate Similarity, mirroring the scan's embeddingMap). An
//     embedding-layer candidate with a nil Similarity is scored with the
//     remaining signals and the unavailable cosine is recorded in
//     missing_signal_counts.
//
// Pairs that produce zero signals stay reported-but-unscorable — never
// persisted, since an empty breakdown would be indistinguishable from
// "scored, no evidence".
//
// # Band histogram
//
// Both dry-run and apply report a band histogram over the SCORED pairs, plus a
// risk split of the CERTAIN band. The band alone is not the merge gate:
// dedup.auto-resolve additionally requires >=2 distinct kinds from its primary
// allow-list (exact_file, exact_acoustid, isbn_asin, metadata_hash), which
// excludes metadata_fuzzy and the embedding kinds. Since this op is what GIVES
// these pre-T015 rows a Band and a breakdown at all — and a nil breakdown is
// itself an auto-resolve refusal reason — an apply=true run CREATES auto-merge
// eligibility that did not exist, which is what the CERTAIN split is for. The
// distinct-kind count comes from dedup.DistinctAutoResolvePrimaryKinds, the
// same function the eligibility check calls, so the report cannot drift from
// the gate.
//
// SCOPE OF THAT NUMBER — it is the corroboration clause evaluated ALONE, and
// is neither an upper nor a lower bound on eligibility. autoResolveEligible
// refuses independently on active suppressors, implausible audio on either
// side, and conflicting identifiers (all of which would shrink it), and it
// accepts a "0"/"1" row outright when the pair carries a whole-book-signature
// true_dup label (which would grow it). None of those inputs are reachable
// from this op: its entire store surface is ListCandidates +
// UpdateCandidateScores/SyncCandidateWrites, and widening it to tighten a reported number is a
// worse trade than reporting the number with its scope stated.
//
// Note also that the rescore path composes with NIL suppressors
// (rescore.go: ComposeScore(signals, nil, …)), so every breakdown this op
// writes carries an empty Suppressors list. A "certain_with_suppressors"
// counter here would be a structural zero, not a measurement.
//
// That emptiness used to mean the suppressor guard in autoResolveEligible
// passed vacuously on these rows — and, since no production path populates the
// field at all, on every other row too. It no longer does: autoResolveEligible
// now evaluates PairEligibility LIVE against both book records rather than
// trusting the stored list, so a suppressed pair is refused at the gate whether
// or not its breakdown ever recorded the fact. The structural zero here is
// therefore still a true statement about what this op writes, and no longer a
// statement about what auto-resolve can catch.
//
// Dry-run (report only, 10 sample pairs logged) is the default.
// {"apply":true} writes.
package dedup

// breakdownBackfillParams are the JSON parameters accepted by the op.
type breakdownBackfillParams struct {
	// Apply, if true, persists each recomputed breakdown via
	// UpdateCandidateScores. Default false (dry-run) — reports counts and 10
	// sample pairs, writes nothing.
	Apply bool `json:"apply"`
}

// candidateBackfillStore is the narrow store surface the op needs
// (database.EmbeddingStore satisfies it).
//
// The write is UpdateCandidateScores, the guarded bulk write Engine.Rescore
// uses: it re-reads each row under the lock EnqueueManualCandidate holds and
// skips a manual (pinned) row, so a pin that lands after this op listed the
// backlog still keeps the row unscored. The partition below skips manual rows
// on the listed snapshot; that check alone leaves the whole scoring pass as a
// window for a pin.
type candidateBackfillStore interface {
	breakdownBackfillReads
	breakdownBackfillWriter
}

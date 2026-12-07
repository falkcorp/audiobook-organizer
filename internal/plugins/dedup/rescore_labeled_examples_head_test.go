// file: internal/plugins/dedup/rescore_labeled_examples_head_test.go
// version: 1.0.0
// guid: 194ae789-7579-4592-8615-e73493eabdc4
// last-edited: 2026-12-07

// Package dedup — op dedup.rescore-labeled-examples.
//
// # Why this op exists
//
// dedup.calibrate-composite needs >=500 SCORED pairs per class, where a pair is
// "scored" only if its LabeledExample carries a parseable ScoreBreakdown with
// >=1 signal. On prod, 2,069 of 2,303 labeled pairs have no usable breakdown
// anywhere, because:
//   - the operational unified scan drops below-band pairs before persisting
//     (`if composed.Band == "" { continue }`), and not_dup pairs are
//     disproportionately low-scoring, and
//   - labeling a pair not_dup DISMISSES its candidate, so it leaves the pending
//     set and is never re-scored; its LabeledExample keeps a stale/nil
//     ScoreBreakdown forever. Joining back to the candidate recovers nothing
//     because the dismissed candidate is pruned/breakdown-less.
//
// This op recomputes each labeled pair's ScoreBreakdown with the engine's EXISTING
// scorer (Engine.ScorePairsForBook → the same collectors + unified.ComposeScore
// the operational scan uses — no scorer fork) and persists it onto the
// LabeledExample, where calibrate-composite's PRIMARY read looks.
//
// # Two deliberate divergences from the operational scan
//
//  1. The labeled pairs (including dismissed ones, which are in no candidate list)
//     are INJECTED as the work list.
//  2. The `Band == ""` skip is BYPASSED — below-band labeled pairs get their
//     breakdown persisted. Those negatives ARE the calibration signal.
//
// (Pairs that produce zero signals stay reported-but-unscorable — never persisted,
// since a zero-signal breakdown is what the calibrator already treats as missing.)
//
// # Data safety
//
// Persistence is a NARROW read-modify-write: GetLabeledExample → set ONLY Score,
// ScoreBreakdown, Band → UpsertLabeledExample. Label, LabelSource (esp. "human"),
// LabelReason, DecidedAt and every other field are left untouched. If the example
// vanished between listing and writing, the op SKIPS it — it never creates a row.
//
// Dry-run (report only) is the default. {"apply":true} writes.
package dedup

import (
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// rescoreLabeledExamplesParams are the JSON parameters accepted by the op.
type rescoreLabeledExamplesParams struct {
	// Apply, if true, narrow-writes each recomputed ScoreBreakdown onto its
	// LabeledExample. Default false (dry-run) — reports counts, writes nothing.
	Apply bool `json:"apply"`
}

// labeledExampleStore is the narrow store surface the op needs for the
// read-modify-write persist (database.EmbeddingStore satisfies it).
type labeledExampleStore interface {
	ListLabeledExamples(f database.LabeledExampleFilter) ([]database.LabeledExample, error)
	GetLabeledExample(candidateID int64) (*database.LabeledExample, error)
	UpsertLabeledExample(ex database.LabeledExample) error
}

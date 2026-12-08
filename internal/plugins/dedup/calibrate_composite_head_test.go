// file: internal/plugins/dedup/calibrate_composite_head_test.go
// version: 1.0.0
// guid: 0bd495ae-ffb5-4063-9abe-e0415e0c11c0
// last-edited: 2026-12-07

// Package dedup — op dedup.calibrate-composite (INIT-1 T5).
//
// # Why this op exists
//
// The sibling op dedup.calibrate-embedding-thresholds sweeps a SINGLE embedding
// cosine cut-point. Per the 2026-07-08 findings, ~47% of true_dup pairs score
// below cosine 0.98, so no single embedding cut-point can serve the
// high-confidence tier. The composite noisy-OR scorer (unified.ComposeScore) is
// the right calibration surface because it fuses every signal a pair carries.
// This op replays each labeled pair's stored ScoreBreakdown signal set through
// unified.ComposeScore under candidate configs and reports the band thresholds
// (and, advisory-only, per-signal confidence bounds) that hit a target precision.
//
// # Two calibration surfaces, only one of them persistable
//
// unified.ComposeScore reads Signal.Confidence DIRECTLY and ignores the cfg's
// per-kind Min/MaxConfidence. So a config's confidence bounds only affect scoring
// via collector-side CLAMPING. To make a confidence-bound sweep meaningful this op
// re-clamps each primary signal's Confidence to the candidate [Min,Max] before
// composing — faithful to reusing ComposeScore, but note it can only explore the
// clamping regime (tighten a stored confidence, or raise one below a new floor);
// it cannot widen a value the collector already clamped away.
//
// Persistence gap — CLOSED for storage, OPEN for live consumption (INIT-1 T05
// follow-up / TODO item 6, 2026-07-18): config.DedupSignalConfig now has a
// Confidence map[string]DedupKindConfidence field, so a per-kind confidence
// bound survives UpdateConfig's JSON round-trip and a restart (previously it
// had no field and was silently dropped, same failure class as the retired
// flat keys). config.DedupSignalConfig.ScoreConfig
// (internal/config/dedup_score_config.go) folds the persisted map into the
// unified.ScoreConfig the live engine is built from, exactly like the persisted
// bands.
//
// That closes the STORAGE gap, but NOT the reason Round 2 stays advisory:
// unified.ComposeScore reads Signal.Confidence DIRECTLY and does not clamp it
// against cfg.Signals[kind].Min/MaxConfidence — a config's per-kind confidence
// bounds (whether from Viper or now the DB blob) have ZERO effect on live
// scoring. The only thing that reads those bounds today is this op's own
// scoreWithClamp simulation below. Making Round 2 truly "applyable" (routing
// its suggestions through UpdateConfig, and having them actually move
// production scores) requires deciding whether ComposeScore should start
// clamping — a change to the noisy-OR scorer that everything on the
// auto-merge path depends on. That decision is intentionally NOT made in this
// change; see docs/plans/DECISIONS-PENDING.md row 10. Until it lands:
//
//   - Round 1 — band thresholds under BASELINE (production) confidences — is the
//     APPLICABLE recommendation. Its target-met flags accurately predict prod
//     because prod runs baseline confidences + these bands. The apply path uses
//     ONLY these, and the apply gate is computed from the EXACT config being
//     persisted (baseline confidences + recommended bands).
//
// # One config channel (2026-09-02)
//
// The baseline this op sweeps around is p.engine.ScoreConfig() — the config
// the live engine is scoring with RIGHT NOW — not a fresh unified.LoadScoreConfig
// call. And apply does two things, in order: persist the bands through the
// config update service (so they survive a restart), then reload the
// persisted settings into the live engine via Engine.SetScoreConfig (so the
// running process scores on them immediately). Before this, apply only
// persisted: the engine never read the persisted values (nothing called
// SetScoreConfig in production), so a calibration "applied" here changed
// nothing until the next restart — and not even then, because startup fed
// the values into unified package globals the engine also never read.
//   - Round 2 — per-signal confidence bounds — remains ADVISORY only. It is
//     reported so an operator can persist it (via config.yaml or, now, a direct
//     UpdateConfig write to dedup.signals.confidence.<kind>.*), but this op
//     still never writes it itself, never gates the band apply on it, and
//     never contributes to the precision attributed to an applied band.
//
// # Discipline
//
// Dry-run (report only) is the default and only autonomous mode. {"apply":true}
// persists band thresholds via the existing config update service and echoes the
// previous values as the rollback record. Apply fires ONLY when every tunable band
// (CERTAIN, HIGH) met its target under baseline confidences — never partial,
// never target-not-met. Only CERTAIN and HIGH are tunable; MEDIUM/REVIEW are held
// at baseline and only reported.
//
// Usage:
//
//	POST /api/v1/operations/v2  {"def_id":"dedup.calibrate-composite"}
//	POST /api/v1/operations/v2  {"def_id":"dedup.calibrate-composite",
//	                             "params":{"target_precision_certain":0.98,"apply":true}}
package dedup

import (
	"context"
	"log/slog"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
)

// calibrateCompositeParams are the JSON parameters accepted by the op.
type calibrateCompositeParams struct {
	// TargetPrecisionCertain is the precision floor for the CERTAIN band. Default 0.98.
	TargetPrecisionCertain float64 `json:"target_precision_certain"`
	// TargetPrecisionHigh is the precision floor for the HIGH band. Default 0.90.
	TargetPrecisionHigh float64 `json:"target_precision_high"`
	// MinScoredPairs is the per-class fail-closed coverage floor. Default 500.
	MinScoredPairs int `json:"min_scored_pairs"`
	// Apply, when true AND every tunable band met its target under baseline
	// confidences, persists the recommended BAND thresholds. Default false
	// (report only). Operator-gated — never sent autonomously.
	Apply bool `json:"apply"`
}

// headCalibrateComposite is HEAD's reads and writes for the core: the embedding
// store, the live engine and the config Facade.
type headCalibrateComposite struct {
	emb    *database.EmbeddingStore
	engine *dedupengine.Engine
}

func (h headCalibrateComposite) ListLabeledExamples(f database.LabeledExampleFilter) ([]database.LabeledExample, error) {
	return h.emb.ListLabeledExamples(f)
}
func (h headCalibrateComposite) GetCandidateByID(id int64) (*database.DedupCandidate, error) {
	return h.emb.GetCandidateByID(id)
}
func (h headCalibrateComposite) ScoreConfig() unified.ScoreConfig { return h.engine.ScoreConfig() }

// PersistBandThresholds stores the four band mins as one write through the
// config Facade, as the process's own actor (config.MutateChecked). Not
// Facade.Update: Update runs the UpdateHooks, and the dedup plugin's hook
// (dedupScoreHook) would queue a dedup.rescore op of its own; see
// applyBandThresholdsVia.
func (h headCalibrateComposite) PersistBandThresholds(_ context.Context, cfg unified.ScoreConfig) error {
	return config.MutateChecked(func(c *config.Config) {
		c.Dedup.Signals.BandCertainMin = cfg.BandCertainMin
		c.Dedup.Signals.BandHighMin = cfg.BandHighMin
		c.Dedup.Signals.BandMediumMin = cfg.BandMediumMin
		c.Dedup.Signals.BandReviewMin = cfg.BandReviewMin
	})
}
func (h headCalibrateComposite) PersistedScoreConfig() (unified.ScoreConfig, error) {
	return config.Snapshot().Dedup.Signals.ScoreConfig()
}
func (h headCalibrateComposite) ReloadScoreConfig(ctx context.Context, cfg unified.ScoreConfig) (dedupengine.RescoreResult, error) {
	return h.engine.ReloadScoreConfig(ctx, cfg)
}

// applyBandThresholds is the v2 entry to applyBandThresholdsVia: the apply
// over the config Facade and the plugin's live engine.
func (p *Plugin) applyBandThresholds(ctx context.Context, recCfg, prevCfg unified.ScoreConfig, log *slog.Logger) (dedupengine.RescoreResult, error) {
	return applyBandThresholdsVia(ctx, headCalibrateComposite{emb: p.embeddingStore, engine: p.engine}, recCfg, prevCfg, log)
}

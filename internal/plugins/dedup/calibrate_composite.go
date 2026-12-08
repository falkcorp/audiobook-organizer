// file: internal/plugins/dedup/calibrate_composite.go
// version: 1.8.0
// guid: 4c2f7a91-8d3b-4e6a-9f10-5b7c2d1e8a34
// last-edited: 2026-11-18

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
	"encoding/json"
	"fmt"
	"log/slog"
	"runtime"
	"slices"
	"time"

	"github.com/falkcorp/mediacore/tasks"
	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/dataset"
	"github.com/falkcorp/audiobook-organizer/internal/dedup/unified"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

const (
	// defaultTargetPrecisionCertain is the precision floor for the CERTAIN band
	// (auto-merge eligible), matching the embedding op's high default.
	defaultTargetPrecisionCertain = 0.98
	// defaultTargetPrecisionCompositeHigh is the precision floor for the HIGH band.
	defaultTargetPrecisionCompositeHigh = 0.90
	// defaultMinScoredPairs is the per-class fail-closed coverage floor. Below
	// this many scored pairs for EITHER class the op refuses to recommend.
	defaultMinScoredPairs = 500

	// bandSweepSpan / bandSweepStep define the ±span grid (score axis, 0..100)
	// swept coordinate-wise around each band's baseline minimum.
	bandSweepSpan = 10.0
	bandSweepStep = 0.5

	// confSweepSpan / confSweepStep define the ±span grid swept around each
	// per-kind confidence bound in the advisory round.
	confSweepSpan = 0.05
	confSweepStep = 0.01

	// minBandSampleSize is the minimum (true_dup+not_dup) count at/above a band
	// cut-point for that cut-point's precision to be trusted (mirrors the
	// embedding op's minSampleSizeForBestPrecision).
	minBandSampleSize = 5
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

// calibrateCompositeDef returns the OperationDef for dedup.calibrate-composite.
func (p *Plugin) calibrateCompositeDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "dedup.calibrate-composite",
		Preview:     sdk.PreviewSpec{Params: calibrateCompositeParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "dedup",
		DisplayName: "Calibrate composite scorer (report; apply gated)",
		Description: calibrateCompositeHelp,
		// Requeue since 2026-12-07: a restart re-runs it from the start (audited
		// safe to re-run: idempotent or skips finished items), like its native kind.
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  "dedup.calibrate-composite",
		Cancellable:     true,
		Timeout:         30 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runCalibrateComposite,
	}
}

// compositePair is one labeled pair plus the primary+supporting signal set
// recovered from its stored ScoreBreakdown. It is scored under candidate configs.
type compositePair struct {
	trueDup bool // true = true_dup, false = not_dup
	signals []unified.Signal
}

// primaryKinds are the signal kinds that feed the noisy-OR product and whose
// confidence bounds are meaningful to sweep (supporting kinds use boosts only).
var primaryKinds = []unified.SignalKind{
	unified.SigExactFile, unified.SigExactAcoustID, unified.SigISBNASIN,
	unified.SigLSHAcoustID, unified.SigEmbedHigh, unified.SigMetaSrcHash,
	unified.SigMetaFuzzy, unified.SigEmbedMedium,
}

func isPrimaryKind(k unified.SignalKind) bool {
	return slices.Contains(primaryKinds, k)
}

// scoreWithClamp composes a pair's signals under cfg, re-clamping each primary
// signal's Confidence to that kind's [MinConfidence, MaxConfidence] first. This
// replays collector-side clamping so a confidence-bound change actually moves the
// composite score (ComposeScore itself reads Confidence verbatim). Supporting
// signals are passed through unchanged (they contribute boosts, not confidence).
func scoreWithClamp(signals []unified.Signal, cfg unified.ScoreConfig) float64 {
	clamped := make([]unified.Signal, len(signals))
	for i, s := range signals {
		cs := s
		if isPrimaryKind(s.Kind) {
			if kc, ok := cfg.Signals[string(s.Kind)]; ok {
				if cs.Confidence < kc.MinConfidence {
					cs.Confidence = kc.MinConfidence
				}
				if cs.Confidence > kc.MaxConfidence {
					cs.Confidence = kc.MaxConfidence
				}
			}
		}
		clamped[i] = cs
	}
	return unified.ComposeScore(clamped, nil, cfg, [2]string{}).Score
}

// scoreAll returns each pair's composite score under cfg (with clamping).
func scoreAll(pairs []compositePair, cfg unified.ScoreConfig) []float64 {
	scores := make([]float64, len(pairs))
	for i := range pairs {
		scores[i] = scoreWithClamp(pairs[i].signals, cfg)
	}
	return scores
}

// bandStat is the cumulative classifier stat at one band cut-point: everything
// scoring >= Min is treated as a duplicate at that band or higher.
type bandStat struct {
	Min       float64 `json:"min"`
	Precision float64 `json:"precision"`
	Recall    float64 `json:"recall"`
	TP        int     `json:"tp"`
	FP        int     `json:"fp"`
	N         int     `json:"n"` // TP+FP at/above the cut-point
}

// cumulativeBandStat computes precision/recall for the cut-point cutMin over the
// fixed score/label arrays. precision = TP/(TP+FP); recall = TP/totalTrue. A
// cut-point with no pairs at/above it has undefined precision (N==0).
func cumulativeBandStat(scores []float64, pairs []compositePair, cutMin float64, totalTrue int) bandStat {
	tp, fp := 0, 0
	for i := range pairs {
		if scores[i] < cutMin {
			continue
		}
		if pairs[i].trueDup {
			tp++
		} else {
			fp++
		}
	}
	st := bandStat{Min: cutMin, TP: tp, FP: fp, N: tp + fp}
	if tp+fp > 0 {
		st.Precision = float64(tp) / float64(tp+fp)
	}
	if totalTrue > 0 {
		st.Recall = float64(tp) / float64(totalTrue)
	}
	return st
}

// bandRec is the sweep result for one tunable band.
type bandRec struct {
	Met      bool     `json:"met"`
	Baseline bandStat `json:"baseline"` // stat at the baseline band minimum
	Rec      bandStat `json:"rec"`      // stat at the recommended minimum (valid only when Met)
}

// sweepBandParallel evaluates every candidate cut-point in
// [gridLo, gridHi] (step bandSweepStep) IN PARALLEL — each candidate config
// variant is scored on its own goroutine from a bounded pool sized to
// runtime.NumCPU() — and returns the LOWEST cut-point whose precision >=
// targetPrecision (max recall subject to the precision floor) with a trustworthy
// sample size. scores are precomputed once under baseline confidences and shared
// read-only; ComposeScore is pure so the workers share nothing mutable. Each
// worker writes only its own pre-indexed result slot, so the pass is race-clean.
func sweepBandParallel(
	ctx context.Context,
	scores []float64,
	pairs []compositePair,
	totalTrue int,
	gridLo, gridHi, targetPrecision float64,
) (bandRec, error) {
	// Build the ascending candidate grid (lowest first = max recall). Integer
	// stepping (gridLo + i*step) keeps values exact — 0.5 is a power of two, so
	// a recommended min lands precisely on a grid boundary, never 91.4999…
	var cands []float64
	if gridHi >= gridLo {
		steps := int((gridHi-gridLo)/bandSweepStep + 0.5)
		for i := 0; i <= steps; i++ {
			t := gridLo + float64(i)*bandSweepStep
			if t > gridHi+1e-9 {
				break
			}
			cands = append(cands, t)
		}
	}
	stats := make([]bandStat, len(cands))

	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for i := range cands {
		g.Go(func() error {
			select {
			case <-gctx.Done():
				return gctx.Err()
			default:
			}
			stats[i] = cumulativeBandStat(scores, pairs, cands[i], totalTrue)
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return bandRec{}, err
	}

	// First (lowest) candidate meeting the precision floor with enough samples.
	for _, st := range stats {
		if st.N >= minBandSampleSize && st.Precision >= targetPrecision {
			return bandRec{Met: true, Rec: st}, nil
		}
	}
	return bandRec{Met: false}, nil
}

// confSuggestion is one advisory per-kind confidence-bound recommendation.
type confSuggestion struct {
	Kind          string  `json:"kind"`
	Bound         string  `json:"bound"` // "min_confidence" | "max_confidence"
	From          float64 `json:"from"`
	To            float64 `json:"to"`
	CertainRecall float64 `json:"certain_recall_after"`
	HighRecall    float64 `json:"high_recall_after"`
}

// calibrateCompositeKind is rule R3's native kind for dedup.calibrate-composite.
// dedup.label-refinement starts it as a child: in Preview mode with no apply key
// (the dry run), since the native params drop apply and take the mode instead.
const calibrateCompositeKind = tasks.Kind("books.dedup.calibrate-composite")

// calibrateCompositeHelp is HEAD's Description and the native Help (rule R5).
const calibrateCompositeHelp = "Replays each labeled pair's stored ScoreBreakdown signals through " +
	"unified.ComposeScore under coordinate-wise config variants against the " +
	"pair-deduped gold set, and recommends noisy-OR band thresholds hitting a target " +
	"precision. Per-signal confidence bounds are swept ADVISORY-only (no config-blob " +
	"surface). Dry-run by default; apply=true persists dedup.signals.* band thresholds AND reloads them into " +
	"the live engine (no restart) — " +
	"operator-gated, refuses partial/target-not-met recommendations."

// calibrateCompositeStore is the reads the core takes.
type calibrateCompositeStore interface {
	ListLabeledExamples(f database.LabeledExampleFilter) ([]database.LabeledExample, error)
	GetCandidateByID(id int64) (*database.DedupCandidate, error)
}

// calibrateCompositeBaseline is the live engine's score config, read-only: the
// config the sweep runs around.
type calibrateCompositeBaseline interface {
	ScoreConfig() unified.ScoreConfig
}

// calibrateCompositeWriter is the writes the apply path makes, in order: persist
// the bands through the config Facade, read the persisted settings back as a
// score config, and reload that into the live engine (re-banding the stored
// candidates).
type calibrateCompositeWriter interface {
	PersistBandThresholds(ctx context.Context, cfg unified.ScoreConfig) error
	PersistedScoreConfig() (unified.ScoreConfig, error)
	ReloadScoreConfig(ctx context.Context, cfg unified.ScoreConfig) (dedupengine.RescoreResult, error)
}

// calibrateCompositeEnv is what the core takes from its shell. Live is HEAD's
// apply=true; a dry run never calls Writer, which may then be nil.
type calibrateCompositeEnv struct {
	kindEnv
	Store    calibrateCompositeStore
	Baseline calibrateCompositeBaseline
	Writer   calibrateCompositeWriter
}

// calibrateCompositeNativeParams are the native run's parameters: HEAD's, minus
// apply (the run's mode is the dry/apply switch).
type calibrateCompositeNativeParams struct {
	TargetPrecisionCertain float64 `json:"target_precision_certain"`
	TargetPrecisionHigh    float64 `json:"target_precision_high"`
	MinScoredPairs         int     `json:"min_scored_pairs"`
}

// calibrateCompositeResult is the native run's result. HEAD stored none.
type calibrateCompositeResult struct {
	// Status is "insufficient-coverage", "dry-run", "refused" (apply requested,
	// a target not met) or "applied".
	Status             string `json:"status"`
	ScoredTrueDup      int    `json:"scored_true_dup"`
	ScoredNotDup       int    `json:"scored_not_dup"`
	SkippedNoBreakdown int    `json:"skipped_no_breakdown"`
	AllTargetsMet      bool   `json:"all_targets_met"`
	Applied            bool   `json:"applied"`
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

// calibrateCompositeCore is the body of runCalibrateComposite, shared by both
// shells. Dry-run reports; Live (operator-gated, all tunable bands met)
// persists band thresholds only.
//
// The two sweeps below (sweepBandParallel, sweepConfidenceAdvisory) are bounded
// errgroup pools over a small in-memory grid (tens of cut-points or variants),
// each worker scoring the shared read-only pair slice: pure compute with no
// per-item store call, so they stay as they were rather than moving onto the
// run's item pool.
func calibrateCompositeCore(ctx context.Context, env calibrateCompositeEnv, params calibrateCompositeNativeParams) (calibrateCompositeResult, error) {
	targetCertain := params.TargetPrecisionCertain
	if targetCertain <= 0 {
		targetCertain = defaultTargetPrecisionCertain
	}
	targetHigh := params.TargetPrecisionHigh
	if targetHigh <= 0 {
		targetHigh = defaultTargetPrecisionCompositeHigh
	}
	minScored := params.MinScoredPairs
	if minScored <= 0 {
		minScored = defaultMinScoredPairs
	}

	log := env.Logger
	var res calibrateCompositeResult
	log.Info("calibrate-composite start",
		"apply", env.Live,
		"target_precision_certain", targetCertain,
		"target_precision_high", targetHigh,
		"min_scored_pairs", minScored)

	// --- Load labeled examples (both classes) ---
	env.Progress(0, 4, "Loading labeled examples…")
	trueDup, err := env.Store.ListLabeledExamples(database.LabeledExampleFilter{Label: "true_dup", Limit: 1_000_000})
	if err != nil {
		return calibrateCompositeResult{}, fmt.Errorf("list true_dup examples: %w", err)
	}
	notDup, err := env.Store.ListLabeledExamples(database.LabeledExampleFilter{Label: "not_dup", Limit: 1_000_000})
	if err != nil {
		return calibrateCompositeResult{}, fmt.Errorf("list not_dup examples: %w", err)
	}
	if env.Canceled() {
		return calibrateCompositeResult{}, context.Canceled
	}
	select {
	case <-ctx.Done():
		return calibrateCompositeResult{}, ctx.Err()
	default:
	}

	examples := make([]database.LabeledExample, 0, len(trueDup)+len(notDup))
	examples = append(examples, trueDup...)
	examples = append(examples, notDup...)

	// --- Collapse to one row per canonical pair, then recover signals ---
	env.Progress(1, 4, "Collapsing to unique pairs + parsing breakdowns…")
	rowsIn := len(examples)
	deduped := dataset.DedupeByPair(examples)
	pairsOut := len(deduped)

	var pairs []compositePair
	var scoredTrue, scoredNot, skippedNoBreakdown, skippedLabel, joinedFromCandidate int
	for i := range deduped {
		ex := deduped[i]
		switch ex.Label {
		case "true_dup", "not_dup":
			// keep
		default:
			skippedLabel++ // unsure / unlabeled / unknown
			continue
		}
		sigs, ok := parseBreakdownSignals(ex.ScoreBreakdown)
		if !ok {
			// The labeled example holds a stale nil/empty breakdown snapshot. The
			// example's ScoreBreakdown is, by construction, a COPY taken from the
			// candidate at label-write time (dataset.BuildExample), but a later
			// full-scan updates the CANDIDATE record's breakdown in-place WITHOUT
			// re-snapshotting the example for already-existing pairs
			// (engine.upsertCandidateWithLiveLabel re-captures only brand-new pairs),
			// and dataset-backfill re-snapshots only PENDING candidates — so a
			// dismissed not_dup example keeps its stale snapshot forever. Recover the
			// breakdown by JOINING to the candidate record by CandidateID. This reads
			// data of the IDENTICAL kind as the examples that already parse (same
			// *unified.UnifiedDedupScore the collectors persisted), so it introduces no
			// heterogeneity and no scorer fork — it is a pure read-mismatch repair.
			sigs, ok = candidateBreakdownSignalsVia(env.Store, ex.CandidateID)
			if ok {
				joinedFromCandidate++
			}
		}
		if !ok {
			// nil / unparseable / empty-signal breakdown on BOTH the example and its
			// candidate — counted, NEVER scored as zero (a zero score would poison
			// the not_dup precision math).
			skippedNoBreakdown++
			continue
		}
		cp := compositePair{trueDup: ex.Label == "true_dup", signals: sigs}
		pairs = append(pairs, cp)
		if cp.trueDup {
			scoredTrue++
		} else {
			scoredNot++
		}
	}

	log.Info("calibrate-composite coverage",
		"rows_in", rowsIn, "pairs_out", pairsOut,
		"scored_true_dup", scoredTrue, "scored_not_dup", scoredNot,
		"joined_from_candidate", joinedFromCandidate,
		"skipped_no_breakdown", skippedNoBreakdown, "skipped_label", skippedLabel)

	// --- Fail-closed coverage floor ---
	if scoredTrue < minScored || scoredNot < minScored {
		log.Info("calibrate-composite report",
			"status", "insufficient-coverage",
			"rows_in", rowsIn, "pairs_out", pairsOut,
			"scored_true_dup", scoredTrue, "scored_not_dup", scoredNot,
			"joined_from_candidate", joinedFromCandidate,
			"skipped_no_breakdown", skippedNoBreakdown,
			"min_scored_pairs", minScored)
		env.Progress(4, 4, fmt.Sprintf(
			"insufficient-coverage — scored true_dup=%d not_dup=%d < min %d; recommending nothing.",
			scoredTrue, scoredNot, minScored))
		res.Status = "insufficient-coverage"
		return res, nil
	}

	// --- Baseline config: what the live engine is scoring with right now ---
	// (a Clone — the sweep's variants never touch live scoring).
	baseCfg := env.Baseline.ScoreConfig()
	totalTrue := scoredTrue

	// Baseline scores under production confidences — computed ONCE and shared
	// read-only across the parallel band sweep.
	env.Progress(2, 4, "Scoring pairs at baseline + sweeping bands…")
	baseScores := scoreAll(pairs, baseCfg)

	baselineCertain := cumulativeBandStat(baseScores, pairs, baseCfg.BandCertainMin, totalTrue)
	baselineHigh := cumulativeBandStat(baseScores, pairs, baseCfg.BandHighMin, totalTrue)
	baselineMedium := cumulativeBandStat(baseScores, pairs, baseCfg.BandMediumMin, totalTrue)
	baselineReview := cumulativeBandStat(baseScores, pairs, baseCfg.BandReviewMin, totalTrue)

	// --- Round 1: band-threshold sweep (APPLICABLE) ---
	// Sweep HIGH first, then constrain CERTAIN's grid to sit STRICTLY above the
	// recommended HIGH min. This bakes strict CERTAIN > HIGH > MEDIUM > REVIEW
	// ordering into the search space rather than dropping a valid recommendation
	// after the fact, so a cleanly separable set (both bands want the same cut)
	// yields certain = high + one step, not a suppressed pair.
	highLo := maxf(0, baseCfg.BandHighMin-bandSweepSpan)
	if lo := baseCfg.BandMediumMin + bandSweepStep; lo > highLo {
		highLo = lo
	}
	highHi := minf(baseCfg.BandCertainMin-bandSweepStep, baseCfg.BandHighMin+bandSweepSpan)
	highRec, err := sweepBandParallel(ctx, baseScores, pairs, totalTrue, highLo, highHi, targetHigh)
	if err != nil {
		return calibrateCompositeResult{}, err
	}
	highRec.Baseline = baselineHigh

	certainLo := maxf(0, baseCfg.BandCertainMin-bandSweepSpan)
	if lo := baseCfg.BandHighMin + bandSweepStep; lo > certainLo {
		certainLo = lo
	}
	// If HIGH moved, CERTAIN must clear the NEW high min, not just the baseline.
	if highRec.Met {
		if lo := highRec.Rec.Min + bandSweepStep; lo > certainLo {
			certainLo = lo
		}
	}
	certainHi := minf(100, baseCfg.BandCertainMin+bandSweepSpan)
	certainRec, err := sweepBandParallel(ctx, baseScores, pairs, totalTrue, certainLo, certainHi, targetCertain)
	if err != nil {
		return calibrateCompositeResult{}, err
	}
	certainRec.Baseline = baselineCertain

	// Defensive final ordering assertion — the constrained grid above makes this
	// unreachable, but never emit a non-monotonic band config.
	orderingConflict := false
	if certainRec.Met && highRec.Met && certainRec.Rec.Min <= highRec.Rec.Min {
		orderingConflict = true
		log.Warn("calibrate-composite: band ordering conflict — certain<=high recommendation, not applicable",
			"certain_min", certainRec.Rec.Min, "high_min", highRec.Rec.Min)
	}

	// --- Round 2: per-kind confidence-bound sweep (ADVISORY only) ---
	// Evaluated against the round-1 recommended band thresholds (or baseline when
	// a band was not met). Never persisted; never gates the band apply.
	certainBandForConf := recOrBaselineMin(certainRec, baseCfg.BandCertainMin)
	highBandForConf := recOrBaselineMin(highRec, baseCfg.BandHighMin)
	env.Progress(3, 4, "Sweeping per-kind confidence bounds (advisory)…")
	confSuggestions, err := sweepConfidenceAdvisory(
		ctx, pairs, baseCfg, totalTrue,
		certainBandForConf, targetCertain, highBandForConf, targetHigh)
	if err != nil {
		return calibrateCompositeResult{}, err
	}

	// --- Recommended config being considered for APPLY: baseline confidences +
	// recommended bands (this is exactly what prod would run) ---
	recCfg := baseCfg.Clone()
	if certainRec.Met && !orderingConflict {
		recCfg.BandCertainMin = certainRec.Rec.Min
	}
	if highRec.Met && !orderingConflict {
		recCfg.BandHighMin = highRec.Rec.Min
	}

	// The apply gate: every TUNABLE band met its target under baseline confidences,
	// and no ordering conflict. Computed from the exact config being persisted.
	allTargetsMet := certainRec.Met && highRec.Met && !orderingConflict

	baselineJSON, _ := json.Marshal(baseCfg)
	recJSON, _ := json.Marshal(recCfg)

	res.ScoredTrueDup, res.ScoredNotDup, res.SkippedNoBreakdown = scoredTrue, scoredNot, skippedNoBreakdown
	res.AllTargetsMet = allTargetsMet

	// --- Report ---
	fields := []any{
		"status", "ok",
		"rows_in", rowsIn,
		"pairs_out", pairsOut,
		"scored_true_dup", scoredTrue,
		"scored_not_dup", scoredNot,
		"joined_from_candidate", joinedFromCandidate,
		"skipped_no_breakdown", skippedNoBreakdown,
		"target_precision_certain", targetCertain,
		"target_precision_high", targetHigh,
		"baseline_certain_min", baseCfg.BandCertainMin,
		"baseline_certain_precision", baselineCertain.Precision,
		"baseline_certain_recall", baselineCertain.Recall,
		"baseline_certain_n", baselineCertain.N,
		"baseline_high_min", baseCfg.BandHighMin,
		"baseline_high_precision", baselineHigh.Precision,
		"baseline_high_recall", baselineHigh.Recall,
		"baseline_high_n", baselineHigh.N,
		"baseline_medium_precision", baselineMedium.Precision,
		"baseline_medium_recall", baselineMedium.Recall,
		"baseline_medium_n", baselineMedium.N,
		"baseline_review_precision", baselineReview.Precision,
		"baseline_review_recall", baselineReview.Recall,
		"baseline_review_n", baselineReview.N,
		"certain_target_met", certainRec.Met && !orderingConflict,
		"high_target_met", highRec.Met && !orderingConflict,
		"band_ordering_conflict", orderingConflict,
		"all_targets_met", allTargetsMet,
		"baseline_config_json", string(baselineJSON),
		"recommended_config_json", string(recJSON),
		"advisory_confidence_suggestions", len(confSuggestions),
	}
	if certainRec.Met && !orderingConflict {
		fields = append(fields,
			"recommended_certain_min", certainRec.Rec.Min,
			"recommended_certain_precision", certainRec.Rec.Precision,
			"recommended_certain_recall", certainRec.Rec.Recall,
			"recommended_certain_n", certainRec.Rec.N)
	} else {
		fields = append(fields, "certain_target_not_met", true)
	}
	if highRec.Met && !orderingConflict {
		fields = append(fields,
			"recommended_high_min", highRec.Rec.Min,
			"recommended_high_precision", highRec.Rec.Precision,
			"recommended_high_recall", highRec.Rec.Recall,
			"recommended_high_n", highRec.Rec.N)
	} else {
		fields = append(fields, "high_target_not_met", true)
	}
	log.Info("calibrate-composite report", fields...)
	for _, s := range confSuggestions {
		log.Info("calibrate-composite advisory confidence suggestion (config.yaml edit only, NOT applied)",
			"kind", s.Kind, "bound", s.Bound, "from", s.From, "to", s.To,
			"certain_recall_after", s.CertainRecall, "high_recall_after", s.HighRecall)
	}

	summary := fmt.Sprintf(
		"scored_true=%d scored_not=%d skipped_no_breakdown=%d certain=%s high=%s advisory_conf=%d",
		scoredTrue, scoredNot, skippedNoBreakdown,
		describeBandRec(certainRec, orderingConflict), describeBandRec(highRec, orderingConflict), len(confSuggestions))

	// --- Apply path (operator-gated; bands only; all tunable targets met) ---
	if !env.Live {
		env.Progress(4, 4, "Dry-run — "+summary+
			". Bands are report-only until apply=true (operator-gated); confidence suggestions require a config.yaml edit.")
		log.Info("calibrate-composite: dry-run only; nothing written")
		res.Status = "dry-run"
		return res, nil
	}
	if !allTargetsMet {
		log.Warn("calibrate-composite: apply requested but not every tunable band met its target — writing nothing",
			"certain_met", certainRec.Met, "high_met", highRec.Met, "ordering_conflict", orderingConflict)
		env.Progress(4, 4, "Apply requested but target(s) not met — refused, nothing written. "+summary)
		res.Status = "refused"
		return res, nil
	}

	rescore, err := applyBandThresholdsVia(ctx, env.Writer, recCfg, baseCfg, log)
	if err != nil {
		return calibrateCompositeResult{}, err
	}
	env.Progress(4, 4, fmt.Sprintf(
		"Applied band thresholds certain=%.2f high=%.2f (previous certain=%.2f high=%.2f — rollback record); live engine reloaded and stored candidates re-banded (inspected=%d changed=%d skipped_no_breakdown=%d). %s",
		recCfg.BandCertainMin, recCfg.BandHighMin, baseCfg.BandCertainMin, baseCfg.BandHighMin,
		rescore.Inspected, rescore.Changed, rescore.Skipped, summary))
	res.Status, res.Applied = "applied", true
	return res, nil
}

// runCalibrateComposite is the v2 shell: HEAD's Run (nil checks, params) over
// calibrateCompositeCore. dedup.label-refinement starts it as a child.
func (p *Plugin) runCalibrateComposite(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	// The baseline is the LIVE engine's config and apply reloads into it, so
	// there is nothing meaningful this op can do without one. Register only
	// registers ops when p.engine != nil, so this guards direct callers.
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available; calibrate-composite sweeps around and reloads the live engine's score config")
	}

	var params calibrateCompositeParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	h := headCalibrateComposite{emb: p.embeddingStore, engine: p.engine}
	_, err := calibrateCompositeCore(ctx, calibrateCompositeEnv{
		kindEnv: headEnv(reporter, params.Apply), Store: h, Baseline: h, Writer: h,
	}, calibrateCompositeNativeParams{
		TargetPrecisionCertain: params.TargetPrecisionCertain,
		TargetPrecisionHigh:    params.TargetPrecisionHigh,
		MinScoredPairs:         params.MinScoredPairs,
	})
	return err
}

// applyBandThresholds validates, persists and LIVE-LOADS the recommended band
// thresholds, in that order:
//
//  1. recCfg.Validate() — refuse before anything is written. UpdateConfig
//     validates the ladder again before persisting (review-round H1), so this
//     is belt-and-braces; it exists so a sweep that produced an unordered or
//     out-of-range recommendation fails with a message naming THIS op's
//     output rather than a generic "invalid configuration" from the config
//     layer. (Review-round M4.)
//  2. PersistBandThresholds — one write of dedup.signals.* through the config
//     Facade. All four band mins are written (recommended for tunable bands,
//     baseline for held ones) so the persisted config stays internally
//     ordered; the previous values are logged as the rollback record.
//  3. Engine.ReloadScoreConfig — swaps the live ladder AND re-bands every
//     stored pending candidate under it (review-round H3). AutoResolveCertain
//     reads the STORED band, so without the rescore the rows would keep
//     auto-resolving on the previous ladder.
//
// WHY config.MutateChecked rather than Facade.Update: Update runs the
// Facade's UpdateHooks, and the dedup plugin's hook (dedupScoreHook) would
// perform step 3 itself, but by QUEUEING a dedup.rescore op, whose counts this
// op could not report and whose ConcurrencyKey it would then be queued behind.
// MutateChecked runs no hooks, so the re-band stays inline, under the op's own
// ctx and reporter, and the whole backlog is not re-banded twice.
//
// Returns the RescoreResult so the caller can report how many rows moved.
func applyBandThresholdsVia(ctx context.Context, w calibrateCompositeWriter, recCfg, prevCfg unified.ScoreConfig, log *slog.Logger) (dedupengine.RescoreResult, error) {
	if err := recCfg.Validate(); err != nil {
		return dedupengine.RescoreResult{}, fmt.Errorf("calibrate-composite APPLY refused: the recommended ladder certain=%.2f high=%.2f medium=%.2f review=%.2f is not a valid score config, nothing written: %w",
			recCfg.BandCertainMin, recCfg.BandHighMin, recCfg.BandMediumMin, recCfg.BandReviewMin, err)
	}
	log.Info("calibrate-composite APPLY: persisting band thresholds",
		"new_certain_min", recCfg.BandCertainMin, "new_high_min", recCfg.BandHighMin,
		"new_medium_min", recCfg.BandMediumMin, "new_review_min", recCfg.BandReviewMin,
		"previous_certain_min", prevCfg.BandCertainMin, "previous_high_min", prevCfg.BandHighMin,
		"previous_medium_min", prevCfg.BandMediumMin, "previous_review_min", prevCfg.BandReviewMin,
		"rollback", "re-run apply with the previous_* values to restore")

	if err := w.PersistBandThresholds(ctx, recCfg); err != nil {
		return dedupengine.RescoreResult{}, fmt.Errorf("persist band thresholds: %w", err)
	}
	log.Info("calibrate-composite APPLY: band thresholds persisted (survives restart through the config store)")

	// Reload the PERSISTED settings into the live engine — the same
	// conversion registry_wire.go uses at startup, read back from the config
	// the write above just changed, so "what the store holds" and "what the
	// engine scores with" cannot drift. An error here is loud on purpose:
	// the bands are on disk but the running engine (and/or the stored
	// candidate rows) are still on the old ones. A restart would pick the
	// persisted ladder up for the ENGINE, but never re-bands the rows —
	// only dedup.rescore does that — so the message says both.
	liveCfg, err := w.PersistedScoreConfig()
	if err != nil {
		return dedupengine.RescoreResult{}, fmt.Errorf("band thresholds persisted but converting the persisted settings back into a score config failed — the live engine and the stored candidate bands are still on the previous ladder; fix the persisted dedup.signals via PUT /api/v1/config, then "+dedupengine.RescoreRemedy+": %w", err)
	}
	res, err := w.ReloadScoreConfig(ctx, liveCfg)
	if err != nil {
		return res, fmt.Errorf("band thresholds persisted but loading them into the live engine / re-banding stored candidates failed — "+dedupengine.RescoreRemedy+" to finish re-banding (a restart alone reloads the engine but leaves the stored bands stale): %w", err)
	}
	log.Info("calibrate-composite APPLY: live engine reloaded and stored candidates re-banded",
		"certain_min", liveCfg.BandCertainMin, "high_min", liveCfg.BandHighMin,
		"medium_min", liveCfg.BandMediumMin, "review_min", liveCfg.BandReviewMin,
		"inspected", res.Inspected, "changed", res.Changed, "skipped_no_breakdown", res.Skipped,
		"band_deltas", res.BandDeltas)
	return res, nil
}

// applyBandThresholds is the v2 entry to applyBandThresholdsVia: the apply
// over the config Facade and the plugin's live engine.
func (p *Plugin) applyBandThresholds(ctx context.Context, recCfg, prevCfg unified.ScoreConfig, log *slog.Logger) (dedupengine.RescoreResult, error) {
	return applyBandThresholdsVia(ctx, headCalibrateComposite{emb: p.embeddingStore, engine: p.engine}, recCfg, prevCfg, log)
}

// recOrBaselineMin returns the recommended band minimum when met, else the baseline.
func recOrBaselineMin(r bandRec, baseline float64) float64 {
	if r.Met {
		return r.Rec.Min
	}
	return baseline
}

func describeBandRec(r bandRec, orderingConflict bool) string {
	if !r.Met || orderingConflict {
		return "target-not-met"
	}
	return fmt.Sprintf("min=%.2f(p=%.3f,r=%.3f)", r.Rec.Min, r.Rec.Precision, r.Rec.Recall)
}

// candidateBreakdownSignals recovers a labeled pair's signal set by JOINING to
// its candidate record's persisted ScoreBreakdown. It is the fallback for a
// labeled example whose own ScoreBreakdown snapshot is stale (nil/empty) while
// the candidate — updated in-place by a later full-scan — carries a fresh one.
// Strictly READ-ONLY: GetCandidateByID is a point read and this never writes.
// Returns ok=false for a zero/missing CandidateID, a read/unmarshal error, an
// absent candidate, or a candidate whose breakdown carries no signals — every
// un-scorable case is skipped+counted upstream, never treated as a zero score.
func candidateBreakdownSignalsVia(store calibrateCompositeStore, candidateID int64) ([]unified.Signal, bool) {
	if candidateID == 0 || store == nil {
		return nil, false
	}
	cand, err := store.GetCandidateByID(candidateID)
	if err != nil || cand == nil || cand.ScoreBreakdown == nil {
		return nil, false
	}
	// A provenance-only breakdown (an exact rule's record of why the row
	// exists) is not a score; fitting it would feed a labeled pair in at 0.
	if len(cand.ScoreBreakdown.Signals) == 0 || cand.ScoreBreakdown.IsProvenanceOnly() {
		return nil, false
	}
	return cand.ScoreBreakdown.Signals, true
}

// parseBreakdownSignals recovers the signal set from a stored ScoreBreakdown JSON
// snapshot. Returns ok=false for nil/empty/unparseable payloads OR a parsed
// breakdown carrying no signals (both are un-scorable and must be skipped+counted,
// never treated as a zero score).
func parseBreakdownSignals(raw json.RawMessage) ([]unified.Signal, bool) {
	if len(raw) == 0 {
		return nil, false
	}
	var uds unified.UnifiedDedupScore
	if err := json.Unmarshal(raw, &uds); err != nil {
		return nil, false
	}
	if len(uds.Signals) == 0 || uds.IsProvenanceOnly() {
		return nil, false
	}
	return uds.Signals, true
}

// sweepConfidenceAdvisory sweeps each primary kind's MinConfidence and
// MaxConfidence over a ±confSweepSpan grid (coordinate-wise, one bound at a time)
// and records any change that IMPROVES total target-band recall without dropping
// either met target below its precision floor. Advisory only — the returned
// suggestions are reported for a manual config.yaml edit and are never persisted.
//
// Each candidate config variant re-scores the whole pair slice, so the OUTER
// variant loop is sharded across a bounded pool sized to runtime.NumCPU(); every
// worker writes only its own pre-indexed slot (race-clean) and ComposeScore is
// pure so nothing mutable is shared.
func sweepConfidenceAdvisory(
	ctx context.Context,
	pairs []compositePair,
	baseCfg unified.ScoreConfig,
	totalTrue int,
	certainMin, targetCertain, highMin, targetHigh float64,
) ([]confSuggestion, error) {
	// Which targets are met at baseline confidences — a suggestion must not break these.
	baseScores := scoreAll(pairs, baseCfg)
	baseCertain := cumulativeBandStat(baseScores, pairs, certainMin, totalTrue)
	baseHigh := cumulativeBandStat(baseScores, pairs, highMin, totalTrue)
	certainMetBase := baseCertain.N >= minBandSampleSize && baseCertain.Precision >= targetCertain
	highMetBase := baseHigh.N >= minBandSampleSize && baseHigh.Precision >= targetHigh
	baseObjective := baseCertain.Recall + baseHigh.Recall

	working := baseCfg.Clone()
	var suggestions []confSuggestion

	type variant struct {
		kind  unified.SignalKind
		bound string
		value float64
	}

	for _, kind := range primaryKinds {
		kc, ok := working.Signals[string(kind)]
		if !ok {
			continue
		}
		for _, bound := range []string{"min_confidence", "max_confidence"} {
			base := kc.MinConfidence
			if bound == "max_confidence" {
				base = kc.MaxConfidence
			}
			// Build candidate values around the current bound value.
			var variants []variant
			for d := -confSweepSpan; d <= confSweepSpan+1e-9; d += confSweepStep {
				v := clampUnit(base + d)
				variants = append(variants, variant{kind: kind, bound: bound, value: v})
			}

			results := make([]struct {
				certain, high bandStat
				valid         bool
				value         float64
			}, len(variants))

			g, gctx := errgroup.WithContext(ctx)
			g.SetLimit(runtime.NumCPU())
			for i := range variants {
				g.Go(func() error {
					select {
					case <-gctx.Done():
						return gctx.Err()
					default:
					}
					cand := working.Clone()
					ck := cand.Signals[string(kind)]
					if variants[i].bound == "min_confidence" {
						ck.MinConfidence = variants[i].value
					} else {
						ck.MaxConfidence = variants[i].value
					}
					// Keep min<=max; an invalid combination is skipped, not scored.
					if ck.MinConfidence > ck.MaxConfidence {
						results[i].valid = false
						return nil
					}
					cand.Signals[string(kind)] = ck
					sc := scoreAll(pairs, cand)
					results[i].certain = cumulativeBandStat(sc, pairs, certainMin, totalTrue)
					results[i].high = cumulativeBandStat(sc, pairs, highMin, totalTrue)
					results[i].valid = true
					results[i].value = variants[i].value
					return nil
				})
			}
			if err := g.Wait(); err != nil {
				return nil, err
			}

			// Pick the variant maximizing total target-band recall subject to
			// every baseline-met target staying met (anti-over-suppression).
			bestObjective := baseObjective
			bestIdx := -1
			for i, r := range results {
				if !r.valid {
					continue
				}
				if certainMetBase && !(r.certain.N >= minBandSampleSize && r.certain.Precision >= targetCertain) {
					continue
				}
				if highMetBase && !(r.high.N >= minBandSampleSize && r.high.Precision >= targetHigh) {
					continue
				}
				obj := r.certain.Recall + r.high.Recall
				if obj > bestObjective+1e-9 {
					bestObjective = obj
					bestIdx = i
				}
			}
			if bestIdx >= 0 {
				chosen := results[bestIdx]
				suggestions = append(suggestions, confSuggestion{
					Kind: string(kind), Bound: bound, From: base, To: chosen.value,
					CertainRecall: chosen.certain.Recall, HighRecall: chosen.high.Recall,
				})
				// Adopt into the working cfg so later coordinates compound (advisory only).
				wk := working.Signals[string(kind)]
				if bound == "min_confidence" {
					wk.MinConfidence = chosen.value
				} else {
					wk.MaxConfidence = chosen.value
				}
				working.Signals[string(kind)] = wk
				kc = wk
				baseObjective = bestObjective
			}
		}
	}
	return suggestions, nil
}

func clampUnit(v float64) float64 {
	if v < 0.0001 {
		return 0.0001
	}
	if v > 1 {
		return 1
	}
	return v
}

func maxf(a, b float64) float64 {
	if a > b {
		return a
	}
	return b
}

func minf(a, b float64) float64 {
	if a < b {
		return a
	}
	return b
}

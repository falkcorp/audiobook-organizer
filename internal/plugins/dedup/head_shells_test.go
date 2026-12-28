// file: internal/plugins/dedup/head_shells_test.go
// guid: 1a7c3e95-8b24-4f6d-9e01-c5b2d8f4a637

package dedup

// HEAD's v2 op shells for this plugin, kept as test fixtures only. The tasks
// flip (F5-18) runs these ops as native kinds (kinds*.go); step 4b deleted the
// production defs, run functions and registry registration, and moved them
// here (as test-only methods on Plugin) so the parity tests keep comparing
// each native kind with the HEAD shell it came from. Step 4c (engine removal)
// deletes HEAD's registry, converts these tests off it and drops the Plugin
// fields only these shells read.

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"log/slog"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"

	"github.com/falkcorp/audiobook-organizer/internal/operations/runcap"
	"github.com/falkcorp/audiobook-organizer/internal/operations/state"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/childop"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headparams"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// opStarter starts another op, for the shells that start children.
type opStarter interface {
	EnqueueOp(ctx context.Context, defID string, params any, opts ...headops.EnqueueOption) (string, error)
}

// chainPlugin is the Plugin of the shells that start other ops: with where they
// start them and where they read the started ops' rows.
type chainPlugin struct {
	*Plugin
	registry opStarter
	opStatus opStatusReader
	// runAllPollInterval and rescorePreviewFn replace the poll cadence and
	// Engine.Rescore(apply=false); zero/nil keep them.
	runAllPollInterval time.Duration
	rescorePreviewFn   func(context.Context) (dedupengine.RescoreResult, error)
}

// opStatusReader reads a started op's row.
type opStatusReader interface {
	GetOperationV2(id string) (*database.OperationV2Row, error)
}

// autoResolveDef defines the dedup.auto-resolve operation: the Tier-1 (Band
// CERTAIN) confidence-tiered auto-merge pass from the 02-dedup consultancy
// design. It is dry-run by default and — for apply=true — gated behind the
// dedup.auto_resolve_enabled kill switch and a max_merges cap. See
// dedup.Engine.AutoResolveCertain for the eligibility rules and safety rails.
func (p *Plugin) autoResolveDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.auto-resolve",
		Preview: previewtest.PreviewSpec{Params: autoResolveParams{}},
		Timeout: 30 * time.Minute,
		Run:     p.runAutoResolve,
	}
}

// runAutoResolve is the v2 shell: HEAD's Run over autoResolveCore.
func (p *Plugin) runAutoResolve(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	// A resume carries the merges already spent as headparams.ParamKey (the
	// registry merges the checkpoint into params); it is not an op param.
	applied, raw, err := headparams.TakeRunCap(raw)
	if err != nil {
		return fmt.Errorf("parse auto-resolve params: %w", err)
	}
	var params autoResolveParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("parse auto-resolve params: %w", err)
		}
	}
	_, err = autoResolveCore(ctx, autoResolveEnv{
		kindEnv:   headEnv(reporter, params.Apply),
		Engine:    p.engine,
		MaxMerges: params.MaxMerges,
		SampleCap: params.SampleCap,
		Enabled:   config.AppConfig.Dedup.AutoResolveEnabled,
		Resume:    runcap.Resume{Applied: applied, Save: reporter.Checkpoint},
	})
	return err
}

func (p *Plugin) bookSignatureScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.book-signature-scan",
		Timeout: 120 * time.Minute,
		Run:     p.runBookSignatureScan,
	}
}

// runBookSignatureScan is the v2 shell: HEAD's Run over bookSignatureScanCore.
func (p *Plugin) runBookSignatureScan(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	_, err := bookSignatureScanCore(ctx, bookSignatureScanEnv{
		kindEnv: headEnv(reporter, true),
		Engine:  p.engine,
		Store:   headScoringReads{store: p.store, emb: p.embeddingStore},
	})
	return err
}

// bookfileSegDropDef returns the OperationDef for dedup.bookfile-seg-drop.
func (p *Plugin) bookfileSegDropDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.bookfile-seg-drop",
		Preview: previewtest.PreviewSpec{Params: bookfileSegDropParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runBookfileSegDrop,
	}
}

// runBookfileSegDrop is the v2 shell: HEAD's Run (capability resolution, params)
// over bookfileSegDropCore.
func (p *Plugin) runBookfileSegDrop(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	// Resolve the narrow interface through any decorator chain — only
	// *PebbleStore satisfies it, and the registry hands this plugin the server's
	// search-indexing decorator, which embeds database.Store and so cannot
	// satisfy a capability that lives outside it. A bare p.store.(T) assertion
	// fails through that decorator.
	sweepStore, ok := database.AsCapability[BookfileSegDropStore](p.store)
	if !ok {
		return fmt.Errorf("store does not implement BookfileSegDropStore (PebbleDB required)")
	}

	// Parse params.
	var params bookfileSegDropParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}

	h := headBookfileSegDrop{s: sweepStore}
	_, err := bookfileSegDropCore(ctx, bookfileSegDropEnv{kindEnv: headEnv(reporter, params.Apply), Store: h, Writer: h})
	return err
}

// breakdownBackfillDef returns the OperationDef for dedup.breakdown-backfill.
func (p *Plugin) breakdownBackfillDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.breakdown-backfill",
		Preview: previewtest.PreviewSpec{Params: breakdownBackfillParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runBreakdownBackfill,
	}
}

// runBreakdownBackfill wires the plugin's engine + store into the testable
// runner.
func (p *Plugin) runBreakdownBackfill(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	return runBreakdownBackfillWith(ctx, p.engine, p.embeddingStore, rawParams, reporter)
}

// buildCandidateStatusIndexDef returns the OperationDef for the
// dedup.build-candidate-status-index op (INIT-2 T4).
func (p *Plugin) buildCandidateStatusIndexDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.build-candidate-status-index",
		Timeout: 60 * time.Minute,
		Run:     p.runBuildCandidateStatusIndex,
	}
}

// runBuildCandidateStatusIndex is the v2 shell: HEAD's Run over
// buildCandidateStatusIndexCore. The embedding store is both the read store and
// the writer, as at HEAD.
func (p *Plugin) runBuildCandidateStatusIndex(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	_, err := buildCandidateStatusIndexCore(ctx, buildCandidateStatusIndexEnv{
		kindEnv: headEnv(reporter, true),
		Store:   p.embeddingStore,
		Writer:  p.embeddingStore,
	})
	return err
}

// buildISBNIndexDef returns the OperationDef for dedup.build-isbn-index.
func (p *Plugin) buildISBNIndexDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.build-isbn-index",
		Preview: previewtest.PreviewSpec{Params: buildISBNIndexParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runBuildISBNIndex,
	}
}

// runBuildISBNIndex is the v2 shell: HEAD's Run (nil checks, capability
// resolution, params) over buildISBNIndexCore.
func (p *Plugin) runBuildISBNIndex(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}

	// --- Resolve the typed ISBN index interface ---
	// The store must implement ISBNIndexStore so the op can write index rows
	// and set/read the completion flag without going through the generic
	// SetSetting path (which uses a different key from IsISBNIndexBuilt).
	//
	// Resolved through the decorator chain rather than asserted on p.store
	// directly -- see resolveISBNIndexStore below for why a bare assertion is
	// fragile here.
	isbnStore := resolveISBNIndexStore(p.store)
	if isbnStore == nil {
		return fmt.Errorf("store does not provide the ISBNIndexStore capability " +
			"(WriteISBNIndexForBook, IsISBNIndexBuilt, SetISBNIndexBuilt)")
	}

	// --- Parse params ---
	var params buildISBNIndexParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}

	h := headBuildISBNIndex{books: p.store, isbn: isbnStore}
	_, err := buildISBNIndexCore(ctx, buildISBNIndexEnv{kindEnv: headEnv(reporter, params.Apply), Store: h, Writer: h})
	return err
}

// calibrateCompositeDef returns the OperationDef for dedup.calibrate-composite.
func (p *Plugin) calibrateCompositeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.calibrate-composite",
		Preview: previewtest.PreviewSpec{Params: calibrateCompositeParams{}},
		Timeout: 30 * time.Minute,
		Run:     p.runCalibrateComposite,
	}
}

// runCalibrateComposite is the v2 shell: HEAD's Run (nil checks, params) over
// calibrateCompositeCore. dedup.label-refinement starts it as a child.
func (p *Plugin) runCalibrateComposite(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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

// calibrateEmbeddingThresholdsDef returns the OperationDef for
// dedup.calibrate-embedding-thresholds.
func (p *Plugin) calibrateEmbeddingThresholdsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.calibrate-embedding-thresholds",
		Timeout: 30 * time.Minute,
		Run:     p.runCalibrateEmbeddingThresholds,
	}
}

// runCalibrateEmbeddingThresholds is the v2 shell: HEAD's nil check and params
// over calibrateEmbeddingThresholdsCore. It is read-only: it reads the labeled
// dataset and the embedding store and reports; it never writes.
func (p *Plugin) runCalibrateEmbeddingThresholds(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}

	// --- Parse params ---
	var params calibrateEmbeddingThresholdsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	env := calibrateEmbeddingThresholdsEnv{
		kindEnv: headEnv(reporter, false),
		Params:  params,
		Store:   headEmbeddingReads{emb: p.embeddingStore, books: p.store},
	}
	if p.store != nil {
		env.Books = p.store
	}
	if p.engine != nil {
		env.DefaultModel = p.engine.EmbeddingModel
	}
	_, err := calibrateEmbeddingThresholdsCore(ctx, env)
	return err
}

// checkBookDef returns the OperationDef for dedup.check-book.
func (p *Plugin) checkBookDef() headops.OperationDef {
	return headops.OperationDef{
		ID: "dedup.check-book",

		Timeout: checkBookDefaultTimeout, // what a def with none got from the registry

		Run: p.runCheckBook,
	}
}

// runCheckBook is the Run function for dedup.check-book. It receives a batched
// params payload produced by the M3 batch engine and calls engine.CheckBook for
// each subject, logging warnings on error. Context cancellation is honoured
// between books so the op can be cancelled cleanly mid-batch.
func (p *Plugin) runCheckBook(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	return runCheckBookWith(ctx, p.engine, raw, reporter)
}

// cleanupOrphanAuthorEmbeddingsDef returns the OperationDef for
// dedup.cleanup-orphan-author-embeddings.
func (p *Plugin) cleanupOrphanAuthorEmbeddingsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.cleanup-orphan-author-embeddings",
		Preview: previewtest.PreviewSpec{Params: cleanupOrphanAuthorEmbeddingsParams{}},
		Timeout: 10 * time.Minute,
		Run:     p.runCleanupOrphanAuthorEmbeddings,
	}
}

// runCleanupOrphanAuthorEmbeddings is the v2 shell: HEAD's nil checks and params
// over cleanupOrphanAuthorEmbeddingsCore.
func (p *Plugin) runCleanupOrphanAuthorEmbeddings(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}

	var params cleanupOrphanAuthorEmbeddingsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := cleanupOrphanAuthorEmbeddingsCore(ctx, cleanupOrphanAuthorEmbeddingsEnv{
		kindEnv: headEnv(reporter, params.Apply),
		Store:   headEmbeddingReads{emb: p.embeddingStore, books: p.store},
		Writer:  headEmbeddingWriter{emb: p.embeddingStore},
	})
	return err
}

// cleanupOrphanEmbeddingsDef returns the OperationDef for
// dedup.cleanup-orphan-embeddings.
func (p *Plugin) cleanupOrphanEmbeddingsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.cleanup-orphan-embeddings",
		Preview: previewtest.PreviewSpec{Params: cleanupOrphanEmbeddingsParams{}},
		Timeout: 30 * time.Minute,
		Run:     p.runCleanupOrphanEmbeddings,
	}
}

// runCleanupOrphanEmbeddings is the v2 shell: HEAD's Run (params, nil checks and
// the result write, none) over cleanupOrphanEmbeddingsCore.
func (p *Plugin) runCleanupOrphanEmbeddings(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}

	var params cleanupOrphanEmbeddingsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := cleanupOrphanEmbeddingsCore(ctx, cleanupOrphanEmbeddingsEnv{
		kindEnv: headEnv(reporter, params.Apply),
		Store:   headEmbeddingReads{emb: p.embeddingStore, books: p.store},
		Writer:  headEmbeddingWriter{emb: p.embeddingStore},
	})
	return err
}

// datasetBackfillDef returns the OperationDef for dedup.dataset-backfill.
func (p *Plugin) datasetBackfillDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.dataset-backfill",
		Preview: previewtest.PreviewSpec{Params: datasetBackfillParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runDatasetBackfill,
	}
}

// runDatasetBackfill implements the dedup.dataset-backfill op.
func (p *Plugin) runDatasetBackfill(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}
	return runDatasetBackfillWith(ctx, p.embeddingStore, p.store, rawParams, reporter)
}

func (p *Plugin) drainStaleDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.drain-stale",
		Preview: previewtest.PreviewSpec{Params: drainStaleParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runDrainStale,
	}
}

// runDrainStale is the v2 shell: HEAD's Run over drainStaleCore.
func (p *Plugin) runDrainStale(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}

	var params drainStaleParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := drainStaleCore(ctx, drainStaleEnv{
		kindEnv: headEnv(reporter, params.Apply),
		Engine:  p.engine,
		Store:   headScoringReads{store: p.store, emb: p.embeddingStore},
		Writer:  headScoringWriter{store: p.store},
		Reasons: params.Reasons,
	})
	return err
}

// embReencodeDef returns the OperationDef for dedup.emb-reencode.
func (p *Plugin) embReencodeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.emb-reencode",
		Preview: previewtest.PreviewSpec{Params: embReencodeParams{}},
		// Re-encoding 50K × 3KB blobs at ~10K rows/s is a ~5-second op; 30 min is generous.
		Timeout: 30 * time.Minute,
		Run:     p.runEmbReencode,
	}
}

// runEmbReencode is the v2 shell: HEAD's nil checks and params over
// embReencodeCore.
func (p *Plugin) runEmbReencode(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}

	// --- Parse params ---
	var params embReencodeParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := embReencodeCore(ctx, embReencodeEnv{
		kindEnv: headEnv(reporter, params.Apply),
		Store:   headReencodeStore{emb: p.embeddingStore, settings: p.store},
		Writer:  headReencodeWriter{emb: p.embeddingStore, settings: p.store},
	})
	return err
}

func (p *Plugin) embedAsyncDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.embed-async",
		Timeout: 10 * time.Minute,
		Run:     p.runEmbedAsync,
	}
}

// runEmbedAsync is the v2 shell: embedAsyncCore (the skip check, then
// embedScanCore with async=true) over HEAD's env. Keeping this as a named
// method (not an inline closure) preserves the method expression stored in
// OperationDef.Run so sdk.Registry can identify and invoke it correctly.
func (p *Plugin) runEmbedAsync(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	_, err := embedAsyncCore(ctx, p.headEmbedScanEnv(true, reporter))
	return err
}

func (p *Plugin) embedScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.embed-scan",
		Timeout: 120 * time.Minute,
		Run:     p.runEmbedScan,
	}
}

func (p *Plugin) runEmbedScan(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params EmbedScanParams
	if len(raw) > 0 {
		// Unmarshal errors are non-fatal: unknown keys are ignored and missing
		// fields default to zero-values (async=false).
		_ = json.Unmarshal(raw, &params)
	}
	return p.runEmbedScanMode(ctx, params.Async, reporter)
}

// runEmbedScanMode is the v2 shell shared by dedup.embed-scan and
// dedup.embed-async: HEAD's nil-engine refusal over embedScanCore.
func (p *Plugin) runEmbedScanMode(ctx context.Context, async bool, reporter taskkit.Reporter) error {
	_, err := embedScanCore(ctx, p.headEmbedScanEnv(async, reporter))
	return err
}

// headEmbedScanEnv is HEAD's env for both embed shells. A plugin with no engine
// hands the core a nil Engine (not a typed-nil *Engine in the interface), which
// the core refuses with HEAD's message.
func (p *Plugin) headEmbedScanEnv(async bool, reporter taskkit.Reporter) embedScanEnv {
	env := embedScanEnv{
		kindEnv: headEnv(reporter, true),
		Async:   async,
		Store:   headEmbeddingReads{emb: p.embeddingStore, books: p.store},
	}
	if p.engine != nil {
		env.Engine = p.engine
	}
	return env
}

func (p *Plugin) fullScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.full-scan",
		Timeout: 120 * time.Minute,
		Run:     p.runFullScan,
	}
}

// runFullScan is the v2 shell: HEAD's Run over fullScanCore.
func (p *Plugin) runFullScan(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	_, err := fullScanCore(ctx, fullScanEnv{
		kindEnv: headEnv(reporter, true),
		Engine:  p.engine,
		Store:   headScoringReads{store: p.store, emb: p.embeddingStore},
	})
	return err
}

func (p *Plugin) labelRefinementDef() headops.OperationDef {
	return headops.OperationDef{
		ID: LabelRefinementDefID,
		// The old scheduler chain's bound: it exceeds the sum of the children's
		// own timeouts (rebuild-gold-labels 60m + calibrate-composite 30m) plus
		// slack for queueing behind other work on their concurrency keys.
		Timeout: 2 * time.Hour,
		Run:     (&chainPlugin{Plugin: p}).runLabelRefinement,
	}
}

// runLabelRefinement is HEAD's v2 shell over labelRefinementCore.
func (p *chainPlugin) runLabelRefinement(ctx context.Context, _ json.RawMessage, rep taskkit.Reporter) error {
	if p.registry == nil {
		return fmt.Errorf("%s: operation registry not available", LabelRefinementDefID)
	}
	if p.opStatus == nil {
		return fmt.Errorf("%s: operation store not available; cannot follow child operations", LabelRefinementDefID)
	}
	env := headEnv(rep, true)
	_, err := labelRefinementCore(ctx, labelRefinementEnv{kindEnv: env, Children: p.headChildDriver(env.OpID), Phase: headOuterPhase(rep, env)})
	return err
}

func (p *Plugin) llmReviewDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.llm-review",
		Timeout: 120 * time.Minute,
		Run:     p.runLLMReview,
	}
}

// runLLMReview is the v2 shell: HEAD's Run (the engine nil check) over
// llmReviewCore.
func (p *Plugin) runLLMReview(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	_, err := llmReviewCore(ctx, llmReviewEnv{kindEnv: headEnv(reporter, true), Engine: p.engine})
	return err
}

// lshIndexBuildDef returns the OperationDef for the dedup.lsh-index-build op.
//
// Design decisions:
//   - ConcurrencyKey "dedup.lsh-index" prevents the T013 probe-collector from
//     racing an in-progress build (T013 reads the same keys this op writes).
//   - ResumeRequeue: on crash/restart, the op re-enqueues from scratch — but
//     HasLSHIndex skips already-indexed files so it effectively resumes.
//   - Timeout 120m: a full library rebuild on a 15K-file corpus with 64 bands
//     each needs ~1 M Pebble writes; benchmarking shows ~10 min on a cold NVMe,
//     leaving 10× headroom for slow disks.
func (p *Plugin) lshIndexBuildDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.lsh-index-build",
		Timeout: 120 * time.Minute,
		Run:     (&chainPlugin{Plugin: p}).runLSHIndexBuild,
	}
}

// runLSHIndexBuild is the v2 shell: HEAD's Run (the capability lookup, the
// params, none) over lshIndexBuildCore.
func (p *chainPlugin) runLSHIndexBuild(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	// Obtain the LSH-capable store through the decorator chain. The concrete
	// *PebbleStore satisfies LSHIndexStore; SQLite and mock stores may not. The
	// registry hands this plugin the server's search-indexing decorator, so a
	// bare p.store.(LSHIndexStore) assertion would fail on every Pebble server.
	lshStore, ok := database.AsCapability[LSHIndexStore](p.store)
	if !ok {
		return fmt.Errorf("store does not implement LSHIndexStore (PebbleDB required)")
	}
	env := lshIndexBuildEnv{
		kindEnv: headEnv(reporter, true),
		Reads:   headLSHReads{lsh: lshStore, books: p.store},
		Writer:  lshStore,
	}
	if p.registry != nil {
		env.QueueRescan = func(ctx context.Context, bookIDs []string) error {
			_, err := p.registry.EnqueueOp(ctx, "acoustid.fingerprint-rescan", map[string]any{
				"scope":    "books",
				"book_ids": bookIDs,
			})
			return err
		}
	}
	_, err := lshIndexBuildCore(ctx, env)
	return err
}

func (p *Plugin) mineGoldLabelsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.mine-gold-labels",
		Preview: previewtest.PreviewSpec{Params: mineGoldLabelsParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runMineGoldLabels,
	}
}

// runMineGoldLabels is the v2 shell: HEAD's Run (nil checks, params) over
// mineGoldLabelsCore.
func (p *Plugin) runMineGoldLabels(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}

	var params mineGoldLabelsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	h := headMineGoldLabels{emb: p.embeddingStore, store: p.store}
	_, err := mineGoldLabelsCore(ctx, mineGoldLabelsEnv{kindEnv: headEnv(reporter, params.Apply), Store: h, Writer: h})
	return err
}

// purgeLegacyFPDef returns the OperationDef for dedup.purge-legacy-fp-candidates.
func (p *Plugin) purgeLegacyFPDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.purge-legacy-fp-candidates",
		Preview: previewtest.PreviewSpec{Params: purgeLegacyFPParams{}},
		Timeout: 30 * time.Minute,
		Run:     p.runPurgeLegacyFP,
	}
}

// runPurgeLegacyFP is the v2 shell: HEAD's Run (nil checks, params) over
// purgeLegacyFPCore.
func (p *Plugin) runPurgeLegacyFP(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}

	// --- Parse params ---
	var params purgeLegacyFPParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	cutover, err := purgeLegacyFPCutover(params.CutoverDate)
	if err != nil {
		return err
	}
	h := headPurgeLegacyFP{emb: p.embeddingStore, store: p.store}
	_, err = purgeLegacyFPCore(ctx, purgeLegacyFPEnv{kindEnv: headEnv(reporter, params.Apply), Store: h, Writer: h, Cutover: cutover})
	return err
}

// purgeStaleDef defines the dedup.purge-stale operation. It's a fast,
// synchronous-feeling sweep over pending candidates that removes the ones
// that are no longer real duplicates: chapter files in the same parent
// directory, books already in the same version group, distinct numbered
// series volumes, etc. Implementation lives in
// dedup.Engine.PurgeStaleCandidates; this op exists so the user gets bell
// progress + start/end log lines + a queryable history of cleanup runs.
//
// Why an op and not a plain HTTP handler: the user explicitly asked for
// every user-triggered backend action to show up in the bell. The previous
// version (PR #1200) was a sync HTTP handler that silently returned a
// count, so the bell never knew anything happened.
func (p *Plugin) purgeStaleDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.purge-stale",
		Timeout: 10 * time.Minute,
		Run:     p.runPurgeStale,
	}
}

// runPurgeStale is the v2 shell: HEAD's Run over purgeStaleCore.
func (p *Plugin) runPurgeStale(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	_, err := purgeStaleCore(ctx, purgeStaleEnv{kindEnv: headEnv(reporter, true), Engine: p.engine})
	return err
}

func (p *Plugin) quarantineChapterArtifactsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.quarantine-chapter-artifacts",
		Preview: previewtest.PreviewSpec{Params: quarantineChapterParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runQuarantineChapterArtifacts,
	}
}

// runQuarantineChapterArtifacts is the v2 shell: HEAD's Run over
// quarantineChapterArtifactsCore.
func (p *Plugin) runQuarantineChapterArtifacts(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}
	params := quarantineChapterParams{MinTitleCollisions: 5, MaxDurationSec: 1200, MinTitleCollisionsUnscanned: 10}
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := quarantineChapterArtifactsCore(ctx, quarantineChapterArtifactsEnv{
		kindEnv:  headEnv(reporter, params.Apply),
		Store:    headScoringReads{store: p.store},
		Writer:   headScoringWriter{store: p.store},
		Settings: normalizeQuarantineSettings(params.MinTitleCollisions, params.MaxDurationSec, params.MinTitleCollisionsUnscanned),
	})
	return err
}

func (p *Plugin) rebuildGoldLabelsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.rebuild-gold-labels",
		Preview: previewtest.PreviewSpec{Params: rebuildGoldLabelsParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runRebuildGoldLabels,
	}
}

// runRebuildGoldLabels is the v2 shell: HEAD's Run (nil checks, params) over
// rebuildGoldLabelsCore. dedup.label-refinement starts it as a child.
func (p *Plugin) runRebuildGoldLabels(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}

	var params rebuildGoldLabelsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	h := headRebuildGoldLabels{emb: p.embeddingStore, store: p.store}
	_, err := rebuildGoldLabelsCore(ctx, rebuildGoldLabelsEnv{kindEnv: headEnv(reporter, params.Apply), Store: h, Writer: h})
	return err
}

// reembedEmbeddingsDef returns the OperationDef for dedup.reembed-embeddings.
func (p *Plugin) reembedEmbeddingsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.reembed-embeddings",
		Preview: previewtest.PreviewSpec{Params: reembedEmbeddingsParams{}},
		// Re-embedding the full corpus through a CPU-bound local backend can run
		// for hours; allow generous headroom. Cancellation + resume cover the
		// case where it genuinely needs longer.
		Timeout: 12 * time.Hour,
		Run:     p.runReembedEmbeddings,
	}
}

// runReembedEmbeddings is the v2 shell: HEAD's nil checks over
// reembedEmbeddingsCore.
func (p *Plugin) runReembedEmbeddings(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available (embeddings disabled?)")
	}
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	if p.store == nil {
		return fmt.Errorf("main store not available")
	}

	// --- Parse params ---
	var params reembedEmbeddingsParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := reembedEmbeddingsCore(ctx, reembedEmbeddingsEnv{
		kindEnv:       headEnv(reporter, params.Apply),
		Params:        params,
		Store:         headEmbeddingReads{emb: p.embeddingStore, books: p.store},
		Writer:        headEmbeddingWriter{emb: p.embeddingStore},
		Engine:        p.engine,
		Model:         p.engine.EmbeddingModel,
		ToolAvailable: p.toolAvailableFunc(),
	})
	return err
}

// rescoreLabeledExamplesDef returns the OperationDef for
// dedup.rescore-labeled-examples.
func (p *Plugin) rescoreLabeledExamplesDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.rescore-labeled-examples",
		Preview: previewtest.PreviewSpec{Params: rescoreLabeledExamplesParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runRescoreLabeledExamples,
	}
}

// runRescoreLabeledExamples wires the plugin's engine + store into the testable
// runner.
func (p *Plugin) runRescoreLabeledExamples(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	if p.embeddingStore == nil {
		return fmt.Errorf("embedding store not available")
	}
	return runRescoreLabeledExamplesWith(ctx, p.engine, p.embeddingStore, rawParams, reporter)
}

func (p *Plugin) rescoreDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.rescore",
		Preview: previewtest.PreviewSpec{Params: RescoreParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runRescore,
	}
}

// runRescore is the v2 shell: HEAD's Run over rescoreCore.
func (p *Plugin) runRescore(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	if p.engine == nil {
		return fmt.Errorf("dedup engine not available")
	}
	// No pre-fill: an omitted apply previews. This used to start from
	// RescoreParams{Apply: true}, so `{}`, `null` and a requeue's empty params
	// re-banded every pending candidate live.
	var params RescoreParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("dedup.rescore: parse params: %w", err)
		}
	}
	_, err := rescoreCore(ctx, rescoreEnv{kindEnv: headEnv(reporter, params.Apply), Engine: p.engine, Reason: params.Reason})
	return err
}

func (p *Plugin) runAllDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      RunAllDefID,
		Preview: previewtest.PreviewSpec{Params: runAllState{}},
		// Sum of the children's own timeouts (2h + 6h + 2h + 2h) plus time
		// queued behind other work on their concurrency keys.
		Timeout: 24 * time.Hour,
		Run:     (&chainPlugin{Plugin: p}).runRunAll,
	}
}

func (p *chainPlugin) runAllPoll() time.Duration {
	if p.runAllPollInterval > 0 {
		return p.runAllPollInterval
	}
	return defaultRunAllPollInterval
}

// runRunAll is HEAD's v2 shell: decode the params and hand runAllCore the run's
// reporter, the registry-backed child driver and the rescore preview.
func (p *chainPlugin) runRunAll(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	if p.registry == nil {
		return fmt.Errorf("%s: operation registry not available", RunAllDefID)
	}
	if p.opStatus == nil {
		return fmt.Errorf("%s: operation store not available; cannot follow child operations", RunAllDefID)
	}

	var st runAllState
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &st); err != nil {
			return fmt.Errorf("%s: decode params: %w", RunAllDefID, err)
		}
	}
	env := headEnv(reporter, true)
	env.Checkpoint = reporter.Checkpoint
	_, err := runAllCore(ctx, runAllEnv{
		kindEnv:  env,
		Children: p.headChildDriver(env.OpID),
		Phase:    headPhase(reporter),
		Rescore:  p.rescorePreview,
		ResolveLive: func(st runAllState) (bool, error) {
			dryRun, err := opmode.ResolveDryRun(RunAllDefID, st.DryRun, st.DryRunCamel)
			return !dryRun, err
		},
	}, st, len(st.Plan) > 0)
	return err
}

// headChildDriver is HEAD's child driver: a child is started with
// opsregistry.EnqueueOp under the run's operation (lineage only: children show under
// it in Operations) and followed by polling its operation row with
// childop.Follow. See LIVENESS in this file's comment: Follow reports a running
// child only when its row changed, and a queued or operator-paused child on every
// poll, so this op's watchdog sees exactly what the child shows and a wedged
// child leaves this op silent too.
func (p *chainPlugin) headChildDriver(parentID string) childDriver {
	return childDriver{
		NoID: "the registry returned no operation id",
		Start: func(ctx context.Context, defID string, mode childMode) (string, error) {
			var opts []headops.EnqueueOption
			if parentID != "" {
				opts = append(opts, headops.WithParent(parentID))
			}
			// Live, explicitly, for run-all (see MODE in the file comment); the
			// report-only chain enqueues with empty params, which each child reads
			// as its own dry-run default.
			var params any = labelRefinementChildParams{}
			if mode == childLive {
				params = opmode.DryRunParams{DryRun: headparams.Live()}
			}
			return p.registry.EnqueueOp(ctx, defID, params, opts...)
		},
		Wait: func(ctx context.Context, id string, reattach bool, observe func(childObservation)) (childEnd, error) {
			if reattach {
				row, err := p.opStatus.GetOperationV2(id)
				if err != nil || row == nil {
					return childEnd{}, childGoneError{cause: err}
				}
				switch {
				case row.Status == "completed" || row.Status == "failed" || row.Status == "canceled":
					return headChildEnd(row, false), nil
				case state.IsInterrupted(row.Status):
					return headChildEnd(row, true), nil
				}
			}
			row, err := childop.Follow(ctx, p.opStatus, id, childop.Options{
				Interval: p.runAllPoll(),
				OnObserve: func(o childop.Observation) {
					switch o.Event {
					case childop.EventQueued:
						observe(childObservation{Event: childQueued})
					default:
						observe(childObservation{Event: childRunning, Current: o.Row.ProgressCurrent, Total: o.Row.ProgressTotal, Message: o.Row.ProgressMessage})
					}
				},
			})
			if err != nil {
				return childEnd{}, err
			}
			// A child that was alive and then ends interrupted is the registry
			// force-dropping it, not a restart: this op would have been stopped too.
			return headChildEnd(row, false), nil
		},
	}
}

func (p *Plugin) splitBookBulkMergeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.split-book-bulk-merge",
		Preview: previewtest.PreviewSpec{Params: dedupengine.BulkSplitBookMergeParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runSplitBookBulkMerge,
	}
}

func (p *Plugin) runSplitBookBulkMerge(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params dedupengine.BulkSplitBookMergeParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return fmt.Errorf("split-book bulk merge params: %w", err)
	}
	dryRun, err := opmode.ResolveDryRun("dedup.split-book-bulk-merge", params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	if len(params.Items) == 0 {
		return errSplitBookNoItems
	}
	if p.store == nil {
		return fmt.Errorf("split-book bulk merge: store unavailable")
	}
	env := splitBookBulkMergeEnv{
		kindEnv: headEnv(reporter, !dryRun),
		Reads:   headSplitReads{store: p.store},
		Items:   params.Items,
	}
	if !dryRun {
		if p.embeddingStore == nil || p.embeddingStore.PebbleDB() == nil {
			return fmt.Errorf("split-book bulk merge: candidate store unavailable")
		}
		env.Writer = headSplitWriter{store: p.store, candidates: dedupengine.NewSplitBookStore(p.embeddingStore.PebbleDB())}
	}
	_, err = splitBookBulkMergeCore(ctx, env)
	return err
}

// splitBookScanDef registers the split-book backfill scan op. It walks
// every book in the store, runs the chapter-cluster detector, and
// persists the resulting candidates to the Pebble split-book keyspace
// so the HTTP list endpoint and the merge-split-books CLI can consume
// them.
func (p *Plugin) splitBookScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "dedup.split-book-scan",
		Timeout: 60 * time.Minute,
		Run:     p.runSplitBookScan,
	}
}

func (p *Plugin) runSplitBookScan(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	if p.store == nil {
		return fmt.Errorf("split-book scan: store not available")
	}
	if p.embeddingStore == nil {
		return fmt.Errorf("split-book scan: embedding store not available (needed for shared Pebble DB)")
	}
	_, err := splitBookScanCore(ctx, splitBookScanEnv{
		kindEnv: headEnv(reporter, true),
		Reads:   headSplitReads{store: p.store},
		OpenWriter: func() (splitBookScanWriter, error) {
			db := p.embeddingStore.PebbleDB()
			if db == nil {
				return nil, fmt.Errorf("split-book scan: shared Pebble DB unavailable")
			}
			return headSplitWriter{store: p.store, candidates: dedupengine.NewSplitBookStore(db)}, nil
		},
	})
	return err
}

// windowIndexBuildDef is dedup.window-index-build: a resumable backfill of the
// fpwinidx: index for windows written before the write-through existed.
//
//   - Not scheduled. The owner runs it (live) once; after that every window
//     write keeps the index current on its own.
//   - Resumable by construction: a file with a member list is skipped, so a
//     rerun after a cancel, crash or restart (ResumeRestart) continues where
//     the last one stopped and ends with the same rows a fresh build makes.
//   - Whole-library CPU loop (banding is MinHash over every shingle of every
//     window): a RunItems pool sized to runtime.NumCPU(), set explicitly.
//   - Every item checks the run's write fence and context before writing
//     (05-PR3), so a stopped run makes no further writes.
//   - fpwinidx_v1_done is set only after a pass in which every listed file
//     is indexed, and only by a live run. Until then the window collector
//     stays off.
//   - Reads stored prints only; never decodes audio.
func (p *Plugin) windowIndexBuildDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      windowIndexBuildOpID,
		Preview: previewtest.PreviewSpec{Params: windowIndexBuildParams{}},
		Timeout: 180 * time.Minute,
		Run:     p.runWindowIndexBuild,
	}
}

// runWindowIndexBuild is the v2 shell: HEAD's Run (params, the dry_run
// resolution, the capability lookup) over windowIndexBuildCore.
func (p *Plugin) runWindowIndexBuild(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params windowIndexBuildParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("%s: invalid params: %w", windowIndexBuildOpID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(windowIndexBuildOpID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	store, ok := database.AsCapability[WindowIndexStore](p.store)
	if !ok {
		return fmt.Errorf("%s: store has no window index (PebbleDB required)", windowIndexBuildOpID)
	}
	_, err = windowIndexBuildCore(ctx, windowIndexBuildEnv{
		kindEnv: headEnv(reporter, !dryRun),
		Store:   store,
		Writer:  store,
		Fence:   func(context.Context) error { return nil },
	})
	return err
}

// OperationDefs returns every OperationDef this plugin registers, independent
// of whether its dependencies are wired. Register gates on those dependencies;
// this does not, so the op-ID ledger guard (internal/server
// TestOpIDs_NoRenameWithoutAlias) can enumerate the plugin's IDs and FormerIDs
// from a zero-value Plugin. Keep Register's list and this one the same list.
func (p *Plugin) OperationDefs() []headops.OperationDef {
	return []headops.OperationDef{
		p.embedScanDef(),
		p.embedAsyncDef(),
		p.fullScanDef(),
		p.llmReviewDef(),
		p.bookSignatureScanDef(),
		p.splitBookScanDef(),
		p.splitBookBulkMergeDef(),
		p.purgeStaleDef(),
		p.lshIndexBuildDef(),
		p.windowIndexBuildDef(),              // 02-PR8: fpwinidx: window-print band index backfill (preview default, not scheduled)
		p.purgeLegacyFPDef(),                 // T015: legacy fingerprint purge op
		p.embReencodeDef(),                   // T021: float16+zstd re-encode op
		p.bookfileSegDropDef(),               // T020: drop AcoustID segment fields from stored values
		p.datasetBackfillDef(),               // C4: label + suppress residual pending candidates
		p.calibrateEmbeddingThresholdsDef(),  // DEDUP-2/3: bge-m3 threshold calibration report (dry-run only)
		p.calibrateCompositeDef(),            // INIT-1 T5: noisy-OR composite band calibration (dry-run; band apply operator-gated)
		p.mineGoldLabelsDef(),                // gold miner: auto-label high-confidence true_dup positives
		p.rebuildGoldLabelsDef(),             // rebuild rule/auto_high_conf gold labels against current state
		p.quarantineChapterArtifactsDef(),    // drain chapter-file-as-book artifacts (candidate explosion)
		p.drainStaleDef(),                    // DEDUP-1: drain CONS-16/17-era stale exact candidates (dry-run gated)
		p.checkBookDef(),                     // M4: per-book dedup check via dependency scheduler
		p.buildISBNIndexDef(),                // T022: ISBN/ASIN secondary index backfill
		p.reembedEmbeddingsDef(),             // Part B: re-embed corpus when the embedding model changes
		p.autoResolveDef(),                   // TASK-17: Tier-1 CERTAIN auto-merge (dry-run default, kill-switch gated)
		p.cleanupOrphanEmbeddingsDef(),       // retroactive counterpart to #1802: deletes emb:v:book:* rows whose book is gone
		p.cleanupOrphanAuthorEmbeddingsDef(), // author-side counterpart: deletes emb:v:author:* rows orphaned by a merge/delete (#1866 follow-up)
		p.buildCandidateStatusIndexDef(),     // INIT-2 T4: dedup:s: status secondary index backfill over dedup candidates
		p.rescoreLabeledExamplesDef(),        // recompute ScoreBreakdowns onto labeled examples (incl. below-band/dismissed) for calibration coverage
		p.breakdownBackfillDef(),             // backfill ScoreBreakdowns onto pre-T015 nil-breakdown pending candidates (unblocks Rescore + exact-triage)
		p.rescoreDef(),                       // D4: re-band pending candidates under the current ladder; queued by the config-PUT dedup sink
		p.runAllDef(),                        // Review page one-button run: every dedup step in order as child ops, resumable
		p.labelRefinementDef(),               // 04-P9: scheduled label_refinement parent: rebuild-gold-labels then calibrate-composite as followed children (report only)
	}
}

// headItems is HEAD's pool: taskkit.RunItems over the indexes with the worker
// count the parallelism names (RunItems clamps below 1 up to 1, so a Sequential
// parallelism is the plain loop it was).
func headItems(rep taskkit.Reporter) kindItemsFunc {
	return func(ctx context.Context, par tasks.Parallelism, n int, o kindItemsOptions, fn func(ctx context.Context, i int) error) error {
		idx := make([]int, n)
		for i := range idx {
			idx[i] = i
		}
		mode := taskkit.ErrModeFail
		if o.Collect {
			mode = taskkit.ErrModeCollect
		}
		lbl := o.Label
		if lbl == nil {
			lbl = o.PureLabel
		}
		workers := par.Workers()
		if o.HeadWorkers > 0 {
			workers = o.HeadWorkers
		}
		return headops.RunItems(ctx, rep, idx, func(ctx context.Context, i int) error {
			return fn(ctx, i)
		}, taskkit.ItemsOptions{
			Concurrency:    workers,
			ErrMode:        mode,
			ProgressOffset: o.ProgressBase,
			ProgressTotal:  o.ProgressTotal,
			Label:          lbl,
		})
	}
}

// headEnv fills the env from HEAD's Reporter.
func headEnv(rep taskkit.Reporter, live bool) kindEnv {
	return kindEnv{
		Live: live,
		Progress: func(current, total int, msg string) {
			_ = rep.UpdateProgress(current, total, msg)
		},
		Log:       func(level slog.Level, msg string) { _ = rep.Log(level, msg) },
		Canceled:  rep.IsCanceled,
		Logger:    rep.Logger(),
		OpID:      taskkit.OpID(rep),
		Items:     headItems(rep),
		SetResult: func(v any) error { return headops.ReporterSetResult(rep, v) },
		Reporter:  rep,
	}
}

// runBreakdownBackfillWith is the v2 shell around breakdownBackfillCore: params
// over the given scorer and store (the testable seam).
func runBreakdownBackfillWith(
	ctx context.Context,
	scorer pairScorer,
	store candidateBackfillStore,
	rawParams json.RawMessage,
	reporter taskkit.Reporter,
) error {
	var params breakdownBackfillParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := breakdownBackfillCore(ctx, breakdownBackfillEnv{
		kindEnv: headEnv(reporter, params.Apply),
		Scorer:  scorer,
		Store:   store,
		Writer:  store,
	})
	return err
}

// runCheckBookWith is HEAD's shell over checkBookCore. It accepts a bookChecker
// so tests can inject a fake without constructing a real engine.
func runCheckBookWith(ctx context.Context, checker bookChecker, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params checkBookParams
	if err := json.Unmarshal(raw, &params); err != nil {
		return fmt.Errorf("dedup.check-book: unmarshal params: %w", err)
	}
	env := headEnv(reporter, true)
	_, err := checkBookCore(ctx, checkBookEnv{kindEnv: env, Engine: checker}, bookIDsOf(env.Logger, params.Subjects))
	return err
}

// scanOrphanEmbeddings is the pure(ish) core of the op: for every given
// embedding it checks whether GetBookByID still resolves the entity ID to a
// live book, and returns the full report — counts, a bounded sample, and the
// complete list of orphaned entity IDs ready for apply to delete. Split out
// from runCleanupOrphanEmbeddings so the scan itself (the deliverable of
// dry-run) is directly unit-testable. The only side effect is reads
// (GetBookByID) — no writes happen here.
//
// The lookups fan out over a runtime.NumCPU()-wide worker pool (DA-03): this
// is one synchronous point-lookup per emb:v:book:* row over the whole
// library, exactly the single-core shape CLAUDE.md's concurrency mandate
// exists to catch. Workers never share mutable state: each writes only its
// own slot in verdicts (a disjoint partition by index), and the report —
// counters, OrphanIDs, Sample — is assembled from those slots afterwards in
// input order, so the result is identical to what the sequential loop
// produced regardless of which worker finished first. The Label closure
// reads nothing shared either; RunItems invokes it inside the workers.
func (p *Plugin) scanOrphanEmbeddings(ctx context.Context, reporter taskkit.Reporter, embeddings []database.Embedding) (cleanupOrphanReport, error) {
	return scanOrphanEmbeddingsVia(ctx, headEnv(reporter, false), headEmbeddingReads{emb: p.embeddingStore, books: p.store}, embeddings)
}

// runDatasetBackfillWith is the v2 shell around datasetBackfillCore: params over
// the given embStore and mainStore (the testable seam).
func runDatasetBackfillWith(
	ctx context.Context,
	embStore datasetBackfillEmbeddingStore,
	mainStore pluginStore,
	rawParams json.RawMessage,
	reporter taskkit.Reporter,
) error {
	// --- Parse params ---
	var params datasetBackfillParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := datasetBackfillCore(ctx, datasetBackfillEnv{
		kindEnv: headEnv(reporter, params.Apply),
		Store:   headDatasetReads{emb: embStore, books: mainStore},
		Writer:  embStore,
	})
	return err
}

// computeRebuildDiff is the v2 entry to the diff for the unit tests: the diff
// itself (the deliverable of dry-run) is directly testable, not just
// observable via log lines. Its only side effects are reads.
func (p *Plugin) computeRebuildDiff(ctx context.Context, reporter taskkit.Reporter, existing []database.LabeledExample) (rebuildReport, error) {
	h := headRebuildGoldLabels{emb: p.embeddingStore, store: p.store}
	return rebuildGoldLabelsDiff(ctx, rebuildGoldLabelsEnv{kindEnv: headEnv(reporter, false), Store: h}, existing)
}

// scanReembedCandidates classifies every book by the model of its stored
// embedding: already at targetModel (Current), stale or missing-but-embeddable
// (ToReembed), or nothing to do. Split out of runReembedEmbeddings so the
// scan is directly unit-testable without a wired Engine.
//
// The lookups fan out over a runtime.NumCPU()-wide worker pool (DA-03): one
// synchronous embedding-store point-get per book over the whole library is
// exactly the single-core shape CLAUDE.md's concurrency mandate exists to
// catch. Workers never share mutable state: each writes only its own slot in
// verdicts (a disjoint partition by index), and the result is assembled from
// those slots afterwards in input order, so ToReembed keeps the listing
// order the sequential loop produced regardless of which worker finished
// first. The Label closure reads nothing shared either; RunItems invokes it
// inside the workers.
func scanReembedCandidates(ctx context.Context, reporter taskkit.Reporter, books []database.BookCore, targetModel string, embeddings bookEmbeddingGetter) (reembedScanResult, error) {
	return scanReembedCandidatesVia(ctx, headEnv(reporter, false), books, targetModel, embeddings)
}

// runRescoreLabeledExamplesWith is the v2 shell over the testable core: HEAD's
// params parse and the store as both read and write side.
func runRescoreLabeledExamplesWith(
	ctx context.Context,
	scorer pairScorer,
	store labeledExampleStore,
	rawParams json.RawMessage,
	reporter taskkit.Reporter,
) error {
	var params rescoreLabeledExamplesParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := rescoreLabeledExamplesCore(ctx, rescoreLabeledExamplesEnv{
		kindEnv: headEnv(reporter, params.Apply), Scorer: scorer, Store: store, Writer: store,
	})
	return err
}

// headPhase is HEAD's phase wrapper: Reporter.RunPhase, so the Operations page
// shows which step is running, with the env over that phase's reporter.
func headPhase(reporter taskkit.Reporter) phaseFunc {
	return func(ctx context.Context, id string, fn func(ctx context.Context, env kindEnv) error) error {
		return reporter.RunPhase(ctx, id, func(ctx context.Context, rep taskkit.Reporter) error {
			env := headEnv(rep, true)
			env.Checkpoint = rep.Checkpoint
			return fn(ctx, env)
		})
	}
}

// mockRegistry is a test double for sdk.Registry that records both
// registered ops and enqueued ops.
type mockRegistry struct {
	registeredOps  []headops.OperationDef
	enqueuedDefs   []string
	enqueuedParams []any
}

func (m *mockRegistry) RegisterOp(op headops.OperationDef) error {
	m.registeredOps = append(m.registeredOps, op)
	return nil
}

func (m *mockRegistry) EnqueueOp(_ context.Context, defID string, params any, _ ...headops.EnqueueOption) (string, error) {
	m.enqueuedDefs = append(m.enqueuedDefs, defID)
	m.enqueuedParams = append(m.enqueuedParams, params)
	return "fake-op-id", nil
}

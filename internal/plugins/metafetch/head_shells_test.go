// file: internal/plugins/metafetch/head_shells_test.go
// guid: 9c2f4e81-6a37-4d15-b8e0-2f7a1d3c5e96

package metafetch

// HEAD's v2 op shells for this plugin, kept as test fixtures only. The tasks
// flip (F5-18) runs these ops as native kinds (kinds.go); step 4b deleted the
// production defs, run functions and registry registration, and moved them
// here so the parity tests keep comparing each native kind with the HEAD shell
// it came from. Step 4c (engine removal) deletes HEAD's registry and converts
// these tests off it.

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
)

// headPlugin is HEAD's Plugin with the test hook its asin-backfill run read.
type headPlugin struct {
	Plugin
	// newAudible, when set, replaces the Audible client metafetch.asin-backfill
	// builds per book.
	newAudible func() audibleIdentitySearcher
}

// newHeadPlugin is HEAD's New.
func newHeadPlugin(store pluginStore, mfs *metafetch.Service) *headPlugin {
	return &headPlugin{Plugin: *New(store, mfs)}
}

// OperationDefs returns every OperationDef this plugin registers, independent
// of whether its dependencies are wired. Register gates on those dependencies;
// this does not, so the op-ID ledger guard (internal/server
// TestOpIDs_NoRenameWithoutAlias) can enumerate the plugin's IDs and FormerIDs
// from a zero-value Plugin. Keep Register's list and this one the same list.
func (p *headPlugin) OperationDefs() []headops.OperationDef {
	return []headops.OperationDef{
		p.calibrateScoringDef(), // INIT-3-T1: read-only scoring calibration report
		p.asinBackfillDef(),     // Audible-only ASIN backfill (asin_backfill.go)
		p.pcacheSweepDef(),      // shared provider-answer cache pruning (pcache_sweep.go)
	}
}

func (p *headPlugin) asinBackfillDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      asinBackfillOpID,
		Preview: previewtest.PreviewSpec{Params: asinBackfillParams{}},
		Timeout: 24 * time.Hour,
		Run:     p.runASINBackfill,
	}
}

// runASINBackfill is the v2 shell: HEAD's Run (params, the store assertion, the
// Audible client factory, the result row) over asinBackfillCore.
func (p *headPlugin) runASINBackfill(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params asinBackfillParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("%s: invalid params: %w", asinBackfillOpID, err)
		}
	}
	dry, err := opmode.ResolveDryRun(asinBackfillOpID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	store, ok := p.store.(asinBackfillStore)
	if !ok || store == nil {
		return fmt.Errorf("%s: store does not support the ASIN backfill", asinBackfillOpID)
	}
	newClient := p.newAudible
	if newClient == nil {
		// The Audible instance, leased per call: its gate paces the requests.
		newClient = func() audibleIdentitySearcher { return metadata.AudibleIdentities() }
	}

	res, runErr := asinBackfillCore(ctx, params, asinBackfillEnv{
		kindEnv: headEnv(reporter, !dry), Store: store, Writer: headASINBackfillWriter{store: store}, NewClient: newClient, Covers: &fakeCovers{},
	})
	if err := headops.ReporterSetResult(reporter, res); err != nil {
		logger.New("asin-backfill").Warn("persisting the result failed: %s", logger.SanitizeLogValue(err.Error()))
	}
	return runErr
}

func (p *headPlugin) pcacheSweepDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      pcacheSweepOpID,
		Preview: previewtest.PreviewSpec{Params: pcacheSweepParams{}},
		Run:     p.runPCacheSweep,
	}
}

// runPCacheSweep is the v2 shell: HEAD's Run (params, the store assertion, the
// result row) over pcacheSweepCore.
func (p *headPlugin) runPCacheSweep(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var params pcacheSweepParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("%s: invalid params: %w", pcacheSweepOpID, err)
		}
	}
	dry, err := opmode.ResolveDryRun(pcacheSweepOpID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	store, ok := p.store.(pcacheSweepStore)
	if !ok || store == nil {
		return fmt.Errorf("%s: store does not support the shared cache sweep", pcacheSweepOpID)
	}
	env := pcacheSweepEnv{kindEnv: headEnv(reporter, !dry), Store: store, Writer: headPCacheSweepWriter{store: store}}
	// HEAD's pointer pages ran on a plain errgroup, not taskkit.RunItems.
	env.Items = headErrgroupItems()
	res, err := pcacheSweepCore(ctx, env)
	if err != nil {
		return err
	}
	if err := headops.ReporterSetResult(reporter, res); err != nil {
		logger.New("pcache-sweep").Warn("%s: persisting the result failed: %v", pcacheSweepOpID, err)
	}
	return nil
}

// calibrateScoringDef returns the OperationDef for metafetch.calibrate-scoring.
func (p *headPlugin) calibrateScoringDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "metafetch.calibrate-scoring",
		Timeout: 30 * time.Minute,
		Run:     p.runCalibrateScoring,
	}
}

// runCalibrateScoring is the v2 shell: HEAD's Run (nil checks, params) over
// calibrateScoringCore.
func (p *headPlugin) runCalibrateScoring(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	if p.store == nil {
		return fmt.Errorf("database store not available")
	}
	if p.mfs == nil {
		return fmt.Errorf("metafetch service not available")
	}

	var params calibrateScoringParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("parse params: %w", err)
		}
	}
	_, err := calibrateScoringCore(ctx, params, calibrateScoringEnv{
		kindEnv:    headEnv(reporter, false),
		Store:      p.store,
		Candidates: p.mfs,
		Scoring:    func() config.MetadataScoringConfig { return config.AppConfig.MetadataScoring },
	})
	return err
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
		lbl := o.Label
		if lbl == nil {
			lbl = o.PureLabel
		}
		return headops.RunItems(ctx, rep, idx, func(ctx context.Context, i int) error {
			return fn(ctx, i)
		}, taskkit.ItemsOptions{
			Concurrency:    par.Workers(),
			ProgressOffset: o.ProgressBase,
			ProgressTotal:  o.ProgressTotal,
			Label:          lbl,
		})
	}
}

// headErrgroupItems is the plain errgroup pool pcache-sweep's pointer pages ran
// on at HEAD: a bounded, silent set of goroutines that reports no progress
// (taskkit.RunItems would add frames HEAD never emitted). The group's context
// is not handed to fn, as at HEAD.
func headErrgroupItems() kindItemsFunc {
	return func(ctx context.Context, par tasks.Parallelism, n int, _ kindItemsOptions, fn func(ctx context.Context, i int) error) error {
		g, _ := errgroup.WithContext(ctx)
		g.SetLimit(par.Workers())
		for i := range n {
			g.Go(func() error { return fn(ctx, i) })
		}
		return g.Wait()
	}
}

// headEnv fills the env from HEAD's Reporter.
func headEnv(rep taskkit.Reporter, live bool) kindEnv {
	return kindEnv{
		Live: live,
		Progress: func(current, total int, msg string) {
			_ = rep.UpdateProgress(current, total, msg)
		},
		Canceled:   rep.IsCanceled,
		Logger:     rep.Logger(),
		Items:      headItems(rep),
		Checkpoint: rep.Checkpoint,
	}
}

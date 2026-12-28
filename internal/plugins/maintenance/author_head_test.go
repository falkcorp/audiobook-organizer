// file: internal/plugins/maintenance/author_head_test.go
// guid: e88f0281-b490-4fa3-be70-a89aa4fe8e1f

package maintenance

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headparams"
)

func (p *Plugin) authorSplitScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.author-split-scan",
		Preview: previewtest.PreviewSpec{Params: opmode.DryRunParams{}},
		Timeout: 2 * time.Hour,
		Run:     p.runAuthorSplitScan,
	}
}

func (p *Plugin) runAuthorSplitScan(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) (retErr error) {
	dryRun, err := headparams.ParseDryRun("maintenance.author-split-scan", raw)
	if err != nil {
		return err
	}
	env := authorSplitEnv{
		t6g1Env:              t6g1HeadEnv(reporter, !dryRun),
		Items:                t6g1HeadItems(reporter),
		Hold:                 p.t6g1HeadHold(reporter),
		InvalidateDedupCache: p.deps.InvalidateDedupCache,
	}
	// A nil OpsStore stays a nil interface in env.Store, which the core reports
	// as "database not initialized".
	if store := p.deps.OpsStore(); store != nil {
		env.Store, env.Writer = t6g1HeadStore{store}, t6g1HeadWriter{store}
	}
	return authorSplitScanCore(ctx, env)
}

func (p *Plugin) resolveProductionAuthorsDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.resolve-production-authors",
		Preview: previewtest.PreviewSpec{Params: opmode.DryRunParams{}},
		Timeout: 2 * time.Hour,
		Run:     p.runResolveProductionAuthors,
	}
}

func (p *Plugin) runResolveProductionAuthors(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) (retErr error) {
	dryRun, err := headparams.ParseDryRun("maintenance.resolve-production-authors", raw)
	if err != nil {
		return err
	}
	env := resolveProductionEnv{
		t6g1Env:              t6g1HeadEnv(reporter, !dryRun),
		Items:                t6g1HeadItems(reporter),
		Hold:                 p.t6g1HeadHold(reporter),
		InvalidateDedupCache: p.deps.InvalidateDedupCache,
		Fetch:                t6g1HeadFetcher{p.deps},
		Workers:              resolveProductionAuthorsWorkers(),
	}
	// A nil OpsStore stays a nil interface in env.Store, which the core reports
	// as "database not initialized".
	if store := p.deps.OpsStore(); store != nil {
		env.Store = store
	}
	return resolveProductionAuthorsCore(ctx, env)
}

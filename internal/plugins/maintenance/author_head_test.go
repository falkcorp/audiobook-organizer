// file: internal/plugins/maintenance/author_head_test.go
// version: 1.0.0
// guid: e88f0281-b490-4fa3-be70-a89aa4fe8e1f
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) authorSplitScanDef() sdk.OperationDef {
	sched := "0 2 * * 1" // 02:00 every Monday
	return sdk.OperationDef{
		ID:              "maintenance.author-split-scan",
		Preview:         sdk.PreviewSpec{Params: opmode.DryRunParams{}},
		FormerIDs:       []string{"scheduler.author-split-scan"},
		Permissions:     []auth.Permission{auth.PermSettingsManage},
		Writes:          []sdk.Resource{sdk.ResBooks, sdk.ResAuthors},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Author split scan",
		Description:     authorSplitScanHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.author-split-scan",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		Schedule:        &sched,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runAuthorSplitScan,
	}
}

func (p *Plugin) runAuthorSplitScan(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) (retErr error) {
	dryRun, err := opmode.ParseDryRun("maintenance.author-split-scan", raw)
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

func (p *Plugin) resolveProductionAuthorsDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.resolve-production-authors",
		Preview:         sdk.PreviewSpec{Params: opmode.DryRunParams{}},
		FormerIDs:       []string{"scheduler.resolve-production-authors"},
		Permissions:     []auth.Permission{auth.PermSettingsManage},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Resolve production company authors",
		Description:     resolveProductionAuthorsHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.resolve-production-authors",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		Schedule:        nil,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead, sdk.CapLibraryWrite,
			sdk.CapNetworkAudible, sdk.CapNetworkGeneric, sdk.CapNetworkOpenAI,
		},
		Writes: []sdk.Resource{sdk.ResBooks, sdk.ResAuthors, sdk.ResSeries},
		Run:    p.runResolveProductionAuthors,
	}
}

func (p *Plugin) runResolveProductionAuthors(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) (retErr error) {
	dryRun, err := opmode.ParseDryRun("maintenance.resolve-production-authors", raw)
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

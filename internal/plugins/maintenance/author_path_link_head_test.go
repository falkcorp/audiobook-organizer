// file: internal/plugins/maintenance/author_path_link_head_test.go
// version: 1.0.0
// guid: c6b152b2-ec45-4462-86ed-06f99ca6622e
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) authorPathLinkDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.author-path-link",
		Preview:     sdk.PreviewSpec{Params: authorPathLinkParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Link path-derived authors to author rows",
		Description: authorPathLinkHelp,
		// Idempotent: a linked book has a non-nil scalar and is out of the
		// population, so a restart re-plans from current state.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.author-path-link",
		Writes:          []sdk.Resource{sdk.ResBooks, sdk.ResAuthors},
		Reads:           []sdk.Resource{sdk.ResBooks, sdk.ResAuthors},
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runAuthorPathLink,
	}
}

func (p *Plugin) runAuthorPathLink(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params authorPathLinkParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.author-path-link: decode params: %w", err)
		}
	}
	if _, err := opmode.ResolveDryRun("maintenance.author-path-link", params.DryRun, params.DryRunCamel); err != nil {
		return err
	}
	if err := authorPathLinkCheckAliases(params); err != nil {
		return err
	}
	result, err := p.authorPathLink(ctx, params, reporter)
	if result != nil {
		if serr := registry.ReporterSetResult(reporter, result); serr != nil {
			reporter.Logger().Debug("author-path-link: result not persisted", "err", serr)
		}
	}
	return err
}

func (p *Plugin) authorPathLink(ctx context.Context, params authorPathLinkParams, reporter sdk.Reporter) (*authorPathLinkResult, error) {
	store := p.deps.OpsStore()
	if store == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	dryRun, err := opmode.ResolveDryRun("maintenance.author-path-link", params.DryRun, params.DryRunCamel)
	if err != nil {
		return nil, err
	}
	env := authorPathLinkEnv{
		t6g1Env: t6g1HeadEnv(reporter, !dryRun),
		Store:   store,
		Writer:  t6g1HeadWriter{store},
		// The owner-manual check's readers. Tags come from their own accessor:
		// OpsStore does not carry them.
		ManualOnly:             applygate.ManualOnlyReaders{Files: store, Series: store, Authors: store, Tags: p.deps.BookTagReader()},
		Items:                  t6g1HeadItems(reporter),
		AcquireStandDown:       p.t6g1HeadStandDown(reporter),
		InvalidateAuthorsCache: p.deps.InvalidateAuthorsCache,
		InvalidateDedupCache:   p.deps.InvalidateDedupCache,
	}
	return authorPathLinkCore(ctx, params, env)
}

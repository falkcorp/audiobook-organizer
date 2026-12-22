// file: internal/plugins/maintenance/author_id_repair_head_test.go
// guid: ee0776e6-8509-4f85-b17d-1a96de04801c

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	"github.com/falkcorp/audiobook-organizer/internal/authormerge"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) authorIDRepairDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:          "maintenance.author-id-repair",
		Preview:     sdk.PreviewSpec{Params: authorIDRepairParams{}},
		Liveness:    sdk.LivenessManual,
		Plugin:      "maintenance",
		DisplayName: "Repair dangling and duplicate author ids",
		Description: authorIDRepairHelp,
		// Idempotent: after an apply there is nothing dangling and one row per
		// cluster, so a restart re-plans from current state.
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.author-id-repair",
		Writes:          []sdk.Resource{sdk.ResBooks, sdk.ResAuthors},
		Reads:           []sdk.Resource{sdk.ResBooks, sdk.ResAuthors},
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runAuthorIDRepair,
	}
}

func (p *Plugin) runAuthorIDRepair(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
	var params authorIDRepairParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.author-id-repair: decode params: %w", err)
		}
	}
	if _, err := opmode.ResolveDryRun("maintenance.author-id-repair", params.DryRun, params.DryRunCamel); err != nil {
		return err
	}
	result, err := p.authorIDRepair(ctx, params, reporter)
	if result != nil {
		if serr := registry.ReporterSetResult(reporter, result); serr != nil {
			reporter.Logger().Debug("author-id-repair: result not persisted", "err", serr)
		}
	}
	return err
}

func (p *Plugin) authorIDRepair(ctx context.Context, params authorIDRepairParams, reporter sdk.Reporter) (*authorIDRepairResult, error) {
	store := p.deps.OpsStore()
	if store == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	dryRun, err := opmode.ResolveDryRun("maintenance.author-id-repair", params.DryRun, params.DryRunCamel)
	if err != nil {
		return nil, err
	}
	env := authorIDRepairEnv{
		t6g1Env:                t6g1HeadEnv(reporter, !dryRun),
		Store:                  t6g1HeadStore{store},
		Writer:                 t6g1HeadWriter{store},
		ManualOnly:             applygate.ManualOnlyReaders{Files: store, Series: store, Authors: store, Tags: p.deps.BookTagReader()},
		Items:                  t6g1HeadItems(reporter),
		AcquireStandDown:       p.t6g1HeadStandDown(reporter),
		InvalidateAuthorsCache: p.deps.InvalidateAuthorsCache,
		InvalidateDedupCache:   p.deps.InvalidateDedupCache,
	}
	return authorIDRepairCore(ctx, params, env)
}

// JournalStep is authormerge.Step over the plugin's store.
func (w t6g1HeadWriter) JournalStep(opID string, row *database.OperationChange) (func() error, error) {
	return authormerge.Step(w.OpsStore, opID, row)
}

// file: internal/plugins/maintenance/title_backfill_head_test.go
// version: 1.0.0
// guid: b442928e-c299-4e56-9cb4-0877aa92a4a7
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

type titleBackfillParams struct {
	// DryRun defaults to TRUE when omitted (opmode.ResolveDryRun): a request
	// that states no mode is a preview. dry_run is accepted as an alias, and
	// sending both with different values is refused rather than guessed.
	DryRun      *bool `json:"dryRun,omitempty"`
	DryRunSnake *bool `json:"dry_run,omitempty"`
}

func (p *Plugin) titleBackfillDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.title-backfill",
		Preview:         sdk.PreviewSpec{Params: titleBackfillParams{}},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Strip chapter prefixes from book titles",
		Description:     titleBackfillHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.title-backfill",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         30 * time.Minute,
		Schedule:        nil,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runTitleBackfill,
	}
}

func (p *Plugin) runTitleBackfill(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params titleBackfillParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun("maintenance.title-backfill", params.DryRunSnake, params.DryRun)
	if err != nil {
		return err
	}

	env := titleBackfillEnv{t6g7Env: t6g7HeadEnv(reporter, !dryRun)}
	if store := p.deps.OpsStore(); store != nil {
		env.Store = store
		env.Writer = store
	}
	return titleBackfillCore(ctx, dryRun, env)
}

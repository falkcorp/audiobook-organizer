// file: internal/plugins/maintenance/title_repair_head_test.go
// version: 1.0.0
// guid: 42433e5b-0e7a-479c-a808-76af31c2617f
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// titleRepairParams controls maintenance.title-repair. Dry-run is the default:
// nothing is written unless apply=true.
type titleRepairParams struct {
	Apply bool `json:"apply"`
}

func (p *Plugin) titleRepairDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.title-repair",
		Preview:         sdk.PreviewSpec{Params: titleRepairParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Repair leaked chapter-tag titles (CONS-17b)",
		Description:     titleRepairHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.title-repair",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         4 * time.Hour,
		Schedule:        nil,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runTitleRepair,
	}
}

func (p *Plugin) runTitleRepair(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params titleRepairParams // Apply=false → dry-run (safe default)
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}

	env := titleRepairEnv{
		t6g7Env: t6g7HeadEnv(reporter, params.Apply),
		AgreedTitle: func(dir string) (string, bool) {
			return metadata.AgreedChapterTitle(dir, config.Snapshot().SupportedExtensions)
		},
	}
	if store := p.deps.OpsStore(); store != nil {
		env.Store = store
		env.Writer = store
	}
	return titleRepairCore(ctx, params.Apply, env)
}

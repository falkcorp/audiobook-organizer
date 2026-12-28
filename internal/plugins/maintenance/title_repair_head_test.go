// file: internal/plugins/maintenance/title_repair_head_test.go
// guid: 42433e5b-0e7a-479c-a808-76af31c2617f

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// titleRepairParams controls maintenance.title-repair. Dry-run is the default:
// nothing is written unless apply=true.
type titleRepairParams struct {
	Apply bool `json:"apply"`
}

func (p *Plugin) titleRepairDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.title-repair",
		Preview: previewtest.PreviewSpec{Params: titleRepairParams{}},
		Timeout: 4 * time.Hour,
		Run:     p.runTitleRepair,
	}
}

func (p *Plugin) runTitleRepair(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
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

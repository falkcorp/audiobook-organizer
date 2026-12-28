// file: internal/plugins/maintenance/repair_transcribe_status_head_test.go
// guid: acbdc6f0-f8fa-4f38-b42c-5ed14d1c469e

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

func (p *Plugin) repairTranscribeStatusDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.repair-transcribe-status",
		Preview: previewtest.PreviewSpec{Params: repairStatusParams{}},
		Timeout: 2 * time.Hour,
		Run:     p.runRepairTranscribeStatus,
	}
}

func (p *Plugin) runRepairTranscribeStatus(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}

	var params repairStatusParams
	if len(rawParams) > 0 {
		if err := json.Unmarshal(rawParams, &params); err != nil {
			return fmt.Errorf("maintenance.repair-transcribe-status: decode params: %w", err)
		}
	}
	dryRun, err := opmode.ResolveDryRun("maintenance.repair-transcribe-status", params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	return repairTranscribeStatusCore(ctx, params.LastBookID, dryRun, repairTranscribeStatusEnv{
		t6g6Env: t6g6HeadEnv(reporter, !dryRun),
		Store:   store,
		Writer:  store,
	})
}

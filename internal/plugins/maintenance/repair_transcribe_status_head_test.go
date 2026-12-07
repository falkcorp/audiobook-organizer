// file: internal/plugins/maintenance/repair_transcribe_status_head_test.go
// version: 1.0.0
// guid: acbdc6f0-f8fa-4f38-b42c-5ed14d1c469e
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

func (p *Plugin) repairTranscribeStatusDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.repair-transcribe-status",
		Preview:         sdk.PreviewSpec{Params: repairStatusParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     "Repair transcribe status after a transport outage",
		Description:     repairTranscribeStatusHelp,
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  "maintenance.repair-transcribe-status",
		// GetBookByID→mutate→UpdateBook whole-row write-back on Book rows.
		Writes:          []sdk.Resource{sdk.ResBooks},
		Cancellable:     true,
		Isolate:         false,
		Timeout:         2 * time.Hour,
		ProgressTimeout: 5 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runRepairTranscribeStatus,
	}
}

func (p *Plugin) runRepairTranscribeStatus(ctx context.Context, rawParams json.RawMessage, reporter sdk.Reporter) error {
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

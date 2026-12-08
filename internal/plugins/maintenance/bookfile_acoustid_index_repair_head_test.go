// file: internal/plugins/maintenance/bookfile_acoustid_index_repair_head_test.go
// version: 1.0.0
// guid: 0d2639fa-4fae-41e9-af13-8323643424a0
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) bookFileAcoustIDIndexRepairDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              bookFileAcoustIDIndexRepairID,
		Preview:         sdk.PreviewSpec{Params: opmode.DryRunParams{}},
		Liveness:        sdk.LivenessRunItems,
		Plugin:          "maintenance",
		DisplayName:     t6g2BookFileAcoustIDIndexRepairTitle,
		Description:     t6g2BookFileAcoustIDIndexRepairHelp,
		ResumePolicy:    sdk.ResumeRestart,
		DefaultPriority: sdk.PriorityLow,
		ConcurrencyKey:  bookFileAcoustIDIndexRepairID,
		Writes:          []sdk.Resource{sdk.ResBookFiles},
		Reads:           []sdk.Resource{sdk.ResBookFiles},
		Cancellable:     true,
		Timeout:         60 * time.Minute,
		Capabilities:    []sdk.Capability{sdk.CapLibraryRead, sdk.CapLibraryWrite},
		Run:             p.runBookFileAcoustIDIndexRepair,
	}
}

func (p *Plugin) runBookFileAcoustIDIndexRepair(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params acoustIDRepairParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("%s: invalid params: %w", bookFileAcoustIDIndexRepairID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(bookFileAcoustIDIndexRepairID, params.DryRun, params.DryRunCamel)
	if err != nil {
		return err
	}
	store := p.deps.OpsStore()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	env := headT6G2Wire(headT6G2Env(p, reporter), p, store)
	env.Checkpoint = reporter.Checkpoint
	env.Items = headT6G2Items(reporter, runtime.NumCPU())
	_, err = runBookFileAcoustIDIndexRepairCore(ctx, t6g2AcoustIDRepairRun{Params: params, DryRun: dryRun}, env)
	return err
}

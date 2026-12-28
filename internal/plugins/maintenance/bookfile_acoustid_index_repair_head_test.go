// file: internal/plugins/maintenance/bookfile_acoustid_index_repair_head_test.go
// guid: 0d2639fa-4fae-41e9-af13-8323643424a0

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"runtime"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

func (p *Plugin) bookFileAcoustIDIndexRepairDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      bookFileAcoustIDIndexRepairID,
		Preview: previewtest.PreviewSpec{Params: opmode.DryRunParams{}},
		Timeout: 60 * time.Minute,
		Run:     p.runBookFileAcoustIDIndexRepair,
	}
}

func (p *Plugin) runBookFileAcoustIDIndexRepair(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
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

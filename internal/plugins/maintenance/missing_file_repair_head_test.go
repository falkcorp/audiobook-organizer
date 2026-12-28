// file: internal/plugins/maintenance/missing_file_repair_head_test.go
// guid: 8463facd-08fc-4cf3-a4b6-2b38d2038a94

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

func (p *Plugin) missingFileRepairDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.missing-file-repair",
		Timeout: 2 * time.Hour,
		Run:     p.runMissingFileRepair,
	}
}

func (p *Plugin) runMissingFileRepair(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	// Decode first: a bad body must fail the op before the store is touched.
	var params missingFileRepairParams
	if err := decodeOpParams(rawParams, &params); err != nil {
		return fmt.Errorf("missing-file-repair: parse params: %w", err)
	}

	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}

	env := missingFileRepairEnv{t6g5Base: p.t6g5HeadBase(ctx, reporter, false), Items: t6g5HeadItems(reporter)}
	_, err := runMissingFileRepairCore(ctx, params, env)
	return err
}

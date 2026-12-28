// file: internal/plugins/maintenance/missing_file_repoint_head_test.go
// guid: f33525d8-9044-4a5b-95f3-d41623b6363d

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"
)

func (p *Plugin) missingFileRepointDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.missing-file-repoint",
		Preview: previewtest.PreviewSpec{Params: missingFileRepointParams{}},
		// 4h, the retired job's budget (maintenance.DefaultPolicy). The undeclared
		// default is 120 minutes, which would be a regression for the job's callers on
		// a full-library pass over a NAS. LivenessRunItems is a stall watchdog, not a
		// run-length bound, so it does not substitute for this.
		Timeout: 4 * time.Hour,
		Run: func(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
			return p.runMissingFileRepoint(ctx, raw, reporter)
		},
	}
}

// runMissingFileRepoint is the v2 shell: HEAD's strict params decode and its
// "database not initialized" check, then the shared core.
func (p *Plugin) runMissingFileRepoint(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
	var params missingFileRepointParams
	if err := decodeOpParams(rawParams, &params); err != nil {
		return fmt.Errorf("missing-file-repoint: decode params: %w", err)
	}
	if p.deps.OpsStore() == nil {
		return fmt.Errorf("database not initialized")
	}
	env := missingFileRepointEnv{
		t6g5Base: p.t6g5HeadBase(ctx, reporter, params.Apply),
		Items:    t6g5HeadItems(reporter),
		Lease:    p.t6g5HeadLease(reporter),
	}
	_, err := runMissingFileRepointCore(ctx, params, env)
	return err
}

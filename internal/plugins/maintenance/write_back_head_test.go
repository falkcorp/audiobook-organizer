// file: internal/plugins/maintenance/write_back_head_test.go
// version: 1.0.0
// guid: 8c76f110-7118-4908-a2ec-552fbe0aa9ed
// last-edited: 2026-12-07

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

func (p *Plugin) bulkWriteBackDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID:              "maintenance.bulk-write-back",
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Bulk write-back",
		Description:     bulkWriteBackHelp,
		ResumePolicy:    sdk.ResumeRequeue,
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  "maintenance.bulk-write-back",
		Cancellable:     true,
		Isolate:         false,
		Timeout:         240 * time.Minute,
		Schedule:        nil,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead, sdk.CapLibraryWrite, sdk.CapFilesRead, sdk.CapFilesWrite,
		},
		Run: p.runBulkWriteBack,
	}
}

func (p *Plugin) runBulkWriteBack(ctx context.Context, raw json.RawMessage, reporter sdk.Reporter) error {
	var params BulkWriteBackParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &params); err != nil {
			return fmt.Errorf("invalid params: %w", err)
		}
	}
	env := bulkWriteBackEnv{t6g7Env: t6g7HeadEnv(reporter, true), Writer: p.deps, Hold: p.t6g7HeadHold(reporter)}
	// HEAD hands the server the id the run's context carries, not the reporter's.
	env.OpID = ctxOpID(ctx)
	return bulkWriteBackCore(ctx, params, env)
}

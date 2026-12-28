// file: internal/plugins/maintenance/write_back_head_test.go
// guid: 8c76f110-7118-4908-a2ec-552fbe0aa9ed

package maintenance

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

func (p *Plugin) bulkWriteBackDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.bulk-write-back",
		Timeout: 240 * time.Minute,
		Run:     p.runBulkWriteBack,
	}
}

func (p *Plugin) runBulkWriteBack(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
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

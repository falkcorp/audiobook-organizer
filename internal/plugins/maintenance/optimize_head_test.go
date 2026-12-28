// file: internal/plugins/maintenance/optimize_head_test.go
// guid: 258da820-1f01-4478-8b0b-902f55161383

package maintenance

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// optimizeDef returns the OperationDef for maintenance.library-optimize
// (registered as library.optimize until 2026-09-25).
func (p *Plugin) optimizeDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      "maintenance.library-optimize",
		Timeout: 36 * time.Hour,
		Run:     p.runOptimize,
	}
}

func (p *Plugin) runOptimize(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
	ops := p.deps.(interface {
		EnqueueOp(ctx context.Context, defID string, params any) (string, error)
		WaitForOp(ctx context.Context, opID string) error
	})
	env := optimizeEnv{
		t6g6Env: t6g6HeadEnv(reporter, true),
		Enqueue: ops.EnqueueOp,
		Wait:    ops.WaitForOp,
	}
	env.OpID = ctxOpID(ctx)
	return optimizeCore(ctx, env)
}

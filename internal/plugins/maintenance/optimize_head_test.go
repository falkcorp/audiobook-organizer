// file: internal/plugins/maintenance/optimize_head_test.go
// guid: 258da820-1f01-4478-8b0b-902f55161383

package maintenance

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/operations/childop"
	"time"

	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// optimizeDef returns the OperationDef for maintenance.library-optimize
// (registered as library.optimize until 2026-09-25).
func (p *Plugin) optimizeDef() sdk.OperationDef {
	return sdk.OperationDef{
		ID: "maintenance.library-optimize",
		// Renamed 2026-09-25 (naming audit class 8): a sweep of maintenance ops is a maintenance op.
		FormerIDs:       []string{"library.optimize"},
		Liveness:        sdk.LivenessManual,
		Plugin:          "maintenance",
		DisplayName:     "Library optimize sweep",
		Description:     optimizeHelp,
		ResumePolicy:    sdk.ResumeDrop,
		DefaultPriority: sdk.PriorityNormal,
		ConcurrencyKey:  "maintenance.library-optimize",
		Cancellable:     true,
		Timeout:         36 * time.Hour,
		// The sweep reports progress only by relaying what its running child
		// writes (see relayChildProgress), so its own watchdog budget must be at
		// least the longest silence a child is allowed. maintenance.temp-file-
		// cleanup is LivenessNone and reports nothing while it walks, so its
		// whole budget can be silence; optimizeProgressTimeout is derived from
		// it so the two cannot drift. The acoustid children report on the
		// 5-minute default. A hung child is still caught by its own watchdog
		// first.
		ProgressTimeout: optimizeProgressTimeout,
		Capabilities: []sdk.Capability{
			sdk.CapLibraryRead,
			sdk.CapLibraryWrite,
			sdk.CapFilesRead,
			sdk.CapFilesWrite,
			sdk.CapFilesExecute,
			sdk.CapSubprocessSpawn,
		},
		Run: p.runOptimize,
	}
}

func (p *Plugin) runOptimize(ctx context.Context, _ json.RawMessage, reporter sdk.Reporter) error {
	ops := p.deps.(interface {
		EnqueueOp(ctx context.Context, defID string, params any) (string, error)
		WaitForOp(ctx context.Context, opID string, onObserve func(childop.Observation)) error
	})
	env := optimizeEnv{
		t6g6Env: t6g6HeadEnv(reporter, true),
		Enqueue: ops.EnqueueOp,
		Wait:    ops.WaitForOp,
	}
	env.OpID = ctxOpID(ctx)
	return optimizeCore(ctx, env)
}

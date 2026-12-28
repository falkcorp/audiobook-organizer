// file: internal/server/ai_scan_apply_op_head_test.go
// guid: 0f28c718-c4f3-4d17-8a05-5c1452462221

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"
)

// RegisterAIScanApplyOp registers the "ai.author-scan-apply" v2 OperationDef.
func (s *Server) RegisterAIScanApplyOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.aiScanApplyDef())
}

// aiScanApplyDef is HEAD's definition; its rationale is on aiScanApplyNative.
func (s *Server) aiScanApplyDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      handlers.AIScanApplyDefID,
		Preview: previewtest.PreviewSpec{Params: handlers.AIScanApplyOpParams{}},
		Timeout: 2 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p handlers.AIScanApplyOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("ai.author-scan-apply: decode params: %w", err)
				}
			}
			// Omitted means a preview (owner rule 2026-09-25); the HTTP handler
			// sends dry_run=false for a real apply.
			dryRun, modeErr := opmode.ResolveDryRun(handlers.AIScanApplyDefID, p.DryRun, p.DryRunCamel)
			if modeErr != nil {
				return modeErr
			}
			if p.ScanID == 0 {
				return fmt.Errorf("ai.author-scan-apply: scan_id is required")
			}
			h := headAIScanApply{s: s}
			env := aiScanApplyEnv{t7Env: t7HeadEnv(reporter, !dryRun), Store: h, Writer: h, StandDown: s.t7HeadAuthorStandDown(taskkit.OpID(reporter))}
			_, err := aiScanApplyCore(ctx, p, dryRun, env)
			return err
		},
	}
}

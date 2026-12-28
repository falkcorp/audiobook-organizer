// file: internal/server/diagnostics_ai_ops_head_test.go
// guid: 90315da1-5599-4956-a4cd-6c6d0152312a

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/mediacore/tasks"
)

// RegisterDiagnosticsAIOp registers the "diagnostics.ai-analyze" v2 OperationDef.
func (s *Server) RegisterDiagnosticsAIOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.diagnosticsAIDef())
}

// diagnosticsAIDef is HEAD's definition; its rationale is on diagnosticsAINative.
func (s *Server) diagnosticsAIDef() headops.OperationDef {
	return headops.OperationDef{
		ID: handlers.DiagnosticsAIDefID,
		// A batch may legitimately run for 24h; this is the kernel's ceiling.
		Timeout: tasks.MaxTimeout,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p handlers.DiagnosticsAIOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("diagnostics.ai-analyze: decode params: %w", err)
				}
			}
			env := diagnosticsAIEnv{t7Env: t7HeadCheckpointing(t7HeadEnv(reporter, true), reporter), Store: headDiagnosticsAIStore{s: s},
				Batch: func() (diagnosticsAIBatchAPI, error) { return diagnosticsAIBatchFor(s) }}
			_, err := diagnosticsAICore(ctx, p, env)
			return err
		},
	}
}

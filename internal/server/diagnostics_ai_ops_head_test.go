// file: internal/server/diagnostics_ai_ops_head_test.go
// guid: 90315da1-5599-4956-a4cd-6c6d0152312a

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/mediacore/tasks"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterDiagnosticsAIOp registers the "diagnostics.ai-analyze" v2 OperationDef.
func (s *Server) RegisterDiagnosticsAIOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.diagnosticsAIDef())
}

// diagnosticsAIDef is HEAD's definition; its rationale is on diagnosticsAINative.
func (s *Server) diagnosticsAIDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              handlers.DiagnosticsAIDefID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "diagnostics",
		DisplayName:     "AI Diagnostics Analysis",
		Description:     "Submits a diagnostics export as an AI batch and collects the analysis.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		// A batch may legitimately run for 24h; this is the kernel's ceiling.
		Timeout: tasks.MaxTimeout,
		// Set explicitly for the reason recorded on diagnostics.export: the
		// watchdog's default is 5 minutes, which silently overrides a longer
		// Timeout. The poll loop below reports once per interval, so three
		// consecutive missed polls is the real "this run is wedged" signal.
		ProgressTimeout: 3 * diagAIPollInterval,
		// Resume in place after a restart: the run checkpoints its batch id
		// the moment OpenAI accepts the batch, the registry merges it into the
		// params, and the resumed run polls that batch instead of paying for a
		// second one and orphaning the first one's results. A run killed
		// before the batch existed has no checkpoint and starts over, which
		// submits nothing twice.
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: handlers.DiagnosticsAIDefID,
		Permissions:    []auth.Permission{auth.PermSettingsManage},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapNetworkOpenAI},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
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

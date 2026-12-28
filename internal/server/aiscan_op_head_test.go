// file: internal/server/aiscan_op_head_test.go
// guid: 126b627f-df5b-41ad-af0d-fa10060fc3b4

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterAIAuthorScanOp registers the "ai.author-scan" v2 OperationDef.
func (s *Server) RegisterAIAuthorScanOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.aiAuthorScanDef())
}

// aiAuthorScanDef is HEAD's definition; its rationale is on aiAuthorScanNative.
func (s *Server) aiAuthorScanDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              aiAuthorScanOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "ai",
		DisplayName:     "AI Author Scan",
		Description:     "Multi-pass AI scan of the author list that proposes duplicate-author merges.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,

		// A batch-mode scan is held by OpenAI, which allows up to 24h. This is
		// the registry's ceiling, not a guess.
		Timeout: 24 * time.Hour,

		// ResumeRestart, not ResumeDrop like its ai.* siblings. Those siblings do
		// all their work inside Run, so an interrupted one has nothing left to
		// rejoin. A scan does: OpenAI is still holding a batch scan's jobs, and a
		// realtime scan has persisted every chunk it finished. RunScan decides
		// from PERSISTED phase state, per phase, what still has to run.
		//
		// RESUME AUDIT 2026-09-11 (c), revised 2026-09-19: kept, with no
		// reporter.Checkpoint, and that is correct here. The checkpoint this op
		// needs lives in the ai_scans store: drive (internal/aiscan/pipeline.go)
		// reads the phase rows — pending phases launch; a realtime full_scan
		// continues from its persisted chunks and re-requests none of them; a
		// submitted batch re-attaches to the job OpenAI holds; a batch phase that
		// died mid-submit or whose CreateBatch errored ("submitting") re-attaches
		// by batch metadata, resubmits only on a confirmed absence, and stays
		// "submitting" while the lookup is inconclusive; finished phases feed
		// enrichment and cross-validation, which replace rather than append
		// their results. The only param, scan_id, never changes.
		//
		// A restart must not look like a cancel. The registry cancels running
		// ops on shutdown with registry.ErrShutdown as the context cause, and
		// RunScan then returns WITHOUT CancelScan: the batches keep running at
		// OpenAI and the phases keep their state for the resumed run. Only an
		// operator cancel or the op timeout (a cause other than ErrShutdown)
		// cancels the batches and marks the scan canceled.
		ResumePolicy: opsregistry.ResumeRestart,

		// Serializes scans. Two could previously run at once; a second now
		// queues. Deliberate: this is a paid whole-library LLM pass, and two
		// concurrent ones are almost always a double-click, not an intent.
		ConcurrencyKey: aiAuthorScanOpID,

		Permissions:  []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapNetworkOpenAI},

		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p aiAuthorScanParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("ai.author-scan: decode params: %w", err)
				}
			}
			env := aiAuthorScanEnv{t7Env: t7HeadEnv(reporter, true)}
			if s.pipelineManager != nil {
				env.Writer = headAIAuthorScanWriter{pm: s.pipelineManager}
			}
			return aiAuthorScanCore(ctx, p, env)
		},
	}
}

// file: internal/server/aiscan_op_head_test.go
// guid: 126b627f-df5b-41ad-af0d-fa10060fc3b4

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterAIAuthorScanOp registers the "ai.author-scan" v2 OperationDef.
func (s *Server) RegisterAIAuthorScanOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.aiAuthorScanDef())
}

// aiAuthorScanDef is HEAD's definition; its rationale is on aiAuthorScanNative.
func (s *Server) aiAuthorScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID: aiAuthorScanOpID,

		// A batch-mode scan is held by OpenAI, which allows up to 24h. This is
		// the registry's ceiling, not a guess.
		Timeout: 24 * time.Hour,

		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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

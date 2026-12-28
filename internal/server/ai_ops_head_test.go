// file: internal/server/ai_ops_head_test.go
// guid: e7ab6078-87fa-491e-8f43-de2dead84d4e

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterAIAuthorReviewOp registers the "ai.author-review" v2 OperationDef.
func (s *Server) RegisterAIAuthorReviewOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.aiAuthorReviewDef())
}

// RegisterAIAuthorMergeApplyOp registers the "ai.author-merge-apply" v2 OperationDef.
func (s *Server) RegisterAIAuthorMergeApplyOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.aiMergeApplyDef())
}

// aiAuthorReviewDef is HEAD's definition; its rationale is on aiAuthorReviewNative.
func (s *Server) aiAuthorReviewDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      handlers.AIAuthorReviewDefID,
		Timeout: 2 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p handlers.AIReviewOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("ai.author-review: decode params: %w", err)
				}
			}
			_, err := aiAuthorReviewCore(ctx, p, aiAuthorReviewEnv{t7Env: t7HeadEnv(reporter, true), Store: s.Ops(), AI: s.aiParserOrDisabled()})
			return err
		},
	}
}

// aiMergeApplyDef is HEAD's definition; its rationale is on aiMergeApplyNative.
func (s *Server) aiMergeApplyDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      handlers.AIAuthorMergeApplyDefID,
		Timeout: 1 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
			var p handlers.AIMergeApplyOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("ai.author-merge-apply: decode params: %w", err)
				}
			}
			h := headAIMergeApply{ServerOpsStore: s.Ops(), s: s}
			return aiMergeApplyCore(ctx, p, aiMergeApplyEnv{t7Env: t7HeadEnv(reporter, true), Store: h, Writer: h})
		},
	}
}

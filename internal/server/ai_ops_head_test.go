// file: internal/server/ai_ops_head_test.go
// guid: e7ab6078-87fa-491e-8f43-de2dead84d4e

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterAIAuthorReviewOp registers the "ai.author-review" v2 OperationDef.
func (s *Server) RegisterAIAuthorReviewOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.aiAuthorReviewDef())
}

// RegisterAIAuthorMergeApplyOp registers the "ai.author-merge-apply" v2 OperationDef.
func (s *Server) RegisterAIAuthorMergeApplyOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.aiMergeApplyDef())
}

// aiAuthorReviewDef is HEAD's definition; its rationale is on aiAuthorReviewNative.
func (s *Server) aiAuthorReviewDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              handlers.AIAuthorReviewDefID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "ai",
		DisplayName:     "AI Author Duplicate Review",
		Description:     "Uses AI to review and identify duplicate author entries in the library.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// ResumeRequeue: the review writes no store row, so a re-run after a restart only
		// repeats the AI calls.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: handlers.AIAuthorReviewDefID,
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapNetworkOpenAI},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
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
func (s *Server) aiMergeApplyDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              handlers.AIAuthorMergeApplyDefID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "ai",
		DisplayName:     "AI Author Merge Apply",
		Description:     "Applies AI-suggested author merge, rename, alias, and split actions to the library.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         1 * time.Hour,
		// Re-run from the start after a restart (the native kind derives
		// ResumeFromZero): a rename writes the same name again, a merge or
		// alias of a variant already merge-deleted reads its tombstone and
		// does nothing, and a re-run's alias step skips that variant rather
		// than aliasing the kept author to its own name.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: handlers.AIAuthorMergeApplyDefID,
		Permissions:    []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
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

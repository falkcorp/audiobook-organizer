// file: internal/server/library_ai_parse_op_head_test.go
// guid: 0333b6f1-6e6b-46f1-b70d-d0baf4324c97

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterLibraryAIParseOp adds library.ai-parse's run shell.
func (s *Server) RegisterLibraryAIParseOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.libraryAIParseDef())
}

// libraryAIParseDef is HEAD's definition; its rationale is on libraryAIParseNative.
func (s *Server) libraryAIParseDef() headops.OperationDef {
	return headops.OperationDef{
		ID: libraryAIParseOpID,
		// 4h. One operation is aiParseEnqueueChunk (200) books, split by
		// ai_batch_phase into calls of ai_backend.parse_batch_size (default 20)
		// with a 2s delay between them: ~10 calls plus 20s of pacing at the
		// default -- minutes, not hours, against a healthy backend.
		//
		// The call count is NOT fixed, and that matters for this ceiling. A
		// CPU-only backend needs a much smaller batch to fit its per-batch
		// deadline, and 200 books at parse_batch_size=4 is 50 calls, not 10.
		// Worst case within the clamps: 50 calls x the 4m timeout ceiling is
		// still comfortably inside 4h, so the ceiling holds across the whole
		// configurable range rather than only at the default.
		Timeout: 4 * time.Hour,
		Run: func(ctx context.Context, params json.RawMessage, reporter taskkit.Reporter) error {
			var p libraryAIParseParams
			if len(params) > 0 {
				if err := json.Unmarshal(params, &p); err != nil {
					return fmt.Errorf("decode params for library.ai-parse: %w", err)
				}
			}
			return libraryAIParseCore(ctx, p, libraryAIParseEnv{t7Env: t7HeadEnv(reporter, true), Writer: headLibraryAIParseWriter{}})
		},
	}
}

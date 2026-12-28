// file: internal/server/library_size_refresh_op_head_test.go
// guid: 4626130e-79c3-4a29-b15c-36abf4572d99

package server

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterLibrarySizeRefreshOp registers the "library.size-refresh"
// OperationDef. The op invalidates the package-level size cache and then
// calls calculateLibrarySizes to repopulate it from a fresh filesystem
// walk. Used by both the manual /scheduler trigger and the nightly
// maintenance.window run.
func (s *Server) RegisterLibrarySizeRefreshOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.librarySizeRefreshDef())
}

// librarySizeRefreshDef is HEAD's definition; its rationale is on librarySizeRefreshNative.
func (s *Server) librarySizeRefreshDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      librarySizeRefreshOpID,
		Timeout: 2 * time.Hour,
		Run: func(ctx context.Context, _ json.RawMessage, reporter taskkit.Reporter) error {
			env := librarySizeRefreshEnv{t7Env: t7HeadEnv(reporter, true)}
			return librarySizeRefreshCore(ctx, env)
		},
	}
}

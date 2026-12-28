// file: internal/server/library_size_refresh_op_head_test.go
// guid: 4626130e-79c3-4a29-b15c-36abf4572d99

package server

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterLibrarySizeRefreshOp registers the "library.size-refresh"
// OperationDef. The op invalidates the package-level size cache and then
// calls calculateLibrarySizes to repopulate it from a fresh filesystem
// walk. Used by both the manual /scheduler trigger and the nightly
// maintenance.window run.
func (s *Server) RegisterLibrarySizeRefreshOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.librarySizeRefreshDef())
}

// librarySizeRefreshDef is HEAD's definition; its rationale is on librarySizeRefreshNative.
func (s *Server) librarySizeRefreshDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              librarySizeRefreshOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Library Size Refresh",
		Description:     "Walk the library + import-path trees to refresh on-disk size cache.",
		DefaultPriority: opsregistry.PriorityLow,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// ResumeRequeue: read-only, and the cache it fills is in memory, so a re-run after a
		// restart is exactly what is wanted.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "library.size-refresh",
		Permissions:    []auth.Permission{auth.PermSettingsManage},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead},
		Run: func(ctx context.Context, _ json.RawMessage, reporter opsregistry.Reporter) error {
			env := librarySizeRefreshEnv{t7Env: t7HeadEnv(reporter, true)}
			return librarySizeRefreshCore(ctx, env)
		},
	}
}

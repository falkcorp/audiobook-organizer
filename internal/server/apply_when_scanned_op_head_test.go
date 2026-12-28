// file: internal/server/apply_when_scanned_op_head_test.go
// guid: 2c4bd639-27b8-4272-ae2e-a81d3085ca3e

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterApplyWhenScannedOp registers metadata.apply-when-scanned and
// library.organize-when-scanned.
func (s *Server) RegisterApplyWhenScannedOp(reg *opsregistry.Registry) error {
	if err := reg.RegisterOp(s.applyWhenScannedDef()); err != nil {
		return err
	}
	return reg.RegisterOp(s.organizeWhenScannedDef())
}

// applyWhenScannedDef is metadata.apply-when-scanned.
func (s *Server) applyWhenScannedDef() opsregistry.OperationDef {
	return s.whenScannedDef(applyWhenScannedOpID, "metadata", applyWhenScannedTitle, applyWhenScannedHelp,
		auth.PermLibraryEditMetadata, acceptsApplyKind)
}

// organizeWhenScannedDef is library.organize-when-scanned.
func (s *Server) organizeWhenScannedDef() opsregistry.OperationDef {
	return s.whenScannedDef(organizeWhenScannedOpID, "library", organizeWhenScannedTitle, organizeWhenScannedHelp,
		auth.PermLibraryOrganize, acceptsOrganizeKind)
}

// whenScannedDef is one of the two queued-behind-the-scan defs. accepts says
// which kinds this def runs; any other kind fails before anything is read or
// written, so the def's permission always matches what it does.
func (s *Server) whenScannedDef(opID, plugin, display, desc string, perm auth.Permission, accepts func(kind string) bool) opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              opID,
		Preview:         opsregistry.PreviewSpec{Params: applyWhenScannedParams{}},
		Plugin:          plugin,
		DisplayName:     display,
		Description:     desc,
		DefaultPriority: opsregistry.PriorityHigh,
		Cancellable:     true,
		// Survives a restart: the user was told the change is queued.
		ResumePolicy: opsregistry.ResumeRequeue,
		Liveness:     opsregistry.LivenessManual,
		// The wait beats every 30s; the apply itself is one uninterruptible
		// call (a multi-file tag write-back can take minutes), so the gap
		// allowed after the last beat is wider than the 5m default.
		ProgressTimeout: 20 * time.Minute,
		Timeout:         6 * time.Hour,
		Permissions:     []auth.Permission{perm},
		Capabilities:    []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, raw json.RawMessage, reporter opsregistry.Reporter) error {
			var p applyWhenScannedParams
			if err := json.Unmarshal(raw, &p); err != nil {
				return fmt.Errorf("%s: decode params: %w", opID, err)
			}
			return whenScannedCore(ctx, opID, p.QueuedApply, accepts, whenScannedEnv{
				t7Env: t7HeadEnv(reporter, true),
				Live: func() (bool, error) {
					dryRun, err := opmode.ResolveDryRun(opID, p.DryRun, p.DryRunCamel)
					return !dryRun, err
				},
				Writer: headWhenScanned{s: s},
			})
		},
	}
}

// applyWhenScannedParams is HEAD's params: the queued apply plus the preview
// switch (an omitted mode is a preview).
type applyWhenScannedParams struct {
	metadatahandler.QueuedApply
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
}

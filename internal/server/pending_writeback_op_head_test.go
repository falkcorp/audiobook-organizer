// file: internal/server/pending_writeback_op_head_test.go
// guid: 55a8bf90-a61c-469d-8677-7256b1e6db15

package server

import (
	"context"
	"encoding/json"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

type pendingParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
}

func (s *Server) pendingWriteBackDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              pendingWriteBackID,
		Plugin:          "library",
		Preview:         opsregistry.PreviewSpec{Params: pendingParams{}},
		Liveness:        opsregistry.LivenessManual,
		DisplayName:     "Write pending metadata",
		Description:     "Write changed metadata to audiobook files during maintenance.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         6 * time.Hour,
		ResumePolicy:    opsregistry.ResumeRestart,
		ConcurrencyKey:  pendingWriteBackID,
		Permissions:     []auth.Permission{auth.PermLibraryEditMetadata, auth.PermLibraryOrganize},
		Capabilities:    []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, raw json.RawMessage, rep opsregistry.Reporter) error {
			var params pendingParams
			if len(raw) > 0 {
				if err := json.Unmarshal(raw, &params); err != nil {
					return err
				}
			}
			dry, err := opmode.ResolveDryRun(pendingWriteBackID, params.DryRun, params.DryRunCamel)
			if err != nil {
				return err
			}
			return pendingCore(ctx, pendingCheckpoint{}, t7HeadCheckpointing(t7HeadEnv(rep, !dry), rep), s.t7HeadMetadataStandDown(rep), pendingHead{s}, s.lockApplyBook, config.Snapshot().PendingWriteBackLimit)
		},
	}
}

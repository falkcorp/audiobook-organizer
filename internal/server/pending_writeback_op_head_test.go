// file: internal/server/pending_writeback_op_head_test.go
// guid: 55a8bf90-a61c-469d-8677-7256b1e6db15

package server

import (
	"context"
	"encoding/json"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
)

type pendingParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
}

func (s *Server) pendingWriteBackDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      pendingWriteBackID,
		Preview: previewtest.PreviewSpec{Params: pendingParams{}},
		Timeout: 6 * time.Hour,
		Run: func(ctx context.Context, raw json.RawMessage, rep taskkit.Reporter) error {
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

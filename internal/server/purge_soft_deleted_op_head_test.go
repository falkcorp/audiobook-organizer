// file: internal/server/purge_soft_deleted_op_head_test.go
// guid: 207c6638-7792-4670-9549-61dbe3dc233a

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/previewtest"
	"time"
)

// RegisterPurgeSoftDeletedOp registers library.purge-soft-deleted.
func (s *Server) RegisterPurgeSoftDeletedOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.purgeSoftDeletedDef())
}

// purgeSoftDeletedDef is HEAD's definition; its rationale is on purgeSoftDeletedNative.
func (s *Server) purgeSoftDeletedDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      purgeSoftDeletedOpID,
		Preview: previewtest.PreviewSpec{Params: PurgeSoftDeletedOpParams{}},
		Timeout: 2 * time.Hour,
		Run:     s.runPurgeSoftDeletedOp,
	}
}

func (s *Server) runPurgeSoftDeletedOp(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var p PurgeSoftDeletedOpParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("%s: decode params: %w", purgeSoftDeletedOpID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(purgeSoftDeletedOpID, p.DryRun, p.DryRunCamel)
	if err != nil {
		return err
	}
	env := purgeSoftDeletedEnv{t7Env: t7HeadEnv(reporter, !dryRun)}
	if s.audiobookService != nil {
		h := headPurgeSoftDeleted{w: s.activityWriter, svc: s.audiobookService}
		env.Store, env.Writer = h, h
	}
	_, err = purgeSoftDeletedCore(ctx, purgeSoftDeletedNativeParams{
		DeleteFiles: p.DeleteFiles, OlderThanDays: p.OlderThanDays, TrashedBefore: p.TrashedBefore,
	}, env)
	return err
}

// file: internal/server/purge_soft_deleted_op_head_test.go
// guid: 207c6638-7792-4670-9549-61dbe3dc233a

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/operations/opmode"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterPurgeSoftDeletedOp registers library.purge-soft-deleted.
func (s *Server) RegisterPurgeSoftDeletedOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.purgeSoftDeletedDef())
}

// purgeSoftDeletedDef is HEAD's definition; its rationale is on purgeSoftDeletedNative.
func (s *Server) purgeSoftDeletedDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              purgeSoftDeletedOpID,
		Preview:         opsregistry.PreviewSpec{Params: PurgeSoftDeletedOpParams{}},
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Purge soft-deleted books on demand (dry run by default)",
		Description:     "Permanently removes soft-deleted books from the trash. A book is purged only when it owns no book_file rows, is not the retired shell of a combine that can still be undone, and has no listening state it cannot carry to a live version. Dry run by default: reports how many would be purged and how many are kept, by reason, and changes nothing. A real run must be given the trashed_before the preview returned and takes no book trashed after it. The result breaks the trash down by reason.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         2 * time.Hour,
		// Nothing to resume from: the next run reclassifies the trash.
		ResumePolicy:   opsregistry.ResumeRestart,
		ConcurrencyKey: purgeSoftDeletedOpID,
		Writes:         []opsregistry.Resource{opsregistry.Resource("books")},
		Permissions:    []auth.Permission{auth.PermLibraryDelete},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run:            s.runPurgeSoftDeletedOp,
	}
}

func (s *Server) runPurgeSoftDeletedOp(ctx context.Context, raw json.RawMessage, reporter opsregistry.Reporter) error {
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

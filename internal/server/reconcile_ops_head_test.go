// file: internal/server/reconcile_ops_head_test.go
// guid: 25241b00-3a9c-41af-bb1f-94a7e4000df9

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"time"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// RegisterReconcileScanOpV2 registers the "reconcile.scan" v2 OperationDef.
func (s *Server) RegisterReconcileScanOpV2(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.reconcileScanDef())
}

// RegisterReconcileApplyOp registers the "reconcile.apply" v2 OperationDef.
func (s *Server) RegisterReconcileApplyOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.reconcileApplyDef())
}

// reconcileScanDef is HEAD's definition; its rationale is on reconcileScanNative.
func (s *Server) reconcileScanDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID: reconcileScanOpID,
		// Merged 2026-10-14 (04-P14c, D27): the nightly maintenance op of the other
		// name did the same scan and is gone. Its alias was dropped 2026-10-31
		// after a soak in which nothing used it and prod stored no run under it
		// (P14C-SOAK).
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "reconcile",
		DisplayName:     "Reconcile Scan",
		Description:     "Scan for books with missing files and match them to untracked files on disk.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		// 3h is the retired nightly op's budget, the larger of the two: the scan
		// stats every book path and hashes every untracked file, which on a large
		// library over network storage outran the survivor's old 2h.
		Timeout: 3 * time.Hour,
		// ResumeRequeue: read-only; a re-run overwrites the saved match result.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "reconcile.scan",
		Permissions:    []auth.Permission{auth.PermSettingsManage},
		// CapFilesRead: the scan stats book paths, walks the library, import and
		// iTunes trees, and reads files to hash them. The retired op declared it;
		// this def did not.
		Capabilities: []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapFilesRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			// The retired nightly op was enqueued with no params at all, and its id
			// still resolves here, so an empty payload is a valid call.
			var p reconcileScanOpParams
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("reconcile.scan: decode params: %w", err)
				}
			}
			if s.storeForWiring() == nil {
				return fmt.Errorf("reconcile.scan: database not initialized")
			}
			h := s.headReconcile()
			_, err := reconcileScanCore(ctx, reconcileScanEnv{
				t7Env:    t7HeadEnv(reporter, true),
				Store:    h,
				Activity: h.headT7Activity,
			})
			return err
		},
	}
}

// reconcileApplyDef is HEAD's definition; its rationale is on reconcileApplyNative.
func (s *Server) reconcileApplyDef() opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              reconcileApplyOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "reconcile",
		DisplayName:     "Reconcile Apply",
		Description:     "Apply a set of confirmed file-to-book reconcile matches: each book and its file row are repointed at the matched file already on disk. No file is moved, copied or deleted, and no row is deleted.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         1 * time.Hour,
		// ResumeRequeue: a book already at its path is nothing to apply, a stranded match is
		// finished from the earlier journal, and stale reads are refused.
		ResumePolicy:   opsregistry.ResumeRequeue,
		ConcurrencyKey: "reconcile.apply",
		Permissions:    []auth.Permission{auth.PermSettingsManage},
		Capabilities:   []opsregistry.Capability{opsregistry.CapLibraryRead, opsregistry.CapLibraryWrite, opsregistry.CapFilesWrite},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p reconcileApplyOpParams
			if err := json.Unmarshal(rawParams, &p); err != nil {
				return fmt.Errorf("reconcile.apply: decode params: %w", err)
			}
			if err := reconcileApplyPrecheck(p); err != nil {
				return err
			}
			if s.storeForWiring() == nil {
				return fmt.Errorf("reconcile.apply: database not initialized")
			}
			_, err := reconcileApplyCore(ctx, p, reconcileApplyEnv{
				t7Env:  t7HeadEnv(reporter, true),
				Writer: s.headReconcile(),
			})
			return err
		},
	}
}

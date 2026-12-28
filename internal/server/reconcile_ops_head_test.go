// file: internal/server/reconcile_ops_head_test.go
// guid: 25241b00-3a9c-41af-bb1f-94a7e4000df9

package server

import (
	"context"
	"encoding/json"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/headops"
	"time"
)

// RegisterReconcileScanOpV2 registers the "reconcile.scan" v2 OperationDef.
func (s *Server) RegisterReconcileScanOpV2(reg *headops.Registry) error {
	return reg.RegisterOp(s.reconcileScanDef())
}

// RegisterReconcileApplyOp registers the "reconcile.apply" v2 OperationDef.
func (s *Server) RegisterReconcileApplyOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.reconcileApplyDef())
}

// reconcileScanDef is HEAD's definition; its rationale is on reconcileScanNative.
func (s *Server) reconcileScanDef() headops.OperationDef {
	return headops.OperationDef{
		ID: reconcileScanOpID,
		// 3h is the retired nightly op's budget, the larger of the two: the scan
		// stats every book path and hashes every untracked file, which on a large
		// library over network storage outran the survivor's old 2h.
		Timeout: 3 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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
func (s *Server) reconcileApplyDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      reconcileApplyOpID,
		Timeout: 1 * time.Hour,
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter taskkit.Reporter) error {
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

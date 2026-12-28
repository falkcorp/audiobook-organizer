// file: internal/server/identification_advance_op_head_test.go
// guid: 34580d25-f331-42cb-82b3-ba8682cee6e1
//
// Registers identification.advance (spec 02 PR 14): the v2 ADAPTER around
// the v3-shaped driver body in internal/identification.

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

	"github.com/falkcorp/audiobook-organizer/internal/identification"
)

// runIdentificationAdvance is HEAD's seam over identificationAdvanceRun: the
// driver on the registry's pool.
func runIdentificationAdvance(ctx context.Context, reporter taskkit.Reporter, adv identification.Advance, tally *identification.Tally) error {
	return identificationAdvanceRun(ctx, identAdvanceEnv{
		t7Env: t7HeadEnv(reporter, true),
		Pool:  func(int) t7ItemsFunc { return t7HeadItems(reporter) },
	}, adv, tally)
}

// RegisterIdentificationAdvanceOp registers identification.advance.
func (s *Server) RegisterIdentificationAdvanceOp(reg *headops.Registry) error {
	return reg.RegisterOp(s.identificationAdvanceDef())
}

// identificationAdvanceParams: dry_run defaults to TRUE (owner rule
// 2026-09-25: every writing op previews unless told otherwise). The dry run
// counts the dirty set and asks no provider; the scheduled tick sends
// dry_run=false.
type identificationAdvanceParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
}

// identificationAdvanceDef is HEAD's definition; its rationale is on identificationAdvanceNative.
func (s *Server) identificationAdvanceDef() headops.OperationDef {
	return headops.OperationDef{
		ID:      identificationAdvanceOpID,
		Preview: previewtest.PreviewSpec{Params: identificationAdvanceParams{}},
		Timeout: 8 * time.Hour,
		Run:     s.runIdentificationAdvanceOp,
	}
}

func (s *Server) runIdentificationAdvanceOp(ctx context.Context, raw json.RawMessage, reporter taskkit.Reporter) error {
	var p identificationAdvanceParams
	if len(raw) > 0 {
		if err := json.Unmarshal(raw, &p); err != nil {
			return fmt.Errorf("%s: decode params: %w", identificationAdvanceOpID, err)
		}
	}
	dryRun, err := opmode.ResolveDryRun(identificationAdvanceOpID, p.DryRun, p.DryRunCamel)
	if err != nil {
		return err
	}
	h := headIdentAdvance{s: s}
	return identificationAdvanceCore(ctx, identAdvanceEnv{
		t7Env:  t7HeadEnv(reporter, !dryRun),
		Pool:   func(int) t7ItemsFunc { return t7HeadItems(reporter) },
		Store:  h,
		Writer: h,
	})
}

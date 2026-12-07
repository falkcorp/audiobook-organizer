// file: internal/server/identification_advance_op_head_test.go
// version: 1.0.0
// guid: 34580d25-f331-42cb-82b3-ba8682cee6e1
// last-edited: 2026-12-07
//
// Registers identification.advance (spec 02 PR 14): the v2 ADAPTER around
// the v3-shaped driver body in internal/identification.

package server

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/identification"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
)

// runIdentificationAdvance is HEAD's seam over identificationAdvanceRun: the
// driver on the registry's pool.
func runIdentificationAdvance(ctx context.Context, reporter opsregistry.Reporter, adv identification.Advance, tally *identification.Tally) error {
	return identificationAdvanceRun(ctx, identAdvanceEnv{
		t7Env: t7HeadEnv(reporter, true),
		Pool:  func(int) t7ItemsFunc { return t7HeadItems(reporter) },
	}, adv, tally)
}

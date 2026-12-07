// file: internal/plugins/dedup/label_refinement_head_test.go
// version: 1.0.0
// guid: f3b96f36-1c4b-4b7b-9e73-19048ad79cc3
// last-edited: 2026-12-07

// dedup.label-refinement is the parent op behind the scheduled label_refinement
// task. It runs dedup.rebuild-gold-labels and then dedup.calibrate-composite as
// followed child ops, the way dedup.run-all follows its steps, so the run is one
// visible, cancellable row in Operations with two children instead of a detached
// scheduler goroutine that polled them.
//
// MODE: report only. Both children are enqueued with EMPTY params. With no apply
// key each falls back to its built-in dry-run default (Apply=false):
// rebuild_gold_labels.go takes the guarded `if !params.Apply` no-write return and
// calibrate_composite.go reports without persisting bands. This op has NO way to
// set apply=true; enabling an apply stays an operator decision made by running
// the child op directly. The Apply==false-on-empty-params guarantee is pinned by
// canaries in rebuild_gold_labels_test.go and calibrate_composite_test.go, and
// the empty bodies by TestLabelRefinementChildrenGetEmptyParams.
//
// DEDUPE. A child enqueue can join an already-queued or running manual `{}` run
// of the same op through params dedupe; that child then has no parent row of its
// own (it shows under whoever enqueued it first), though this op still follows it.
//
// CANCEL. Canceling this op stops the chain; like dedup.run-all it does NOT
// cancel the child running at that moment (the registry has no parent->child
// cancel cascade). Both children are dry-run, so a child left to finish writes
// nothing.

package dedup

import (
	"context"

	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/pkg/plugin/sdk"
)

// headOuterPhase is HEAD's label-refinement phase wrapper: Reporter.RunPhase for
// the Operations page's per-step phase, but fn gets the OUTER env, not one over
// the phase's reporter. HEAD's label-refinement ignored the phase reporter and
// reported and logged through the outer one, so a step's lines carry no `phase`
// attribute (dedup.run-all, by contrast, logs through its phase reporters).
func headOuterPhase(rep sdk.Reporter, outer kindEnv) phaseFunc {
	return func(ctx context.Context, id string, fn func(ctx context.Context, env kindEnv) error) error {
		return rep.RunPhase(ctx, id, func(ctx context.Context, _ opsregistry.Reporter) error {
			return fn(ctx, outer)
		})
	}
}

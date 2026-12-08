// file: internal/operations/registry/run_items.go
// version: 2.0.0
// guid: a2b3c4d5-e6f7-8901-abcd-ef2345678901
// last-edited: 2026-12-07

package registry

// Work-item execution contract — see docs/specs/2026-06-22-work-item-contract.md
//
// The loop itself moved to taskkit.RunItems at the tasks flip (F5-18 step 4b),
// so the native kinds and the repairs fixers run it without this package. What
// stays here is HEAD's half: the operator pause gate and the scan stand-down
// hold, handed to the loop as its BeforeItem hook. Step 4c deletes this file
// with the registry.

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// ErrMode controls error collection behaviour in RunItems.
type ErrMode = taskkit.ErrMode

const (
	// ErrModeFail cancels remaining items on the first error (default).
	ErrModeFail = taskkit.ErrModeFail
	// ErrModeCollect runs all items and returns a joined error of all failures.
	ErrModeCollect = taskkit.ErrModeCollect
)

// RunItemsOptions configures a RunItems call (taskkit.ItemsOptions).
type RunItemsOptions = taskkit.ItemsOptions

// RunItems is taskkit.RunItems with HEAD's per-item gates before each item's
// clock starts: a paused op parks the next item (an item already inside fn runs
// to completion), returning ctx.Err() if the op is canceled while parked; and a
// metadata op running under a scan stand-down hold renews it per item, so a
// lost hold stops the item before its write rather than after it. A caller's
// own BeforeItem runs after them.
func RunItems[T any](ctx context.Context, r taskkit.ItemsReporter, items []T, fn func(ctx context.Context, item T) error, opts ...RunItemsOptions) error {
	var opt RunItemsOptions
	if len(opts) > 0 {
		opt = opts[0]
	}
	own := opt.BeforeItem
	opt.BeforeItem = func(ctx context.Context, label string) error {
		if globalPauseGate.IsPaused() {
			if err := globalPauseGate.Wait(ctx, r, label); err != nil {
				return err
			}
		}
		if h := holdFromContext(ctx); h != nil {
			if err := h.Checkpoint(); err != nil {
				return err
			}
		}
		if own != nil {
			return own(ctx, label)
		}
		return nil
	}
	return taskkit.RunItems(ctx, r, items, fn, opt)
}

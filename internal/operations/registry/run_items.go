// file: internal/operations/registry/run_items.go
// guid: a2b3c4d5-e6f7-8901-abcd-ef2345678901

package registry

// Work-item execution contract — see docs/specs/2026-06-22-work-item-contract.md
//
// The loop is taskkit.RunItems; HEAD's wrapper with the scan stand-down hold is
// test support (internal/testutil/headops). These names go with the registry.

import (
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

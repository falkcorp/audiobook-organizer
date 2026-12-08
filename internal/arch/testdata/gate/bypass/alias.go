// file: internal/arch/testdata/gate/bypass/alias.go
// version: 1.0.0
// guid: 91b4d6e2-07a3-4c58-b6f1-2d3e8a5c7b40
// last-edited: 2026-11-28

package bypass

import (
	tm "time"

	"github.com/falkcorp/mediacore/tasks"
)

// bypass6Aliased: bypass1 with the time package under another name, so a guard
// that matched the text "time.AfterFunc" would miss it.
func bypass6Aliased(c tasks.Client, d tm.Duration) {
	tm.AfterFunc(d, func() { _, _ = c.Start(ctx, kind, req) })
}

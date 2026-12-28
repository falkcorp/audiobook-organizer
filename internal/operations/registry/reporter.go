// file: internal/operations/registry/reporter.go
// guid: e5f6a7b8-c9d0-1e2f-3a4b-5c6d7e8f9a0b

package registry

// Reporter is the per-run handle a plugin's Run function uses to emit
// progress, logs, and checkpoints. The real implementation is reporterDB
// in reporter_db.go (UOS-03+). This file is interface-only — the
// transitional UOS-02 stub (stubReporter / newStubReporter) was removed
// after UOS-03 made it unused.

import (
	"github.com/falkcorp/audiobook-organizer/internal/taskkit"
)

// Reporter is taskkit.Reporter, under the name the run shells of this package
// use.
type Reporter = taskkit.Reporter

// ResultSetter is implemented by reporters that can persist an operation's final
// result payload onto its v2 row.
//
// It is separate from Reporter for the same reason OpID is: widening Reporter costs
// twenty-four edits (see above) for a concern most ops do not have. Only ops that
// produce a payload a caller reads back — reconcile previews, diagnostic exports,
// AI suggestion sets — need this.
type ResultSetter interface {
	SetResult(v any) error
}

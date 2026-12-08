// file: core/examples/hello/corequirements.go
// version: 1.0.0
// guid: 5b2d9e71-8c34-4a6f-9e17-0f3c6a8d2b54
// last-edited: 2026-12-06

package hello

import (
	"github.com/falkcorp/mediacore/app"
	"github.com/falkcorp/mediacore/tasks"
)

// StartCoRequirements is hello's app.Options.TaskStartCoRequirements: one row
// per kind the app can register (P7 requires a row for every registered kind
// whenever tasks boot). hello floors nothing: its one kind has no app scope to
// floor it with, and core's own kinds ask nothing beyond their Start here.
func StartCoRequirements() []tasks.StartCoRequirement {
	rows := []tasks.StartCoRequirement{
		{Kind: "hello.count", None: "example kind; no app scope exists to floor it"},
	}
	for _, k := range app.CoreTaskKinds() {
		rows = append(rows, tasks.StartCoRequirement{Kind: k, None: "core kind; hello asks nothing beyond its Start"})
	}
	return rows
}

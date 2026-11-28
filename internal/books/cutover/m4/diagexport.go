// file: internal/books/cutover/m4/diagexport.go
// version: 1.0.0
// guid: 7c3e9a15-2d48-4b6f-a0e1-5f8b2d4c6e93
// last-edited: 2026-11-28

package m4

import "github.com/falkcorp/mediacore/tasks"

// DiagnosticsExportKind is the kind HEAD's diagnostics.export operation
// becomes (kindrename's T4 table, pinned against it by
// TestDiagnosticsExportKindIsTheRenameTarget).
const DiagnosticsExportKind tasks.Kind = "core.diagnostics.export"

// ExportRestartReason is the reason an unfinished diagnostics export carries
// once imported canceled, and OutcomeExportCanceled counts them. A queued,
// running, paused, interrupted or awaiting-decision export is not resumed: its
// snapshot is stale, and HEAD's rows carry no key id, so under the credential
// identity design an export an API key started would fail closed anyway.
// Turning it terminal says so and keeps it from ever running.
const (
	ExportRestartReason   = "imported; restart the export"
	OutcomeExportCanceled = "diagnostics-export-canceled"
)

// file: core/health/diagnostics/export.go
// version: 1.1.2
// guid: 7102b260-8f02-42cc-80dd-78ab03c55cec
// last-edited: 2026-12-12

// Package diagnostics is the diagnostics bundle of 05-health 5H.3.5: the
// kind core.diagnostics.export over the native Exporter, the bundle's
// sections (the core ones and the modules' Registrar.Diagnostics sections),
// the download's re-check and the retention kind core.diagnostics.prune.
package diagnostics

import (
	"time"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
)

// ExportKind is the kind's name. It never changes at F5 or F8: the kind's
// stored runs are stored under it (05-tasks 5T.8.2).
const ExportKind tasks.Kind = "core.diagnostics.export"

// ExportTimeout is the kind's per-attempt timeout.
const ExportTimeout = 30 * time.Minute

// ExportParams is the kind's params type (05-health 5H.3.5): the start
// request's options and the start-time Viewer's actor. The run outlives the
// request, so the params are plain data; the bundle's permission view is
// resolved from ActorID when the run starts.
type ExportParams struct {
	// ActorID is the start-time Viewer's actor (diagnostics.Viewer.ActorID).
	ActorID string `json:"actor_id"`
	// Perms are the actor's concrete permissions as resolved when the request
	// was made (PermsOf), so the bundle holds what the actor could read then
	// and not what a later role change leaves them (05-health 5H.3.5). Only
	// the start route stamps it, and the kind is OwnerRouteOnly so the generic
	// start cannot take one from a caller. The run always resolves the actor's
	// permissions when it starts and a snapshot only NARROWS that set (a
	// permission is read only if the actor holds it now and the snapshot lists
	// it), because task params must never grant. A run whose snapshot is nil
	// or empty is refused (ErrNoPermsSnapshot): a starter holds at least
	// core:system.manage, so neither is a snapshot the route could have taken.
	Perms []string `json:"perms"`
	// Sections, when not empty, names the sections to write
	// ("<moduleID>.<name>"); empty means every section the viewer may read. The
	// spec names "the start request's options" without listing them, so this
	// is the one option F2 declares; F8 may add more.
	Sections []string `json:"sections,omitempty"`
}

// ExportResult is the kind's result type (05-health 5H.3.5).
type ExportResult struct {
	// File names the zip, "<run-id>.zip", inside core.diagnostics.dir.
	File string `json:"file"`
	// Redactions is the manifest's redaction counts by layer: "typed",
	// "pattern" and "permission" (the mediacore_diagnostics_redactions_total
	// layers).
	Redactions map[string]int `json:"redactions,omitempty"`
}

// exportRouteReason is why the kind is started only through the diagnostics
// route. ExportParams.Perms is a snapshot of the starter's permissions that the
// run reads as a ceiling, and only the route stamps it (PermsOf over the
// request's own checker); the generic start would accept whatever the caller
// wrote in the params.
const exportRouteReason = "the diagnostics route stamps the starter's permission snapshot server-side; the generic start would take one from the caller"

// ExportTask returns the definition of core.diagnostics.export over e, the
// native body (Exporter.Export). The kernel registers it at P6 when it wires
// core.diagnostics (F8-04a). Its fields are 05-tasks 5T.8.2's row: ReadOnly,
// ResumeDrop, thirty minutes, core:system.manage to start, no schedule. A nil
// e yields a definition whose Run is nil, which tasks.Problems reports ("Task
// has no Run"), so registration fails closed.
func ExportTask(e *Exporter) tasks.Definition {
	var run func(rc *tasks.RC, p ExportParams) (ExportResult, error)
	if e != nil {
		run = e.Export
	}
	return tasks.Task(ExportKind, tasks.TaskSpec[ExportParams, ExportResult]{
		Title:   "Export diagnostics",
		Help:    "Writes a redacted diagnostics bundle into a zip, section by section, limited to what the person who asked may read.",
		Effects: tasks.ReadOnly(),
		Perms:   tasks.Permissions{Start: rbac.Need("core:system.manage"), OwnerRouteOnly: exportRouteReason, Manage: rbac.Need("core:tasks.manage")},
		Resume:  tasks.ResumeDrop,
		Timeout: ExportTimeout,
		Run:     run,
	})
}

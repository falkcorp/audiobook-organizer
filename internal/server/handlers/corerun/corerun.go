// file: internal/server/handlers/corerun/corerun.go
// version: 1.0.0
// guid: 5b8e2c14-9f63-4a07-b1d5-7e4a3c9f0d62
// last-edited: 2026-12-06

// Package corerun holds what HEAD's routes need to answer for a core task run
// under the tasks flip (F5-18): the HEAD status word of a run state, and the
// check that a run id is plain enough to name a file or a settings key.
package corerun

import "github.com/falkcorp/mediacore/tasks"

// Status is the HEAD operation status of a core run state, as the SPA's
// coreTasks.legacyStatusOf words the terminal ones: succeeded is completed,
// canceled stays canceled, every other end is failed; queued and waiting_deps
// read queued, and a running or stopping run reads running.
func Status(st tasks.RunState) string {
	switch {
	case st == tasks.StateSucceeded:
		return "completed"
	case st == tasks.StateCanceled:
		return "canceled"
	case st.Terminal():
		return "failed"
	case st == tasks.StateQueued || st == tasks.StateWaitingDeps:
		return "queued"
	default:
		return "running"
	}
}

// PlainID admits a run id of letters, digits, '-' and '_' only (at most 128
// bytes), so an id taken from a URL never becomes a path or a key separator.
func PlainID(id string) bool {
	if id == "" || len(id) > 128 {
		return false
	}
	for _, c := range id {
		if !(c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || c == '-' || c == '_') {
			return false
		}
	}
	return true
}

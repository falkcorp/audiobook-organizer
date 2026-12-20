// file: internal/operations/core_status.go
// guid: 1c133c51-5cde-4159-866d-38fda8c5193c

package operations

import "github.com/falkcorp/mediacore/tasks"

// CoreRunStatus is the HEAD operation status of a core run state, as the SPA's
// coreTasks.legacyStatusOf words the terminal ones: succeeded is completed,
// canceled stays canceled, every other end is failed; queued and waiting_deps
// read queued, and a running or stopping run reads running.
func CoreRunStatus(st tasks.RunState) string {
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

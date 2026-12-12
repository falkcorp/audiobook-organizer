// file: internal/plugins/maintenance/preflight_helper_test.go
// guid: c19bc824-d5da-47e4-9303-88031a22e15d

package maintenance

import (
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// preflightUndoConflicts is the test-side form of the preflight: it reads the
// operation's journal rows from the store and runs the production scan over
// them. Production reads the rows itself (the preflight handler checks them
// first), so there is no production wrapper; this keeps the tests asserting
// the same thing they did when one existed.
func preflightUndoConflicts(store undo.ConflictChecker, operationID string) (*undo.UndoConflictReport, error) {
	changes, err := store.GetOperationChanges(operationID)
	if err != nil {
		return nil, fmt.Errorf("load changes: %w", err)
	}
	return undo.PreflightUndoConflictsFromChanges(store, changes)
}

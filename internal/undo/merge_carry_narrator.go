// file: internal/undo/merge_carry_narrator.go
// version: 1.0.0
// guid: c2d7a4e8-6b13-4f95-8a0e-3d5b9f1c7e26
// last-edited: 2026-12-04

package undo

import (
	"encoding/json"
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// ChangeTypeMergeCarryNarrator: a merge gave its survivor a narrator it had
// none of (maintenance.fragment-consolidation's carry). OldValue is a
// MergeCarryNarratorBefore (the survivor's narrator column and its
// book_narrators junction as they were, read before the write); NewValue a
// MergeCarryNarratorMove (the column value the carry wrote).
//
// A metadata_update row cannot carry this. The narrator column is only half of
// a narrator credit: the book_narrators junction is the other half, and putting
// the column back to "" leaves the junction on the carried cast, which ABS
// prefers over the column. This row journals both halves, so the revert takes
// both back (revertMergeCarryNarrator). The carry writes the column and the
// junction in one commit (repairs.Writer.ModifyBookAndCredits), and the row
// names the junction it wrote (MergeCarryNarratorMove.NarratorsAfter).
//
// The carry only runs on a survivor whose column AND junction are empty, so the
// junction before is empty by construction. It is journaled anyway: the revert
// restores what the row says, never an assumption.
const ChangeTypeMergeCarryNarrator = "merge_carry_narrator"

// MergeCarryNarratorBefore is OldValue of a ChangeTypeMergeCarryNarrator row.
type MergeCarryNarratorBefore struct {
	// Narrator is the survivor's narrator column before the carry ("" none).
	Narrator string `json:"narrator"`
	// Narrators is its book_narrators junction before the carry, in order. A
	// pointer so a missing field is told apart from an empty junction.
	Narrators *[]database.BookNarrator `json:"narrators"`
}

// MergeCarryNarratorMove is NewValue of a ChangeTypeMergeCarryNarrator row.
type MergeCarryNarratorMove struct {
	// Narrator is the column value the carry wrote (never empty).
	Narrator string `json:"narrator"`
	// NarratorsAfter is the junction exactly as the carry wrote it, in the same
	// commit as the column. A pointer: a row without the field (an empty list
	// excepted) was written by the older carry, which wrote only the column and
	// let the store derive the junction afterwards, so its revert can only
	// recognise the derived rows by the people the credit names
	// (revertMergeCarryNarrator); a row with it is compared row for row.
	NarratorsAfter *[]database.BookNarrator `json:"narrators_after,omitempty"`
}

// DecodeMergeCarryNarrator parses a ChangeTypeMergeCarryNarrator row. A row
// that does not name the junction it replaced, or the value it wrote, is
// refused: the revert could not tell a later change from the carry's own write.
func DecodeMergeCarryNarrator(c *database.OperationChange) (MergeCarryNarratorBefore, MergeCarryNarratorMove, error) {
	var before MergeCarryNarratorBefore
	var move MergeCarryNarratorMove
	if err := json.Unmarshal([]byte(c.OldValue), &before); err != nil || before.Narrators == nil {
		return before, move, &ReferentError{Reason: ReasonOldValueUnparsable, Detail: fmt.Sprintf("narrator snapshot of change %s", c.ID)}
	}
	if err := json.Unmarshal([]byte(c.NewValue), &move); err != nil || move.Narrator == "" {
		return before, move, &ReferentError{Reason: ReasonOldValueUnparsable, Detail: fmt.Sprintf("narrator carry of change %s", c.ID)}
	}
	return before, move, nil
}

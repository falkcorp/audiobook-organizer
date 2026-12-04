// file: internal/undo/merge_carry_author.go
// version: 1.0.0
// guid: 7c41e0a9-5d2b-4e83-9b16-0f8a3d7e2c54
// last-edited: 2026-12-03

package undo

import (
	"encoding/json"
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// ChangeTypeMergeCarryAuthor: a merge gave its survivor an author it had none
// of (maintenance.fragment-consolidation's carry: the retired members agree on
// a real author and the survivor has only a placeholder or none). OldValue is
// a TitleRelinkCreditsSnapshot (the survivor's junction in order and its
// primary AuthorID, read under the book's author lock immediately before the
// write); NewValue a MergeCarryAuthorMove carrying the EXACT junction and
// primary the carry wrote.
//
// A metadata_update row cannot carry this: "author_id" is deliberately not a
// revertable book field (see revertableBookFields), because a scalar write
// without its credit rows leaves a dangling credit. This row journals both and
// is reversed by the same compare-and-set revertCreditsMove uses for the other
// credit moves (junk_author_credits, author_merge_credits).
const ChangeTypeMergeCarryAuthor = "merge_carry_author"

// MergeCarryAuthorMove is NewValue of a ChangeTypeMergeCarryAuthor row.
type MergeCarryAuthorMove struct {
	// IntoAuthorID is the author the survivor was given (its new primary).
	IntoAuthorID int `json:"into_author_id"`
	// CreditsAfter is the junction exactly as the carry wrote it. The revert
	// restores the snapshot only while the book still holds exactly this: a
	// credit anyone added, removed or re-ordered since is a later change. A
	// pointer so an empty junction is told apart from a missing field.
	CreditsAfter *[]database.BookAuthor `json:"credits_after"`
	// PrimaryAfter is the primary AuthorID the carry wrote (IntoAuthorID).
	PrimaryAfter *int `json:"primary_after"`
}

// DecodeMergeCarryAuthor parses a ChangeTypeMergeCarryAuthor row. A row that
// does not name the junction and primary it wrote is refused: the revert
// could not tell a later change from the carry's own write.
func DecodeMergeCarryAuthor(c *database.OperationChange) (TitleRelinkCreditsSnapshot, MergeCarryAuthorMove, error) {
	var snap TitleRelinkCreditsSnapshot
	var move MergeCarryAuthorMove
	if err := json.Unmarshal([]byte(c.OldValue), &snap); err != nil {
		return snap, move, &ReferentError{Reason: ReasonOldValueUnparsable, Detail: fmt.Sprintf("credits snapshot of change %s: %v", c.ID, err)}
	}
	if err := json.Unmarshal([]byte(c.NewValue), &move); err != nil || move.IntoAuthorID <= 0 ||
		move.CreditsAfter == nil || move.PrimaryAfter == nil || *move.PrimaryAfter != move.IntoAuthorID {
		return snap, move, &ReferentError{Reason: ReasonOldValueUnparsable, Detail: fmt.Sprintf("author carry of change %s", c.ID)}
	}
	return snap, move, nil
}

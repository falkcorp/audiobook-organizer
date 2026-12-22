// file: internal/undo/narrator_merge.go
// guid: a169ee00-de14-4886-b6ba-fa815af99eec

package undo

import (
	"encoding/json"
	"fmt"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The narrator merge (books.dedup.narrator-merge, the Narrators view of Review →
// Authors) journals two kinds of row, each BEFORE the write it describes:
//
//   - ChangeTypeNarratorMergeCredits, one per book: the book's narrator column
//     and book_narrators list before and after the merged-away narrator was
//     replaced by the kept one. The revert puts both halves back in one commit,
//     and only while the book still holds exactly what the merge wrote.
//   - ChangeTypeNarratorMergeDelete, one per merged-away narrator: its row
//     (id, name, created) before the delete. The revert recreates it under the
//     same id (store.NarratorRestorer), so the book lists put back point at it.
//
// The engine reverts newest first, so the delete row goes back before the
// book rows that need it; a book row whose narrators are not all there refuses.
const (
	ChangeTypeNarratorMergeCredits = "narrator_merge_credits"
	ChangeTypeNarratorMergeDelete  = "narrator_merge_delete"
)

// ChangeTypeNarratorOrphanUnlink records narrator credits dropped from a book id
// that no longer has a book. It is record-only: there is no book to put them
// back on.
const ChangeTypeNarratorOrphanUnlink = "narrator_orphan_unlink"

// NewNarratorOrphanUnlinkRow builds that record; the caller journals it.
func NewNarratorOrphanUnlinkRow(bookID string, before, after []database.BookNarrator) (*database.OperationChange, error) {
	oldV, err := json.Marshal(before)
	if err != nil {
		return nil, err
	}
	newV, err := json.Marshal(after)
	if err != nil {
		return nil, err
	}
	return &database.OperationChange{
		BookID: bookID, ChangeType: ChangeTypeNarratorOrphanUnlink, FieldName: "book_narrators",
		OldValue: string(oldV), NewValue: string(newV),
	}, nil
}

// NarratorCredits is one side of a ChangeTypeNarratorMergeCredits row: the
// narrator column and the book_narrators list, in order. Narrators is a pointer
// so a missing field is told apart from an empty list.
type NarratorCredits struct {
	Narrator  string                   `json:"narrator"`
	Narrators *[]database.BookNarrator `json:"narrators"`
}

// NarratorMergeDelete is NewValue of a ChangeTypeNarratorMergeDelete row.
type NarratorMergeDelete struct {
	IntoNarratorID int `json:"into_narrator_id"`
}

// NewNarratorMergeCreditsRow builds the book row; the caller journals it.
func NewNarratorMergeCreditsRow(bookID string, before, after NarratorCredits) (*database.OperationChange, error) {
	if before.Narrators == nil || after.Narrators == nil {
		return nil, fmt.Errorf("narrator merge row for %s: both sides need their narrator list", bookID)
	}
	oldV, err := json.Marshal(before)
	if err != nil {
		return nil, err
	}
	newV, err := json.Marshal(after)
	if err != nil {
		return nil, err
	}
	return &database.OperationChange{
		BookID: bookID, ChangeType: ChangeTypeNarratorMergeCredits, FieldName: "book_narrators",
		OldValue: string(oldV), NewValue: string(newV),
	}, nil
}

// DecodeNarratorMergeCredits parses a ChangeTypeNarratorMergeCredits row. A row
// that does not name both lists is refused: the revert could not tell a later
// change from the merge's own write.
func DecodeNarratorMergeCredits(c *database.OperationChange) (before, after NarratorCredits, err error) {
	if e := json.Unmarshal([]byte(c.OldValue), &before); e != nil || before.Narrators == nil {
		return before, after, &ReferentError{Reason: ReasonOldValueUnparsable, Detail: fmt.Sprintf("narrators before change %s", c.ID)}
	}
	if e := json.Unmarshal([]byte(c.NewValue), &after); e != nil || after.Narrators == nil {
		return before, after, &ReferentError{Reason: ReasonOldValueUnparsable, Detail: fmt.Sprintf("narrators after change %s", c.ID)}
	}
	return before, after, nil
}

// NewNarratorMergeDeleteRow builds the delete row for the narrator about to be
// deleted. FieldName names the id so the row reads on its own in the ledger.
func NewNarratorMergeDeleteRow(n database.Narrator, intoID int) (*database.OperationChange, error) {
	oldV, err := json.Marshal(n)
	if err != nil {
		return nil, err
	}
	newV, err := json.Marshal(NarratorMergeDelete{IntoNarratorID: intoID})
	if err != nil {
		return nil, err
	}
	return &database.OperationChange{
		ChangeType: ChangeTypeNarratorMergeDelete, FieldName: fmt.Sprintf("narrator:%d", n.ID),
		OldValue: string(oldV), NewValue: string(newV),
	}, nil
}

// DecodeNarratorMergeDelete parses a ChangeTypeNarratorMergeDelete row.
func DecodeNarratorMergeDelete(c *database.OperationChange) (database.Narrator, NarratorMergeDelete, error) {
	var n database.Narrator
	var v NarratorMergeDelete
	if err := json.Unmarshal([]byte(c.OldValue), &n); err != nil || n.ID <= 0 || strings.TrimSpace(n.Name) == "" {
		return n, v, &ReferentError{Reason: ReasonOldValueUnparsable, Detail: fmt.Sprintf("narrator of change %s", c.ID)}
	}
	_ = json.Unmarshal([]byte(c.NewValue), &v)
	return n, v, nil
}

// SameNarratorRows reports whether two book_narrators lists credit the same
// narrators in the same order with the same roles.
func SameNarratorRows(a, b []database.BookNarrator) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].NarratorID != b[i].NarratorID || a[i].Role != b[i].Role {
			return false
		}
	}
	return true
}

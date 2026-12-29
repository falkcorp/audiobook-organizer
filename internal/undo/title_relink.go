// file: internal/undo/title_relink.go
// guid: a5877267-eebe-4c7a-a27b-4e54da1cb6b7

package undo

import (
	"bytes"
	"encoding/json"
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Journal rows written by maintenance.author-strip-merge's title-as-author
// relink, each BEFORE the write it describes (the journal-first decision of
// 2026-09-26; safe because the row holds the OLD value, so a row whose write
// never happened reverts to what the book still has).
const (
	// ChangeTypeTitleRelinkCredits: one book's credit moved from a junk
	// author row to its real author. OldValue is a TitleRelinkCreditsSnapshot
	// (the book's credits before the move); NewValue a TitleRelinkCreditsMove.
	ChangeTypeTitleRelinkCredits = "title_relink_credits"
	// ChangeTypeTitleRelinkAuthorCreate: an author row the relink created
	// because no row had the name. NewValue is the name, OldValue "". The id
	// is not known when the row is journaled; the revert finds the author by
	// name.
	ChangeTypeTitleRelinkAuthorCreate = "title_relink_author_create"
)

// TitleRelinkCreditsSnapshot is a book's credits as a
// ChangeTypeTitleRelinkCredits row stores them: the junction in order, with
// roles and co-authors, and the primary AuthorID.
type TitleRelinkCreditsSnapshot struct {
	AuthorID *int                  `json:"author_id"`
	Credits  []database.BookAuthor `json:"credits"`
	// Author is the denormalized Book.Author as the row held it; AuthorKnown says
	// it was recorded (nil is a value). A revert of a row without it restores the
	// record AuthorID names.
	Author      *database.Author `json:"author,omitempty"`
	AuthorKnown bool             `json:"author_known,omitempty"`
}

// NewCreditsSnapshot is the before side of a credit move of book, whose credits
// are the given ones. It records the display copy of the author too: that copy may
// name someone else than AuthorID does, and a revert has to put it back as it was.
func NewCreditsSnapshot(book *database.Book, credits []database.BookAuthor) TitleRelinkCreditsSnapshot {
	return TitleRelinkCreditsSnapshot{AuthorID: book.AuthorID, Credits: credits, Author: book.Author, AuthorKnown: true}
}

// SameAuthorCopy reports whether two display copies of an author (Book.Author)
// are the same as a snapshot stores them.
func SameAuthorCopy(a, b *database.Author) bool {
	aj, aerr := json.Marshal(a)
	bj, berr := json.Marshal(b)
	return aerr == nil && berr == nil && bytes.Equal(aj, bj)
}

// TitleRelinkCreditsMove is NewValue of a ChangeTypeTitleRelinkCredits row.
type TitleRelinkCreditsMove struct {
	FromAuthorID int `json:"from_author_id"`
	IntoAuthorID int `json:"into_author_id"`
}

// DecodeTitleRelinkCredits parses a ChangeTypeTitleRelinkCredits row.
func DecodeTitleRelinkCredits(c *database.OperationChange) (TitleRelinkCreditsSnapshot, TitleRelinkCreditsMove, error) {
	var snap TitleRelinkCreditsSnapshot
	var move TitleRelinkCreditsMove
	if err := json.Unmarshal([]byte(c.OldValue), &snap); err != nil {
		return snap, move, &ReferentError{Reason: ReasonOldValueUnparsable, Detail: fmt.Sprintf("credits snapshot of change %s: %v", c.ID, err)}
	}
	if err := json.Unmarshal([]byte(c.NewValue), &move); err != nil || move.IntoAuthorID <= 0 {
		return snap, move, &ReferentError{Reason: ReasonOldValueUnparsable, Detail: fmt.Sprintf("credit move of change %s", c.ID)}
	}
	return snap, move, nil
}

// CheckTitleRelinkCreditsCurrent is the revert's compare-and-set: the book's
// current junction must still carry the real author the relink wrote and not
// the junk row it removed. Anything else is a later change, which the revert
// must not overwrite.
func CheckTitleRelinkCreditsCurrent(bookID string, current []database.BookAuthor, move TitleRelinkCreditsMove) error {
	hasInto, hasFrom := false, false
	for _, ba := range current {
		hasInto = hasInto || ba.AuthorID == move.IntoAuthorID
		hasFrom = hasFrom || ba.AuthorID == move.FromAuthorID
	}
	if !hasInto || hasFrom {
		return refuse(ReasonChangedSince, "book %s credits changed since the relink", bookID)
	}
	return nil
}

// file: internal/repairs/writer_live.go
// guid: b73841a3-cb0e-4047-8782-c4f3eba9ec8b

package repairs

import (
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// ModifyLive is Modify for a fixer that writes a value onto a book (a title, a
// series it was not in): when the row read under the write lock is retired
// (in the trash, or merged into another book) fn does not run, nothing is
// written, and the error wraps ErrChangedSincePlan, so the row settles as one
// that moved since its plan.
//
// Modify stays for a fixer whose write a retired row needs too: one that moves
// a reference off a record about to go, or changes the book's own lifecycle.
func (w *Writer) ModifyLive(bookID string, fn func(*database.Book) error) ([]string, error) {
	return w.Modify(bookID, func(b *database.Book) error {
		if err := CheckLive(b); err != nil {
			return err
		}
		return fn(b)
	})
}

// CheckLive is ModifyLive's check for a write that is not a Modify
// (ModifyBookAndCredits).
func CheckLive(b *database.Book) error {
	if b.IsRetired() {
		return fmt.Errorf("%w: book %s is in the trash or merged into another book", ErrChangedSincePlan, b.ID)
	}
	return nil
}

// file: internal/audiobooks/revert_publisher_merge.go
// guid: afe860ab-a8f4-4fea-b114-c6e7a2fcc9a8

package audiobooks

import (
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
)

// publisherAsWritten is the revert's store with ModifyBook storing the publisher
// text exactly as given (store.ModifyBookPublisherAsWritten).
type publisherAsWritten struct {
	revertServiceStore
	m database.PublisherMerger
}

func (s publisherAsWritten) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	return s.m.ModifyBookPublisherAsWritten(id, fn)
}

// revertPublisherMergeBook puts one book's publisher spelling back, while the
// book still carries what the merge wrote.
func (rs *RevertService) revertPublisherMergeBook(c *database.OperationChange) error {
	if _, err := rs.loadBook(c.BookID); err != nil {
		return err
	}
	m, ok := database.AsCapability[database.PublisherMerger](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot restore a publisher spelling (book %s)", c.BookID)
	}
	book, err := recordedModifyBook(publisherAsWritten{rs.db, m}, c.OperationID, c.BookID, func(b *database.Book) error {
		already, err := undo.CheckPublisherMergeBook(b, c)
		if err != nil {
			return err
		}
		if already {
			return database.ErrSkipBookWrite
		}
		b.Publisher = new(c.OldValue)
		return nil
	})
	if err != nil {
		return err
	}
	if book == nil {
		return &undo.ReferentError{Reason: undo.ReasonBookMissing, Detail: fmt.Sprintf("book %s no longer exists", c.BookID)}
	}
	return nil
}

// revertPublisherMergeRecords puts the merged publisher records back.
func (rs *RevertService) revertPublisherMergeRecords(c *database.OperationChange) error {
	plan, err := undo.DecodePublisherMergeRecords(c)
	if err != nil {
		return err
	}
	m, ok := database.AsCapability[database.PublisherMerger](rs.db)
	if !ok {
		return fmt.Errorf("this store cannot restore publishers (publisher %d)", plan.After.ID)
	}
	return undo.RestorePublisherRecords(m, plan)
}

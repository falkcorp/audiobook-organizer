// file: internal/undo/publisher_merge.go
// guid: b09069d7-345e-4504-bd89-4a63cc176ee5

package undo

import (
	"encoding/json"
	"errors"
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// The publisher merge (books.dedup.publisher-merge, the Publishers view of
// Review → Authors) journals two kinds of row, each BEFORE its write:
//
//   - ChangeTypePublisherMergeRecords, one per merge that changes a record: the
//     publisher records before (the kept one first) and the kept one after.
//   - ChangeTypePublisherMergeBook, one per book respelled: the publisher text
//     before and after.
//
// The records row is written first, so newest-first revert reaches it last: the
// books get their old spellings back while the merged record still owns them,
// which is why the book revert writes the text exactly as given
// (store.ModifyBookPublisherAsWritten).
const (
	ChangeTypePublisherMergeRecords = "publisher_merge_records"
	ChangeTypePublisherMergeBook    = "publisher_merge_book"
)

// NewPublisherMergeRecordsRow builds the records row; the caller journals it.
func NewPublisherMergeRecordsRow(plan database.PublisherMergePlan) (*database.OperationChange, error) {
	oldV, err := json.Marshal(plan.Before)
	if err != nil {
		return nil, err
	}
	newV, err := json.Marshal(plan.After)
	if err != nil {
		return nil, err
	}
	return &database.OperationChange{
		ChangeType: ChangeTypePublisherMergeRecords, FieldName: fmt.Sprintf("publisher:%d", plan.After.ID),
		OldValue: string(oldV), NewValue: string(newV),
	}, nil
}

// DecodePublisherMergeRecords parses a ChangeTypePublisherMergeRecords row.
func DecodePublisherMergeRecords(c *database.OperationChange) (database.PublisherMergePlan, error) {
	var plan database.PublisherMergePlan
	bad := &ReferentError{Reason: ReasonOldValueUnparsable, Detail: fmt.Sprintf("publisher records of change %s", c.ID)}
	if err := json.Unmarshal([]byte(c.OldValue), &plan.Before); err != nil || len(plan.Before) == 0 {
		return plan, bad
	}
	if err := json.Unmarshal([]byte(c.NewValue), &plan.After); err != nil || plan.After.ID <= 0 || plan.After.Name == "" {
		return plan, bad
	}
	return plan, nil
}

// NewPublisherMergeBookRow builds one book's row; the caller journals it.
func NewPublisherMergeBookRow(bookID, before, after string) *database.OperationChange {
	return &database.OperationChange{
		BookID: bookID, ChangeType: ChangeTypePublisherMergeBook, FieldName: "publisher",
		OldValue: before, NewValue: after,
	}
}

// CheckPublisherMergeBook reports whether the book already carries the
// spelling the row restores, and refuses when it carries neither side: someone
// changed its publisher since the merge.
func CheckPublisherMergeBook(book *database.Book, c *database.OperationChange) (already bool, err error) {
	cur := ""
	if book.Publisher != nil {
		cur = *book.Publisher
	}
	switch cur {
	case c.OldValue:
		return true, nil
	case c.NewValue:
		return false, nil
	}
	return false, &ReferentError{Reason: ReasonChangedSince, Detail: fmt.Sprintf("book %s publisher changed since the publisher merge", c.BookID)}
}

// RestorePublisherRecords puts the records of a merge back, refusing when the
// kept one changed since.
func RestorePublisherRecords(st database.PublisherMerger, plan database.PublisherMergePlan) error {
	if err := st.RestorePublishers(plan); err != nil {
		if errors.Is(err, database.ErrPublisherChanged) {
			return &ReferentError{Reason: ReasonChangedSince, Detail: err.Error()}
		}
		return err
	}
	return nil
}

// preflightPublisherRecords predicts RestorePublisherRecords from the kept
// record. It fails closed on a store that cannot read publishers.
func preflightPublisherRecords(store ConflictChecker, c *database.OperationChange) rowVerdict {
	plan, err := DecodePublisherMergeRecords(c)
	if err != nil {
		return rowVerdict{refusal: err}
	}
	r, ok := database.AsCapability[database.PublisherReader](store)
	if !ok {
		return rowVerdict{refusal: refuse(ReasonFieldUnreadable, "this store cannot read publishers (publisher %d)", plan.After.ID)}
	}
	restored := true
	for _, b := range plan.Before {
		cur, err := r.GetPublisherByID(b.ID)
		if err != nil {
			return rowVerdict{refusal: refuse(ReasonFieldUnreadable, "read publisher %d: %v", b.ID, err)}
		}
		if cur == nil || !database.SamePublisher(*cur, b) {
			restored = false
		}
	}
	if restored {
		return rowVerdict{already: true}
	}
	cur, err := r.GetPublisherByID(plan.After.ID)
	if err != nil {
		return rowVerdict{refusal: refuse(ReasonFieldUnreadable, "read publisher %d: %v", plan.After.ID, err)}
	}
	if cur == nil || !database.SamePublisher(*cur, plan.After) {
		return rowVerdict{refusal: refuse(ReasonChangedSince, "publisher %d (%s) changed since the merge", plan.After.ID, plan.After.Name)}
	}
	return rowVerdict{}
}

// file: internal/dedup/enqueue.go
// guid: 6c1f0b9e-5a2d-4e7b-9c38-2f4d81a7e3b5

package dedup

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/mediacore/tasks"
)

// CheckBookKind is the batched per-book dedup check, defined in
// internal/plugins/dedup/kinds_check_book.go.
const CheckBookKind tasks.Kind = "books.dedup.check-book"

// checkBookStart is the params of a start: the subjects the kind's
// ParseSubjects reads. A start that names none is refused.
type checkBookStart struct {
	Subjects []checkBookStartSubject `json:"subjects"`
}

type checkBookStartSubject struct {
	Type string `json:"type"`
	ID   string `json:"id"`
}

// EnqueueCheckBook starts CheckBookKind for one book. The kind debounces: core
// folds a burst of these into one run over every book in it, so callers only
// ever send the single-book shape.
func EnqueueCheckBook(ctx context.Context, start taskstart.Starter, bookID string) error {
	_, err := start.Start(ctx, taskstart.Request{Kind: CheckBookKind, Params: checkBookStart{
		Subjects: []checkBookStartSubject{{Type: "book", ID: bookID}},
	}})
	return err
}

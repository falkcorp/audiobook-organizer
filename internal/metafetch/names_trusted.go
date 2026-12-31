// file: internal/metafetch/names_trusted.go
// guid: fcc3e51d-c75c-48c7-9ce1-af9759b15457

package metafetch

import (
	"context"
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// namesTrusted reports whether a job may name files after book id's details:
// rename them, or make its library copy. An Unattended one only may when they
// are confirmed (database.DetailsConfirmed), the rule automatic organizing
// follows; without that it still writes tags into the files the book has. An
// Interactive one is a person working on this book.
func (mfs *Service) namesTrusted(id string, intent FetchIntent) (bool, error) {
	if intent != Unattended {
		return true, nil
	}
	book, err := mfs.db.GetBookByID(id)
	if err != nil {
		return false, fmt.Errorf("apply file work for book %s: load book: %w", id, err)
	}
	if book == nil {
		return true, nil // the steps that follow report a deleted book
	}
	return database.DetailsConfirmed(mfs.db, id, book.MetadataReviewStatus)
}

func logNoCopyYet(ctx context.Context, id string) {
	logger.InfoCtx(ctx, "apply file work: no library copy is made of a book that needs metadata first",
		"book_id", logger.SanitizeLogValue(id))
}

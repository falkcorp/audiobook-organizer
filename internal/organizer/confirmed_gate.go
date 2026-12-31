// file: internal/organizer/confirmed_gate.go
// guid: 47ae4851-6ee7-4ae7-bce5-7eb8ad41fea9

package organizer

import (
	"context"
	"errors"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// ErrNeedsMetadata declines to name a book's files after details nobody
// confirmed (database.DetailsConfirmed). Nothing was moved.
var ErrNeedsMetadata = errors.New("organize: the book needs metadata first")

// confirmedOnly is Request.RequireConfirmedMetadata: books without the ones
// whose details are not confirmed. A book that cannot be read is held too. With
// list (a scan's run), a held book that waits to be brought in is put on the
// Review page; a bulk run would put the whole backlog there.
func (orgSvc *Service) confirmedOnly(books []database.Book, list bool, log logger.Logger) []database.Book {
	reader, ok := database.AsCapability[database.MetadataFieldStateReader](orgSvc.db)
	if !ok {
		log.Warn("Organize: this store cannot tell which books have confirmed details; %d book(s) stay where they are", len(books))
		return nil
	}
	confirmed, err := database.DetailsConfirmedAll(reader, len(books), func(i int) (string, *string) {
		return books[i].ID, books[i].MetadataReviewStatus
	})
	if err != nil {
		log.Warn("Organize: books whose edits could not be read stay where they are: %v", err)
	}
	held, canList := orgSvc.db.(database.HeldImportStore)
	kept := make([]database.Book, 0, len(books))
	for i := range books {
		if confirmed[i] {
			kept = append(kept, books[i])
			continue
		}
		log.Debug("Organize: %s stays where it is: it needs metadata first", books[i].ID)
		if !list || !canList || !AwaitsFirstPlacement(&books[i]) {
			continue
		}
		if err := held.PutHeldImport(context.Background(), database.HeldImport{BookID: books[i].ID, LastTried: time.Now().UTC(),
			Notes: []database.HeldNote{{Kind: database.HeldNeedsMetadata, Books: []string{books[i].ID}}}}); err != nil {
			log.Warn("Organize: the review list of held books is not up to date for %s: %v", books[i].ID, err)
		}
	}
	if n := len(books) - len(kept); n > 0 {
		log.Info("Organize: %d book(s) stay where they are: they need metadata first (apply a match, or set the title, author or series by hand)", n)
	}
	return kept
}

// detailsConfirmed is database.DetailsConfirmed for one book, false when it
// cannot be told.
func (orgSvc *Service) detailsConfirmed(book *database.Book, log logger.Logger) bool {
	reader, ok := database.AsCapability[database.MetadataFieldStateReader](orgSvc.db)
	if !ok {
		return false
	}
	confirmed, err := database.DetailsConfirmed(reader, book.ID, book.MetadataReviewStatus)
	if err != nil {
		log.Warn("Organize: %v", err)
	}
	return confirmed
}

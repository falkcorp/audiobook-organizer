// file: internal/scanner/orphan_rows.go
// guid: efd3695d-7d32-480c-a63e-5811e867e612

package scanner

import (
	"fmt"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// takeOrphanRows moves to bookID the book_file rows on files whose own book no
// longer exists. Such a row claims nothing (checkFileOwnership, otherBookInFolder),
// so the scan is about to give the file to bookID; but the upsert matches a stored
// row by path and keeps that row's book, so without the move the write lands on the
// deleted book's row and bookID never gets the file, on this scan or any later one.
//
// A file any existing book has a row on, in the trash or not, is left alone. Call it
// right before the upsert, with only the files bookID is meant to get.
func takeOrphanRows(store scannerStore, bookID string, files []string, scanLog logger.Logger) error {
	exists := map[string]bool{bookID: true}
	bookExists := func(id string) (bool, error) {
		if known, ok := exists[id]; ok {
			return known, nil
		}
		b, err := store.GetBookByID(id)
		if err != nil {
			return false, fmt.Errorf("owner lookup %s: %w", id, err)
		}
		exists[id] = b != nil
		return b != nil, nil
	}

	bySource := map[string][]string{}
	var sources []string
	total := 0
	for _, f := range files {
		// The row the upsert will match, from the store's own path index: the
		// in-memory rows of a book deleted since the last start are gone.
		row, err := store.GetBookFileByPath(f)
		if err != nil {
			return fmt.Errorf("book_file lookup for %s: %w", f, err)
		}
		if row == nil {
			continue
		}
		owned, err := bookExists(row.BookID)
		if err != nil {
			return err
		}
		if owned {
			continue
		}
		others, err := database.BookFileRowsAtPath(store, f)
		if err != nil {
			return fmt.Errorf("book_file lookup for %s: %w", f, err)
		}
		for _, o := range others {
			if owned, err = bookExists(o.BookID); err != nil {
				return err
			}
			if owned {
				break
			}
		}
		if owned {
			continue
		}
		if _, ok := bySource[row.BookID]; !ok {
			sources = append(sources, row.BookID)
		}
		bySource[row.BookID] = append(bySource[row.BookID], row.ID)
		total++
	}
	if total == 0 {
		return nil
	}
	moves := make([]database.BookFileMove, 0, len(sources))
	for _, id := range sources {
		moves = append(moves, database.BookFileMove{FileIDs: bySource[id], SourceBookID: id})
	}
	if err := store.MoveBookFilesToBookBulk(moves, bookID); err != nil {
		return fmt.Errorf("take %d book_file row(s) of deleted books: %w", total, err)
	}
	scanLog.Info("scan: book %s took over %d file record(s) of %d deleted book(s)",
		logger.SanitizeLogValue(bookID), total, len(sources))
	return nil
}

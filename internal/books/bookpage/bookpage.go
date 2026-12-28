// file: internal/books/bookpage/bookpage.go
// guid: a1b2c3d4-e5f6-7890-abcd-ef0123456789

// Package bookpage walks every book in the library page by page.
package bookpage

import (
	"context"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/operations/progressbar"
)

// Store is the paginated reader Each needs.
//
// GetAllBooksFullFrom, not GetAllBooksCore: on the memdb-backed store the
// latter returns rows without their heavy fields (Description, BookSig*,
// Author, Series), and a visitor that reads one would silently see it empty.
// GetAllBooksFullFrom reads the authoritative Pebble row.
type Store interface {
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
}

const keepaliveEvery = 60 * time.Second

// Each calls fn for every book in the library, paging at pageSize.
//
// While a page is being read, sink gets a keepalive every keepaliveEvery, so
// the run is not taken for stuck when the read is slow (a memdb rebuild, a cold
// disk). It stops with the read: fn reports its own progress.
//
// pageSize of 0 defaults to 500. fn returning a non-nil error stops iteration
// and that error is returned; context cancellation is also checked between pages.
func Each(
	ctx context.Context,
	store Store,
	sink progressbar.Sink,
	pageSize int,
	fn func(database.Book) error,
) error {
	if pageSize <= 0 {
		pageSize = 500
	}
	afterID := ""
	for {
		if ctx.Err() != nil {
			return ctx.Err()
		}

		// Start keepalive goroutine only for the duration of the
		// GetAllBooksFullFrom call. close(stop) immediately after the call so
		// we never over-stamp progress while fn is doing real work.
		stop := make(chan struct{})
		go func() {
			ticker := time.NewTicker(keepaliveEvery)
			defer ticker.Stop()
			for {
				select {
				case <-stop:
					return
				case <-ctx.Done():
					return
				case <-ticker.C:
					_ = sink.UpdateProgress(0, 0, "")
				}
			}
		}()

		books, err := store.GetAllBooksFullFrom(afterID, pageSize)
		close(stop) // keepalive exits immediately after DB read completes

		if err != nil {
			return err
		}
		if len(books) == 0 {
			return nil
		}

		for _, b := range books {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if err := fn(b); err != nil {
				return err
			}
		}

		afterID = books[len(books)-1].ID
		if len(books) < pageSize {
			return nil // last page
		}
	}
}

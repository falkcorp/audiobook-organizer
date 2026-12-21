// file: internal/organizer/organize_batch_lock.go
// guid: 9a4c2e71-3b8d-4f15-a6e0-c5d7b1f3e284

package organizer

import (
	"errors"
	"slices"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// batchLockTries bounds re-resolution when the library copy changes while a
// batch organize takes a book's lock.
const batchLockTries = 3

// errBatchBookBusy: the book (or its library copy) is held, or the pair would
// not settle; the batch treats it like a book the scan is reading.
var errBatchBookBusy = errors.New("book busy")

// batchLockSet is the sorted rows a batch organize of book locks: the book
// and, for a protected original, the library copy ResolveLibraryCopy maps it
// to (see Service.ResolveLibraryCopy).
func (orgSvc *Service) batchLockSet(book *database.Book) []string {
	ids := []string{book.ID}
	// A retired-only copy leaves the subject as the book itself, which is the
	// row the batch organize acts on either way; the error is for the
	// single-book paths that must refuse.
	if subject, _ := ResolveOrganizeSubject(orgSvc.ResolveLibraryCopy, book); subject != nil && subject.ID != book.ID {
		ids = append(ids, subject.ID)
	}
	slices.Sort(ids)
	return ids
}

// lockBatchBook takes batchLockSet(book) with lock (booklock.Hold or
// booklock.TryHold: each book's core ref, then its scan lock) and re-resolves
// it from the stored row UNDER the lock: when the copy changed meanwhile it
// releases and retries, at most batchLockTries times, then releases
// everything and returns errBatchBookBusy. It never returns a hold that
// misses the copy the stored row resolves to. A book that cannot be re-read
// keeps the set it holds; organizeOne re-reads it and reports the error.
func (orgSvc *Service) lockBatchBook(book *database.Book, lock func([]string) (release func(), err error)) (func(), error) {
	for range batchLockTries {
		want := orgSvc.batchLockSet(book)
		release, err := lock(want)
		if err != nil {
			return nil, err
		}
		if orgSvc.ResolveLibraryCopy == nil || orgSvc.db == nil {
			return release, nil
		}
		fresh, ferr := orgSvc.db.GetBookByID(book.ID)
		if ferr != nil || fresh == nil {
			return release, nil
		}
		if slices.Equal(orgSvc.batchLockSet(fresh), want) {
			return release, nil
		}
		// The next try locks the set the STORED row resolves to, not the
		// stale input's again.
		book = fresh
		release()
	}
	return nil, errBatchBookBusy
}

// file: internal/organizer/organize_batch_lock.go
// guid: 9a4c2e71-3b8d-4f15-a6e0-c5d7b1f3e284

package organizer

import (
	"context"
	"errors"
	"slices"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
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
// to (see Service.ResolveLibraryCopy); every member of their version groups
// (booklock.WithVersionGroups, capped at booklock.MaxVersionGroup), because
// the copy's primary hand-off (versionprimary.EnsureSinglePrimary) rewrites
// the flags of the group's members and with them their ident: rows; and also,
// the ids of rows the organize may create (the organized copy, held from
// before it exists: Landing.CopyID). A group that cannot be read is an error:
// a set built without it would let the hand-off write members it never
// locked.
func (orgSvc *Service) batchLockSet(book *database.Book, also ...string) ([]string, error) {
	ids := []string{book.ID}
	// A retired-only copy leaves the subject as the book itself, which is the
	// row the batch organize acts on either way; the error is for the
	// single-book paths that must refuse.
	if subject, _ := ResolveOrganizeSubject(orgSvc.ResolveLibraryCopy, book); subject != nil && subject.ID != book.ID {
		ids = append(ids, subject.ID)
	}
	if orgSvc.db != nil {
		grouped, err := booklock.WithVersionGroups(orgSvc.db, ids...)
		if err != nil {
			return nil, err
		}
		ids = grouped
	}
	return booklock.Set(append(ids, also...)...), nil
}

// lockBatchBook takes batchLockSet(book, also...) with lock (booklock.Hold or
// booklock.TryHold: each book's core ref, then its scan lock) and re-resolves
// it from the stored row UNDER the lock: when the copy or a version group
// changed meanwhile it releases and retries, at most batchLockTries times,
// then releases everything and returns errBatchBookBusy. It never returns a
// hold that misses the copy or a group member the stored row resolves to. A
// book that cannot be re-read keeps the set it holds; organizeOne re-reads it
// and reports the error. also are ids of rows the unit will create (the
// organized copy's, Landing.CopyID), held from before they exist; empty ones
// are ignored.
func (orgSvc *Service) lockBatchBook(book *database.Book, also string, lock func([]string) (release func(), err error)) (func(), error) {
	for range batchLockTries {
		want, err := orgSvc.batchLockSet(book, also)
		if err != nil {
			return nil, err
		}
		release, err := lock(want)
		if err != nil {
			return nil, err
		}
		if orgSvc.db == nil {
			return release, nil
		}
		fresh, ferr := orgSvc.db.GetBookByID(book.ID)
		if ferr != nil || fresh == nil {
			return release, nil
		}
		again, gerr := orgSvc.batchLockSet(fresh, also)
		if gerr != nil {
			// The group no longer reads: not a busy book, a failure.
			release()
			return nil, gerr
		}
		if slices.Equal(again, want) {
			return release, nil
		}
		// The next try locks the set the STORED row resolves to, not the
		// stale input's again.
		book = fresh
		release()
	}
	return nil, errBatchBookBusy
}

// holdNowOrWait takes ids with booklock.TryHold and, only when they are busy,
// waits for them with booklock.Hold until waitCtx ends. Trying first matters
// once a shared deadline has passed: Hold's wait could pick the expired
// waitCtx over a free lock and skip a book nobody holds.
func holdNowOrWait(ctx, waitCtx context.Context, ids []string) (func(), error) {
	rel, ok, err := booklock.TryHold(ctx, ids...)
	if err != nil {
		return nil, err
	}
	if ok {
		return rel, nil
	}
	return booklock.Hold(waitCtx, ids...)
}

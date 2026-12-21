// file: internal/server/ai_author_reassign.go
// guid: 4e8c1b53-9a27-4d60-bf14-7c9e0a35d2f1

package server

import (
	"context"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/authormerge"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// authorReassignStore is the minimal store surface reassignBooksFromAuthor needs.
// *database.PebbleStore (and the full database.Store) satisfy it.
type authorReassignStore interface {
	authormerge.CreditsStore
	GetBooksByAuthorIDForRelinkCore(authorID int) ([]database.BookCore, error)
	GetAuthorByID(id int) (*database.Author, error)
	// GetBookByID re-reads each book under its book lock before it is moved.
	GetBookByID(id string) (*database.Book, error)
}

// reassignBooksFromAuthor re-points every book currently crediting mergeID so it
// credits keepID instead (de-duplicating when a book already credits keepID),
// and repoints the book's primary when it names mergeID. The keep author's row
// is read once, up front, and written as a repointed book's denormalized
// Author: without it the book kept an Author naming the merged-away author,
// which every reader that shows Author.Name displayed. A keep author that is
// gone (or redirects elsewhere) fails the reassign before anything moves.
//
// Each book's move is journaled under opID BEFORE it is made, through
// authormerge.MoveCredits, as the author_merge_credits row the revert engine
// reverses: the same row the Authors view merge writes, so undoing the AI apply
// puts every book's credits and primary back. A book whose row cannot be
// recorded is not moved.
//
// problems are moves that landed but whose undo row could not be brought up to
// date (authormerge.MoveResult.Problems): reported, but they do not hold the
// author back.
//
// It returns a slice of error strings and booksFailed, how many of those are
// books that were tried and not moved. errs with booksFailed == 0 means the
// reassign never reached a book (the keep author or the book list could not be
// read); reassignBlockedMessage words the two cases apart.
// An EMPTY errs slice means every book
// that credited mergeID was successfully reassigned, so mergeID is safe to delete.
// A NON-EMPTY slice means at least one book still credits mergeID — deleting
// mergeID would leave a dangling BookAuthor row (lost author attribution), so the
// caller MUST skip the delete. This is the fix for the prior code, which deleted
// mergeID unconditionally even when a book's reassignment (or its author read)
// had failed.
//
// Each book is moved under its own book lock (internal/booklock, on ctx),
// taken before its credits are read and released once they are written; the
// book is read again under it. A book removed since it was listed is skipped:
// nothing credits mergeID through it, and the caller's VerifyAuthorUnlinked
// re-checks that before the delete. A book that cannot be locked is a failure.
func reassignBooksFromAuthor(ctx context.Context, store authorReassignStore, opID string, mergeID, keepID int) (errs, problems []string, booksFailed int) {
	keep, err := store.GetAuthorByID(keepID)
	if err != nil {
		return []string{fmt.Sprintf("read keep author %d: %v", keepID, err)}, nil, 0
	}
	if keep == nil || keep.ID != keepID {
		return []string{fmt.Sprintf("keep author %d no longer exists; nothing reassigned off author %d", keepID, mergeID)}, nil, 0
	}
	// ForRelink includes the trash: the caller deletes mergeID afterwards,
	// and DeleteAuthor sweeps trashed books' junction rows too.
	books, err := store.GetBooksByAuthorIDForRelinkCore(mergeID)
	if err != nil {
		return []string{fmt.Sprintf("get books for author %d: %v", mergeID, err)}, nil, 0
	}

	// A book carrying two role rows for mergeID comes back once per row; it is
	// moved (and journaled) once.
	lockBook := holdBookFresh(ctx, store.GetBookByID)
	moveBook := func(book database.BookCore) {
		bookAuthors, err := store.GetBookAuthors(book.ID)
		if err != nil {
			// Could not read this book's authors → we cannot safely strip mergeID
			// from it, so record the failure (blocks the delete) instead of the
			// prior silent `continue`.
			errs = append(errs, fmt.Sprintf("get authors for book %s: %v", book.ID, err))
			booksFailed++
			return
		}
		hasKeep := false
		for _, ba := range bookAuthors {
			if ba.AuthorID == keepID {
				hasKeep = true
				break
			}
		}
		var newAuthors []database.BookAuthor
		for _, ba := range bookAuthors {
			if ba.AuthorID == mergeID {
				if !hasKeep {
					ba.AuthorID = keepID
					newAuthors = append(newAuthors, ba)
					hasKeep = true
				}
			} else {
				newAuthors = append(newAuthors, ba)
			}
		}
		moved, err := authormerge.MoveCredits(store, opID, authormerge.CreditMove{
			BookID: book.ID, FromID: mergeID, IntoID: keepID, Into: keep,
			Before: bookAuthors, After: newAuthors, PrimaryBefore: book.AuthorID,
		})
		if err != nil {
			errs = append(errs, fmt.Sprintf("update book %s: %v", book.ID, err))
			booksFailed++
			return
		}
		if moved.PrimaryErr != nil {
			// The credits moved but the book still names mergeID as its primary.
			errs = append(errs, fmt.Sprintf("book %s: credits moved but its primary author could not be repointed: %v", book.ID, moved.PrimaryErr))
			booksFailed++
			return
		}
		for _, problem := range moved.Problems {
			problems = append(problems, fmt.Sprintf("book %s: %s", book.ID, problem))
		}
	}
	seen := make(map[string]struct{}, len(books))
	for _, listed := range books {
		if _, dup := seen[listed.ID]; dup {
			continue
		}
		seen[listed.ID] = struct{}{}
		fresh, release, err := lockBook(listed.ID)
		if err != nil {
			errs = append(errs, fmt.Sprintf("lock book %s: %v", listed.ID, err))
			booksFailed++
			continue
		}
		if fresh == nil {
			continue
		}
		func() {
			defer release()
			moveBook(fresh.Core())
		}()
	}
	return errs, problems, booksFailed
}

// reassignBlockedMessage says why mergeID was not deleted after a reassign that
// returned errors. label is "author" or "aliased author". booksFailed == 0 means
// no book was tried: the keep author or the book list could not be read, and the
// errors above name which.
func reassignBlockedMessage(label string, mergeID, booksFailed int) string {
	if booksFailed == 0 {
		return fmt.Sprintf("%s %d NOT deleted: the reassign did not start (see the error above)", label, mergeID)
	}
	return fmt.Sprintf("%s %d NOT deleted: %d book(s) could not be reassigned", label, mergeID, booksFailed)
}

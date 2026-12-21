// file: internal/server/book_hold.go
// guid: f037ee08-049c-4f31-946e-727bca04266f

package server

import (
	"context"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// bookLocker locks the books one unit of work on a book may write and returns
// that book re-read under the lock, with the release to call once the unit's
// writes are done. A nil book is one the store no longer has (a merge or purge
// removed it after the caller listed it): nothing is held then, and the caller
// counts it as a skip. On an error nothing is held either.
//
// It is how a kind that declares PerItem(books) keeps the promise PerItem
// makes for a loop over books written one at a time: call it with nothing
// else held (no other book, no store or path lock, no app mutex), do the
// unit, release, move on (internal/booklock's rules).
type bookLocker func(bookID string) (book *database.Book, release func(), err error)

// holdBookFresh is the bookLocker for a unit that writes the one book:
// booklock.Hold on ctx (the book's core ref lock inside a run, then its
// per-book scan lock), then the re-read.
func holdBookFresh(ctx context.Context, get func(string) (*database.Book, error)) bookLocker {
	return holdBookSet(ctx, get, func(id string) []string { return []string{id} })
}

// holdBookSet is the bookLocker for a unit whose write set is the book plus
// the books lockSet names for it (applyBookLockSet: its version group, which a
// metadata apply of a protected book writes through). booklock.HoldStable
// holds the set and asks lockSet again under the lock, re-holding a set that
// grew meanwhile (never two holds at once); the book is then re-read.
func holdBookSet(ctx context.Context, get func(string) (*database.Book, error), lockSet func(string) []string) bookLocker {
	return func(id string) (*database.Book, func(), error) {
		release, _, err := booklock.HoldStable(ctx, func() ([]string, error) {
			return booklock.Set(append(lockSet(id), id)...), nil
		})
		if err != nil {
			return nil, nil, fmt.Errorf("book %s: %w", id, err)
		}
		b, err := get(id)
		if err != nil || b == nil {
			release()
			return nil, nil, err
		}
		return b, release, nil
	}
}

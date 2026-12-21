// file: internal/plugins/metafetch/backfill_book_lock.go
// guid: c3864990-0a7a-4249-8a6e-bdf24c10e10b

package metafetch

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// holdBackfillBook locks one book for a backfill's write (internal/booklock:
// the core ref lock, then the per-book scan lock) and re-reads it under the
// lock. The backfills declare PerItem(books), so they run beside the library
// scan and beside each other; this lock is what keeps that safe.
//
// The lock is taken only for the write, AFTER the Audible lookup: holding a
// book across a network request would make a scan batch that holds it wait
// on Audible's token bucket. The write's Modify re-checks everything the
// lookup assumed, so nothing read before the lock is trusted.
//
// gone reports a book the store no longer has (a merge or purge removed it
// during the lookup): the caller counts it as a skip and releases. On an
// error nothing is held.
func holdBackfillBook(ctx context.Context, get func(string) (*database.Book, error), id string) (release func(), gone bool, err error) {
	release, err = booklock.Hold(ctx, id)
	if err != nil {
		return nil, false, err
	}
	b, err := get(id)
	if err != nil {
		release()
		return nil, false, err
	}
	if b == nil {
		release()
		return nil, true, nil
	}
	return release, false, nil
}

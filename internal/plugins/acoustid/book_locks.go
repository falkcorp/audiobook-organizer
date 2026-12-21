// file: internal/plugins/acoustid/book_locks.go
// guid: ab85c24c-fc46-40d0-9efc-f8a56d1d555d

package acoustid

import (
	"context"
	"fmt"
	"sync"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// bookLocker holds a set of books for one unit of work and returns their
// release. The native shell's is booklock.Hold (core refs, then the scan
// lock); nil holds nothing (HEAD's test shells, which run outside any task
// run).
//
// The acoustid kinds lock per file write, not per item: the slow part of a
// unit (fpcalc, an acoustid.org call) runs unlocked, and only the re-read and
// the write of the result happen under the file's book. A file whose row is
// gone by then is a counted skip.
type bookLocker func(ctx context.Context, ids ...string) (release func(), err error)

// hold takes l over ids, or holds nothing when l is nil.
func (l bookLocker) hold(ctx context.Context, ids ...string) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	return l(ctx, ids...)
}

// serialized is l with every hold taken under mu, released after the hold.
// backfillBookVia saves a book's files from concurrent goroutines that share
// one item's run context, and an item takes one lock set at a time: a second
// concurrent hold in the same item is refused, not queued. mu queues them
// instead. It is never held while waiting for another book, so it cannot
// order against any other lock.
func (l bookLocker) serialized(mu *sync.Mutex) bookLocker {
	return func(ctx context.Context, ids ...string) (func(), error) {
		mu.Lock()
		release, err := l.hold(ctx, ids...)
		if err != nil {
			mu.Unlock()
			return nil, err
		}
		return func() {
			release()
			mu.Unlock()
		}, nil
	}
}

// bookFileRewriter is the re-read and the write of saveFileHeld.
type bookFileRewriter interface {
	GetBookFileByID(bookID, fileID string) (*database.BookFile, error)
	UpdateBookFile(id string, file *database.BookFile) error
}

// saveFileHeld holds f's book, re-reads f's row and, unless apply declines
// the row as it stands now, writes it back with apply's changes. saved is
// false with no error when the row is gone or apply declined it: the caller
// counts that as a skip. The write starts from the re-read, never from f, so
// a column another job set since f was read is not reverted.
func saveFileHeld(ctx context.Context, lock bookLocker, store bookFileRewriter, f database.BookFile, apply func(*database.BookFile) bool) (saved bool, err error) {
	release, err := lock.hold(ctx, f.BookID)
	if err != nil {
		return false, fmt.Errorf("lock book %s: %w", f.BookID, err)
	}
	defer release()
	fresh, err := store.GetBookFileByID(f.BookID, f.ID)
	if err != nil {
		return false, fmt.Errorf("re-read book file %s: %w", f.ID, err)
	}
	if fresh == nil || !apply(fresh) {
		return false, nil
	}
	if err := store.UpdateBookFile(fresh.ID, fresh); err != nil {
		return false, err
	}
	return true, nil
}

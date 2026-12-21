// file: internal/dedup/book_locks.go
// guid: 2cd1f4f6-5f62-4f20-9b9b-239bda06fa75

package dedup

import (
	"context"
	"errors"
	"fmt"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
)

// BookLocker locks every book in ids at once and returns their release: the
// run's booklock.Hold. A kind that declares PerItem(books) puts it on the
// context it hands the engine (WithBookLocker), and every engine path that
// writes a book then holds that book, and its version group, from the re-read
// to the write.
type BookLocker func(ctx context.Context, ids ...string) (release func(), err error)

type bookLockerKey struct{}

type heldBooksKey struct{}

// WithBookLocker returns ctx carrying l. A nil l returns ctx unchanged: no
// book is locked, as before (the HTTP handlers and the LLM review callback,
// which lock through their own paths or run outside any task run).
func WithBookLocker(ctx context.Context, l BookLocker) context.Context {
	if l == nil {
		return ctx
	}
	return context.WithValue(ctx, bookLockerKey{}, l)
}

func bookLockerFrom(ctx context.Context) BookLocker {
	l, _ := ctx.Value(bookLockerKey{}).(BookLocker)
	return l
}

// heldBooks is the set (booklock.Set) the unit running on ctx holds, nil when
// it holds none.
func heldBooks(ctx context.Context) []string {
	h, _ := ctx.Value(heldBooksKey{}).([]string)
	return h
}

// ErrBookOutsideHold is a book write, inside a unit that already holds its
// books, to a book the unit did not lock. Taking a second set there would be
// two holds at once, which the lock order forbids, so the write is refused.
var ErrBookOutsideHold = errors.New("dedup: book write outside the books this unit holds")

// holdBooks holds ids and their version groups through ctx's locker,
// re-reading the groups under the lock (booklock.HoldStableWith), and returns
// a context that records the held set with its release:
//
//   - no locker on ctx: nothing is held; ctx and a no-op release return;
//   - ctx already holds a set (an outer unit, such as an auto-resolve pair):
//     ids must be inside it, and nothing new is taken; a book outside it is
//     ErrBookOutsideHold;
//   - otherwise the set is taken in one call.
//
// groups expands a book to its version group; nil holds ids alone.
func holdBooks(ctx context.Context, groups booklock.GroupReader, ids ...string) (context.Context, func(), error) {
	lock := bookLockerFrom(ctx)
	if lock == nil {
		return ctx, func() {}, nil
	}
	if held := heldBooks(ctx); held != nil {
		if booklock.Covers(held, ids...) {
			return ctx, func() {}, nil
		}
		return ctx, nil, fmt.Errorf("%w: %v not in %v", ErrBookOutsideHold, booklock.Set(ids...), held)
	}
	release, held, err := booklock.HoldStableWith(ctx, booklock.HoldFunc(lock), func() ([]string, error) {
		return booklock.WithVersionGroups(groups, ids...)
	})
	if err != nil {
		return ctx, nil, fmt.Errorf("lock books %v: %w", booklock.Set(ids...), err)
	}
	return context.WithValue(ctx, heldBooksKey{}, held), release, nil
}

// groupReader is the engine's book store as a version-group reader, or nil
// when the store cannot expand groups (small test stores).
func (de *Engine) groupReader() booklock.GroupReader {
	if r, ok := de.bookStore.(booklock.GroupReader); ok && r != nil {
		return r
	}
	return nil
}

// holdBooks is the package holdBooks over the engine's store.
func (de *Engine) holdBooks(ctx context.Context, ids ...string) (context.Context, func(), error) {
	return holdBooks(ctx, de.groupReader(), ids...)
}

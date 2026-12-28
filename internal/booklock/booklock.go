// file: internal/booklock/booklock.go
// guid: 157f519e-8372-48a5-a681-9fb74a2aa5cd

// Package booklock is the one way a job that runs beside the library scan
// locks the books it is about to write.
//
// Owner rule (2026-12-21): every job may run at the same time as every other
// job, the scan included, as long as they touch different books. A kind earns
// that by declaring PerItem(books) on its Effects; this package is how it keeps
// the promise PerItem makes. Hold takes, for one whole set of books at once:
//
//  1. core's ref lock books/books#<id> for each book (only inside a task run;
//     outside one there is no run to exclude), so another run's subjects (a
//     scan batch's books) and other per-item jobs' items wait for each other;
//  2. the per-book scan lock (internal/scanlock), so the scanner, which locks
//     every book it reads and merges, and single-book applies wait too.
//
// A book's lock covers more than its book row: every row keyed by that one
// book, which a book write stages in the same batch. Those are its
// metadata_cache rows (candidate row metadata_cache:<id>, per-source fetch rows
// metadata_fetch_cache:<id>:<source>, answer-cache pointer row pcache:book:<id>)
// and its indexes rows (ident:state/by/dirty/reason for <id>). A kind that
// writes those only while holding the book declares them PerItem too
// (PerItem(books, metadata_cache, indexes), or just the ones it writes); no run
// names metadata_cache or indexes ID refs, so books/books#<id> is the one ref
// for all of them. Rows not keyed by a book are not covered: the shared
// provider answers (pcache:q:, pcache:asin:, resource provider_answers) are
// keyed by the question, and two books asking it share the row.
// internal/books/book_keyed_rows_guard_test.go holds the kinds to this.
//
// Order is always core refs first, then scan locks, and both are sorted
// all-or-wait sets taken in one call. Read the book AFTER Hold returns and
// write it before release: the lock covers the whole read-modify-write, so two
// jobs can never both read the old row and overwrite each other.
//
// Rules (the deadlock proof in internal/scanlock depends on them):
//   - Take every book an item writes in ONE Hold call. Never call Hold while
//     holding another Hold, a scanlock set, or any store/path lock.
//   - Release before moving to the next item.
//   - A book that is gone when re-read under the lock is a skip, not a failure
//     (the scan or a merge removed it after the job listed it).
package booklock

import (
	"context"
	"errors"
	"slices"
	"sync"

	"github.com/falkcorp/mediacore/entity"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
)

// Ref is the core ref lock of one book.
func Ref(id string) entity.Ref { return tasks.ResID("books", string(bookres.Books), id) }

// Refs is the core ref locks of ids, for an item's ExclusiveRefs. ids should
// already be sorted and unique (Set).
func Refs(ids []string) []entity.Ref {
	out := make([]entity.Ref, len(ids))
	for i, id := range ids {
		out[i] = Ref(id)
	}
	return out
}

// Set returns ids sorted, without blanks or repeats.
func Set(ids ...string) []string {
	out := make([]string, 0, len(ids))
	for _, id := range ids {
		if id != "" {
			out = append(out, id)
		}
	}
	slices.Sort(out)
	return slices.Compact(out)
}

// Hold locks every book in ids (core refs, then scan locks) and returns the
// function that releases them. It waits until all are free or ctx ends.
func Hold(ctx context.Context, ids ...string) (release func(), err error) {
	set := Set(ids...)
	if len(set) == 0 {
		return func() {}, nil
	}
	relCore, err := Core(ctx, set...)
	if err != nil {
		return nil, err
	}
	hold, err := scanlock.Books.LockSet(ctx, set)
	if err != nil {
		relCore()
		return nil, err
	}
	return func() {
		hold.Release()
		relCore()
	}, nil
}

// Core is the core half of Hold alone: it waits for the books' core ref locks
// (books/books#<id>) until all are free or ctx ends. Outside a task run it
// holds nothing. For a caller that takes the scan locks itself (see TryCore).
func Core(ctx context.Context, ids ...string) (release func(), err error) {
	set := Set(ids...)
	if len(set) == 0 {
		return func() {}, nil
	}
	relCore, err := tasks.LockRefs(ctx, Refs(set)...)
	switch {
	case errors.Is(err, tasks.ErrNoRunContext):
		return func() {}, nil
	case err != nil:
		return nil, err
	}
	return relCore, nil
}

// Do runs fn with ids held and releases them after, whatever fn returns.
func Do(ctx context.Context, ids []string, fn func() error) error {
	release, err := Hold(ctx, ids...)
	if err != nil {
		return err
	}
	defer release()
	return fn()
}

// Tracker records which books a run's items hold right now, so a run's shared
// writer can refuse a book write that no item of the run locked (a fixer or
// job writing a book outside the set it declared). Items of one run that run
// at the same time hold disjoint books, so "some item of this run holds it" is
// the check. The zero value is ready to use.
type Tracker struct {
	mu   sync.Mutex
	held map[string]int
}

// Hold is booklock.Hold that also records ids as held by the run until the
// returned release runs.
func (t *Tracker) Hold(ctx context.Context, ids ...string) (release func(), err error) {
	set := Set(ids...)
	rel, err := Hold(ctx, set...)
	if err != nil {
		return nil, err
	}
	t.mu.Lock()
	if t.held == nil {
		t.held = map[string]int{}
	}
	for _, id := range set {
		t.held[id]++
	}
	t.mu.Unlock()
	var once sync.Once
	return func() {
		once.Do(func() {
			t.mu.Lock()
			for _, id := range set {
				if t.held[id]--; t.held[id] <= 0 {
					delete(t.held, id)
				}
			}
			t.mu.Unlock()
			rel()
		})
	}, nil
}

// Holds reports whether some item of the run holds book id now.
func (t *Tracker) Holds(id string) bool {
	t.mu.Lock()
	defer t.mu.Unlock()
	return t.held[id] > 0
}

// ErrNotHeld is a write to a book no item of the run holds.
var ErrNotHeld = errors.New("booklock: write to a book this item did not lock")

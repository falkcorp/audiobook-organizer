// file: internal/booklock/listed.go
// guid: 38ca25e1-ad70-4df8-8f1f-a20b3717fd00

package booklock

import (
	"context"
	"slices"
)

// HoldListed holds every book a listing names and returns the listing as read
// again under the hold. It is for a unit of work whose books are found by a
// query (an author's credited books, a narrator's books): list, hold them all
// in one call, list again, and when the second listing names a book the hold
// does not cover, release, widen the set and start again. The set only grows,
// so a listing that keeps changing ends when it stops naming new books. Books
// that left the listing meanwhile stay held, which is harmless.
//
// list is called with no lock held the first time and under the hold after
// that; the listing it returns last is the one every decision must be made on.
// The caller releases with release when its writes are done. It never takes a
// second hold while the first is held (it releases first), as one item may hold
// only one set at a time.
func HoldListed[T any](ctx context.Context, list func() ([]T, error), id func(T) string) (items []T, release func(), err error) {
	first, err := list()
	if err != nil {
		return nil, nil, err
	}
	set := Set(idsOf(first, id)...)
	for {
		if err := ctx.Err(); err != nil {
			return nil, nil, err
		}
		release, err = Hold(ctx, set...)
		if err != nil {
			return nil, nil, err
		}
		items, err = list()
		if err != nil {
			release()
			return nil, nil, err
		}
		next := Set(append(slices.Clone(set), idsOf(items, id)...)...)
		if len(next) == len(set) {
			return items, release, nil
		}
		release()
		set = next
	}
}

func idsOf[T any](items []T, id func(T) string) []string {
	out := make([]string, 0, len(items))
	for _, it := range items {
		out = append(out, id(it))
	}
	return out
}

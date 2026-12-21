// file: internal/plugins/dedup/book_locks.go
// guid: dfb6789a-e798-443d-8f40-c8ec7aa52938

package dedup

import (
	"context"

	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
)

// bookLocked returns ctx with the run's book locker (booklock.Hold) on it, for
// the engine kinds that declare PerItem(books): dispatch no longer holds the
// whole books resource for them, so every engine path that writes a book holds
// that book (and, for a merge, its version group) from its re-read to its
// write instead (internal/dedup/book_locks.go).
func bookLocked(ctx context.Context) context.Context {
	return dedupengine.WithBookLocker(ctx, booklock.Hold)
}

// unitLocker holds one unit's books (a split-book cluster, an artifact) and
// returns their release. Nil holds nothing (the test shells, which run outside
// any task run).
type unitLocker func(ctx context.Context, ids ...string) (release func(), err error)

// groupLocker is the native kinds' unitLocker: ids plus their version groups,
// re-read under the lock and re-held larger if they grew (booklock.HoldStable),
// because a merge or a primary hand-off writes the group's other members too.
func groupLocker(r booklock.GroupReader) unitLocker {
	return func(ctx context.Context, ids ...string) (func(), error) {
		release, _, err := booklock.HoldStable(ctx, func() ([]string, error) {
			return booklock.WithVersionGroups(r, ids...)
		})
		return release, err
	}
}

// hold takes l over ids, or holds nothing when l is nil.
func (l unitLocker) hold(ctx context.Context, ids ...string) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	return l(ctx, ids...)
}

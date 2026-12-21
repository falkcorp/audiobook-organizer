// file: internal/plugins/deluge/book_locks.go
// guid: 93e33574-8438-403f-95c5-57d6b11cce88

package deluge

import "context"

// bookLocker holds every book in ids until the returned release runs:
// booklock.Hold in a native run (core ref locks, then the scan's per-book
// locks). It waits until all are free or ctx ends.
type bookLocker func(ctx context.Context, ids ...string) (release func(), err error)

// hold calls l, or holds nothing when l is nil (a HEAD-shell test fixture).
func (l bookLocker) hold(ctx context.Context, ids ...string) (func(), error) {
	if l == nil {
		return func() {}, nil
	}
	return l(ctx, ids...)
}

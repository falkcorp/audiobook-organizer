// file: internal/chapterreview/index.go
// version: 1.0.0
// guid: 5c0e8b17-3a42-4d96-b1f7-e9a2d4706c85
// last-edited: 2026-12-04

package chapterreview

import (
	"context"
	"strconv"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"
)

// DefaultTTL bounds how long a derived queue is served when the chapter table has
// not changed. The chapter generation covers every chapter write and refusal
// write; it does not see a book row or book file changing (a scan adding a book,
// a file retired), which also moves what the queue derives. The TTL is how long
// that kind of change can take to show up.
const DefaultTTL = 2 * time.Minute

// Index serves the chapter review queue from a cached derivation. The queue is
// O(library) to derive and the route is open to every caller of its permission,
// so a request must not pay that cost: Index keeps the derived rows and hands out
// pages and counts as slices of them (Select).
//
// A cached derivation is valid while the chapter generation
// (database.ChapterSetScanner.ChapterGeneration) is unchanged and the TTL has not
// run out. Concurrent callers that need a rebuild share one Derive (singleflight,
// keyed on the generation so a caller that arrives after a write never joins a
// build that began before it).
type Index struct {
	deps Deps
	ttl  time.Duration
	now  func() time.Time

	mu     sync.Mutex
	cached *snapshot
	group  singleflight.Group
}

// snapshot is one derivation, immutable once published. Select reads rows
// without copying the slice, so nothing may modify it afterwards.
type snapshot struct {
	rows    []Row
	gen     uint64
	builtAt time.Time
}

// NewIndex returns an Index over d. A ttl of zero or less means DefaultTTL.
func NewIndex(d Deps, ttl time.Duration) *Index {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Index{deps: d, ttl: ttl, now: time.Now}
}

// Query answers q from the cached derivation, rebuilding it first when stale.
func (ix *Index) Query(ctx context.Context, q Query) (Result, error) {
	rows, err := ix.rows(ctx)
	if err != nil {
		return Result{}, err
	}
	return Select(rows, q), nil
}

func (ix *Index) rows(ctx context.Context) ([]Row, error) {
	if err := ix.deps.validate(); err != nil {
		return nil, err
	}
	gen := ix.deps.Sets.ChapterGeneration()
	if s := ix.fresh(gen); s != nil {
		return s.rows, nil
	}
	// The shared build outlives any one caller's cancellation (WithoutCancel), and
	// each caller waits on its own context, so one client hanging up neither fails
	// the others nor wastes a half-finished derivation.
	buildCtx := context.WithoutCancel(ctx)
	ch := ix.group.DoChan(strconv.FormatUint(gen, 10), func() (any, error) {
		// The generation is read BEFORE the scan, so the snapshot is current as of
		// gen or newer, never older: at worst it rebuilds once more than needed.
		rows, err := Derive(buildCtx, ix.deps)
		if err != nil {
			return nil, err
		}
		s := &snapshot{rows: rows, gen: gen, builtAt: ix.now()}
		ix.mu.Lock()
		// Never replace a newer generation's snapshot with an older one.
		if ix.cached == nil || ix.cached.gen <= s.gen {
			ix.cached = s
		}
		ix.mu.Unlock()
		return s, nil
	})
	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case res := <-ch:
		if res.Err != nil {
			return nil, res.Err
		}
		return res.Val.(*snapshot).rows, nil
	}
}

// fresh returns the cached snapshot when it is for gen and inside the TTL.
func (ix *Index) fresh(gen uint64) *snapshot {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	if s := ix.cached; s != nil && s.gen == gen && ix.now().Sub(s.builtAt) < ix.ttl {
		return s
	}
	return nil
}

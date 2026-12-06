// file: internal/chapterreview/index.go
// version: 1.1.0
// guid: 5c0e8b17-3a42-4d96-b1f7-e9a2d4706c85
// last-edited: 2026-12-06

package chapterreview

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var indexLog = logger.New("chapterreview.index")

// DefaultTTL bounds how long a derived queue is trusted when nothing the store
// counts has changed. The two generations (chapterGeneration below) cover every
// write this process makes to the chapter table, the refusal items, and the book,
// book-file, author and version rows the queue lists from; they do not see another
// process's writes. The TTL is how long that kind of change can take to show up,
// and the only thing it bounds: past it the last queue is still served while one
// refresh runs in the background (see Index), and only when no counted write has
// happened since that queue was built.
const DefaultTTL = 2 * time.Minute

// MaxStaleFactor caps how long that last queue is served: past MaxStaleFactor*ttl a
// request waits for a rebuild instead, so a refresh that keeps failing becomes an
// error a request can see rather than a queue frozen at an old answer.
const MaxStaleFactor = 10

// RefreshBackoff is how long background refreshes stop after one fails (capped at
// the TTL). Without it every request past the TTL starts a full-library derivation
// that fails the same way, one at a time, back to back. The failure is logged once
// per refresh, so once per window.
const RefreshBackoff = 30 * time.Second

// buildKey is the one singleflight key: at most one derivation runs at a time.
const buildKey = "derive"

// generations is the pair of store counters a snapshot is compared with:
// database.ChapterSetScanner.ChapterGeneration (chapter table and refusal items)
// and ListingGeneration (a change to a listed field of a book, book-file or author
// row, or to which version is active; not a scan's per-file stamps). They are
// compared component by component, never summed: a sum can be equal while one
// component is behind.
type generations struct{ chapter, listing uint64 }

// covers reports whether a snapshot read at g saw every write need counts.
func (g generations) covers(need generations) bool {
	return g.chapter >= need.chapter && g.listing >= need.listing
}

// Index serves the chapter review queue from a cached derivation. The queue is
// O(library) to derive and the route is open to every caller of its permission,
// so a request must not pay that cost: Index keeps the derived table and answers
// pages and counts from it (table.Select).
//
// Freshness. A snapshot records both generations, read just BEFORE its scan, so
// its data is current as of those generations or newer. A request reads them when
// it arrives and needs a snapshot that covers both:
//
//   - a snapshot that covers them and is younger than the TTL is served as is;
//   - one that covers them but is older than the TTL (only time has passed, no
//     counted write) is served as is while a single refresh runs in the
//     background, until MaxStaleFactor*ttl;
//   - an older one, or none, makes the request wait for a build. A request never
//     returns data older than a counted write that happened before it arrived: a
//     chapter write, a refusal write, a book or file write, soft-delete, merge,
//     retire, move, duration write, delete, or a version swap.
//
// Builds. At most one derivation is in flight, whatever the generations do.
// Every writer bumps them, so a scan or backfill moves them continuously; a build
// per generation (the earlier design) started a full-library derivation for every
// request in that window. Now every request that arrives during a build waits for
// it, and the ones it does not satisfy (they arrived after a write that build
// began before) wait for the next one, which they all share: two builds serve any
// number of requests that arrive during one.
type Index struct {
	deps    Deps
	ttl     time.Duration
	backoff time.Duration
	now     func() time.Time

	mu     sync.Mutex
	cached *snapshot
	// refreshFailedAt is when the last background refresh failed; zero when the
	// last build succeeded. Background refreshes wait out RefreshBackoff after it.
	refreshFailedAt time.Time
	group           singleflight.Group
}

// snapshot is one derivation, immutable once published.
type snapshot struct {
	table   *table
	gens    generations
	builtAt time.Time // when it was published; the TTL runs from here
}

// NewIndex returns an Index over d. A ttl of zero or less means DefaultTTL.
func NewIndex(d Deps, ttl time.Duration) *Index {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Index{deps: d, ttl: ttl, backoff: min(RefreshBackoff, ttl), now: time.Now}
}

// Query answers q from the cached derivation, rebuilding it first when it is too
// old for this request.
func (ix *Index) Query(ctx context.Context, q Query) (Result, error) {
	t, err := ix.table(ctx)
	if err != nil {
		return Result{}, err
	}
	return t.Select(q), nil
}

// state is what lookup decides about the cached snapshot for one request.
type state int

const (
	mustBuild state = iota // none, or older than the request's generations, or past the stale cap
	fresh                  // covers them and inside the TTL
	stale                  // covers them, past the TTL: serve it and refresh behind it
)

// generations reads both counters.
func (ix *Index) generations() generations {
	return generations{chapter: ix.deps.Sets.ChapterGeneration(), listing: ix.deps.Sets.ListingGeneration()}
}

func (ix *Index) table(ctx context.Context) (*table, error) {
	if err := ix.deps.validate(); err != nil {
		return nil, err
	}
	// The generations this request must see: every counted write before this line.
	need := ix.generations()
	// Two passes at most: a build this request joins may have started before its
	// write, and the one it then waits for starts after it.
	for {
		seen := ix.current()
		s, st := ix.lookup(need)
		switch st {
		case fresh:
			return s.table, nil
		case stale:
			if ix.refreshAllowed() {
				ix.build(context.Background(), need, s, true)
			}
			return s.table, nil
		}
		ch := ix.build(ctx, need, seen, false)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res := <-ch:
			if res.Err != nil {
				return nil, res.Err
			}
			if snap := res.Val.(*snapshot); snap.gens.covers(need) {
				return snap.table, nil
			}
		}
	}
}

// current is the published snapshot, nil before the first build.
func (ix *Index) current() *snapshot {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.cached
}

// lookup classifies the cached snapshot for a request that needs generations need.
func (ix *Index) lookup(need generations) (*snapshot, state) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s := ix.cached
	if s == nil || !s.gens.covers(need) {
		return nil, mustBuild
	}
	switch age := ix.now().Sub(s.builtAt); {
	case age < ix.ttl:
		return s, fresh
	case age < ix.ttl*MaxStaleFactor:
		return s, stale
	}
	return nil, mustBuild
}

// refreshAllowed reports whether a background refresh may start: not within
// RefreshBackoff of the last one that failed.
func (ix *Index) refreshAllowed() bool {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	return ix.refreshFailedAt.IsZero() || ix.now().Sub(ix.refreshFailedAt) >= ix.backoff
}

// build joins the derivation in flight or starts one, and returns its result
// channel (buffered: a caller that does not wait may drop it).
//
// The build outlives any one caller's cancellation (WithoutCancel; the background
// refresh passes context.Background, because the handler is built without a
// server-lifetime context to pass; a refresh in flight at shutdown ends with the
// process), and each waiting caller selects on its own context, so one client
// hanging up neither fails the others nor wastes a half-finished derivation.
// background says nobody waits on this build's error: it is logged here, once per
// build, and starts the refresh backoff. need is what the caller that starts the
// call must see (the generations it read on arrival), and seen is the snapshot
// that caller's lookup judged (nil if none).
func (ix *Index) build(ctx context.Context, need generations, seen *snapshot, background bool) <-chan singleflight.Result {
	buildCtx := context.WithoutCancel(ctx)
	return ix.group.DoChan(buildKey, func() (any, error) {
		// A build published between the starting caller's lookup and this call
		// becoming the one in flight. If it covers what the caller needs, it is
		// the answer: no derivation. The generations-read-inside shortcut below
		// cannot catch this under continuous writes, because they have always moved
		// past the published snapshot, so every request that lost the race between
		// its lookup and DoChan started one more full derivation (3 or 4 for a
		// burst that two builds serve). This only fires when a snapshot newer than
		// the one the caller judged exists. A joiner that needs more than it covers
		// goes round one more pass in table.
		if cur := ix.current(); cur != nil && cur != seen {
			if s, st := ix.lookup(need); st == fresh {
				return s, nil
			}
		}
		// The generations are read INSIDE the build, before the scan: the snapshot
		// is current as of them or newer, never older (at worst the next request
		// rebuilds once more than needed), and they are as new as any caller that
		// joined this call before it ran. The shortcut below compares against them,
		// not against the generations the caller that started this call read: that
		// caller's may be older than a joiner's, and a snapshot that covers only
		// the older ones would send the joiner round another pass.
		gens := ix.generations()
		// Another build may have published between the caller's lookup and this
		// call becoming the one in flight; that one already serves everyone here.
		if s, st := ix.lookup(gens); st == fresh {
			return s, nil
		}
		rows, err := Derive(buildCtx, ix.deps)
		if err != nil {
			if background {
				ix.mu.Lock()
				ix.refreshFailedAt = ix.now()
				ix.mu.Unlock()
				indexLog.Warn("chapter review: background refresh failed, serving the previous queue and backing off %s: %v", ix.backoff, err)
			}
			return nil, err
		}
		// The TTL runs from publication, not from the scan's start: a derivation
		// that takes longer than the TTL would otherwise publish an already-stale
		// snapshot and every request would start the next one.
		s := &snapshot{table: newTable(rows), gens: gens, builtAt: ix.now()}
		ix.mu.Lock()
		// Builds never overlap (one singleflight key), so gens only moves forward
		// from one published snapshot to the next.
		ix.cached = s
		ix.refreshFailedAt = time.Time{}
		ix.mu.Unlock()
		return s, nil
	})
}

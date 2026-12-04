// file: internal/chapterreview/index.go
// version: 1.0.0
// guid: 5c0e8b17-3a42-4d96-b1f7-e9a2d4706c85
// last-edited: 2026-12-04

package chapterreview

import (
	"context"
	"sync"
	"time"

	"golang.org/x/sync/singleflight"

	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

var indexLog = logger.New("chapterreview.index")

// DefaultTTL bounds how long a derived queue is trusted when the chapter table
// has not changed. The chapter generation covers every chapter write and refusal
// write; it does not see a book row or book file changing (a scan adding a book,
// a file retired), which also moves what the queue derives. The TTL is how long
// that kind of change can take to show up. Past it the last queue is still served
// while one refresh runs in the background (see Index).
const DefaultTTL = 2 * time.Minute

// MaxStaleFactor caps how long that last queue is served: past MaxStaleFactor*ttl a
// request waits for a rebuild instead, so a refresh that keeps failing becomes an
// error a request can see rather than a queue frozen at an old answer.
const MaxStaleFactor = 10

// buildKey is the one singleflight key: at most one derivation runs at a time.
const buildKey = "derive"

// Index serves the chapter review queue from a cached derivation. The queue is
// O(library) to derive and the route is open to every caller of its permission,
// so a request must not pay that cost: Index keeps the derived table and answers
// pages and counts from it (table.Select).
//
// Freshness. A snapshot records the chapter generation
// (database.ChapterSetScanner.ChapterGeneration) read just BEFORE its scan, so
// its data is current as of that generation or newer. A request reads the
// generation when it arrives and needs a snapshot at least that new:
//
//   - a snapshot that new and younger than the TTL is served as is;
//   - one that new but older than the TTL (only time has passed) is served as is
//     while a single refresh runs in the background, until MaxStaleFactor*ttl;
//   - an older one, or none, makes the request wait for a build. A request never
//     returns data older than a chapter write that happened before it arrived.
//
// Builds. At most one derivation is in flight, whatever the generation does.
// Every writer bumps the generation, so a scan or backfill moves it continuously;
// a build per generation (the earlier design) started a full-library derivation for
// every request in that window. Now every request that arrives during a build
// waits for it, and the ones it does not satisfy (they arrived after a write that
// build began before) wait for the next one, which they all share: two builds
// serve any number of requests that arrive during one.
type Index struct {
	deps Deps
	ttl  time.Duration
	now  func() time.Time

	mu     sync.Mutex
	cached *snapshot
	group  singleflight.Group
}

// snapshot is one derivation, immutable once published.
type snapshot struct {
	table   *table
	gen     uint64
	builtAt time.Time // when it was published; the TTL runs from here
}

// NewIndex returns an Index over d. A ttl of zero or less means DefaultTTL.
func NewIndex(d Deps, ttl time.Duration) *Index {
	if ttl <= 0 {
		ttl = DefaultTTL
	}
	return &Index{deps: d, ttl: ttl, now: time.Now}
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
	mustBuild state = iota // none, or older than the request's generation, or past the stale cap
	fresh                  // current and inside the TTL
	stale                  // current, past the TTL: serve it and refresh behind it
)

func (ix *Index) table(ctx context.Context) (*table, error) {
	if err := ix.deps.validate(); err != nil {
		return nil, err
	}
	// The generation this request must see: every write before this line.
	need := ix.deps.Sets.ChapterGeneration()
	// Two passes at most: a build this request joins may have started before its
	// write, and the one it then waits for starts after it.
	for {
		s, st := ix.lookup(need)
		switch st {
		case fresh:
			return s.table, nil
		case stale:
			ix.build(context.Background(), need, true)
			return s.table, nil
		}
		ch := ix.build(ctx, need, false)
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case res := <-ch:
			if res.Err != nil {
				return nil, res.Err
			}
			if snap := res.Val.(*snapshot); snap.gen >= need {
				return snap.table, nil
			}
		}
	}
}

// lookup classifies the cached snapshot for a request that needs generation need.
func (ix *Index) lookup(need uint64) (*snapshot, state) {
	ix.mu.Lock()
	defer ix.mu.Unlock()
	s := ix.cached
	if s == nil || s.gen < need {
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

// build joins the derivation in flight or starts one, and returns its result
// channel (buffered: a caller that does not wait may drop it).
//
// The build outlives any one caller's cancellation (WithoutCancel; the background
// refresh passes context.Background), and each waiting caller selects on its own
// context, so one client hanging up neither fails the others nor wastes a
// half-finished derivation. background says nobody waits on this build's error: it
// is logged here, once per build, instead.
func (ix *Index) build(ctx context.Context, need uint64, background bool) <-chan singleflight.Result {
	buildCtx := context.WithoutCancel(ctx)
	return ix.group.DoChan(buildKey, func() (any, error) {
		// Another build may have published between the caller's lookup and this
		// call becoming the one in flight; that one already serves this request.
		if s, st := ix.lookup(need); st == fresh {
			return s, nil
		}
		// The generation is read BEFORE the scan, so the snapshot is current as of
		// gen or newer, never older: at worst the next request rebuilds once more
		// than needed.
		gen := ix.deps.Sets.ChapterGeneration()
		rows, err := Derive(buildCtx, ix.deps)
		if err != nil {
			if background {
				indexLog.Warn("chapter review: background refresh failed, serving the previous queue: %v", err)
			}
			return nil, err
		}
		// The TTL runs from publication, not from the scan's start: a derivation
		// that takes longer than the TTL would otherwise publish an already-stale
		// snapshot and every request would start the next one.
		s := &snapshot{table: newTable(rows), gen: gen, builtAt: ix.now()}
		ix.mu.Lock()
		// Builds never overlap (one singleflight key), so gen only moves forward
		// from one published snapshot to the next.
		ix.cached = s
		ix.mu.Unlock()
		return s, nil
	})
}

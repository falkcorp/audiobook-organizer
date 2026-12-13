// file: internal/server/search_observer.go
// guid: 6a1d9c3e-8f42-4b57-a0e6-3c7b5d2f9e18

package server

import (
	"slices"
	"sync"
	"sync/atomic"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/searchcache"
)

// installSearchObserver creates the store change log and installs the server's
// one database.ChangeObserver on the store. NewServer calls it right after the
// Server exists, before the service registry is built and before any goroutine
// can write, so no write misses the observer.
//
// There is exactly one observer slot on the store (PebbleStore.changeObs), so
// everything that needs to hear about store writes is composed inside
// serverChangeObserver rather than registered next to it.
func (s *Server) installSearchObserver() {
	s.searchChanges = searchcache.NewChangeLog(searchcache.DefaultRingSize)
	obs, ok := database.AsCapability[database.ChangeObservable](s.store)
	if !ok {
		// Nothing tells a store without the capability's writes to the index,
		// so search would silently go stale. Every production store is a
		// PebbleStore; a double without the hook is a test.
		searchCacheLog.Warn("search: store %T does not report writes (no ChangeObservable); the search index and result cache will not follow its writes", s.store)
		return
	}
	o := &serverChangeObserver{s: s}
	obs.SetChangeObserver(o)
	// By identity, so a server shutting down never removes the observer a
	// newer server installed on the same store.
	s.releaseSearchObserver = func() { obs.ClearChangeObserver(o) }
}

// renameFanOutWorkers bounds how many author/series rename fan-outs run at
// once. Each one reads every book of the author or series; when memdb is
// short rows that read is a full Pebble book scan, so a bulk rename pass
// (author strip-merge, duplicate merge) must not start one scan per rename.
const renameFanOutWorkers = 2

// serverChangeObserver is the one database.ChangeObserver the server installs
// on its store. Every store write that can change a search result reaches the
// search result cache through it:
//
//   - the change log the cache patches itself from (searchChanges.Record), for
//     every book written, created, deleted or re-tagged;
//   - rename fan-out (AuthorRenamed, SeriesRenamed): every book carrying the
//     renamed name in its document is recorded, and marked dirty in the
//     full-text index (markRenamedBooks), because no write to those books
//     stages a mark for them.
//
// The full-text index itself does not hear from the observer. A book-row or
// tag-row write stages the book's dirty mark into its own batch
// (searchindex.Stager, F7-09 ruling R18), so the mark commits if and only if
// the write does, and core's reconciler indexes it; the reconciler reports
// each document it loads back to the change log (searchindex.Options
// .OnDocument -> RecordSearchChange), because the cache must not keep a
// result that read the book's previous document.
//
// The store contract (change_observer.go) is that implementations are cheap
// and never call back into the store synchronously, because several hooks fire
// while a store lock is held. Record is an in-memory append; the fan-out and
// its marks run on their own goroutines.
type serverChangeObserver struct {
	s *Server

	// Rename fan-outs waiting for a worker, coalesced by (kind, id): a queued
	// fan-out has not read its books yet, so it already covers a second
	// rename of the same author or series.
	mu      sync.Mutex
	pending map[fanOutKey]func() ([]database.BookCore, error)
	queue   []fanOutKey
	workers int
}

type fanOutKey struct {
	kind string
	id   int
}

// BooksChanged is told about book rows written, created or deleted: the result
// cache records them. Their index marks were staged in the write's batch.
func (o *serverChangeObserver) BooksChanged(ids ...string) {
	o.s.searchChanges.Record(ids...)
}

// BooksNeedReindex is told about books whose search document changed without a
// book-row write: tag writes. The cache records them; the tag rows' own batch
// staged their index marks.
func (o *serverChangeObserver) BooksNeedReindex(ids ...string) {
	o.s.searchChanges.Record(ids...)
}

// BookCreditsChanged is told about author/narrator junction rows. The search
// document is built from the book row and never reads the junction, so this
// invalidates cached results only; scheduling a re-index would rebuild an
// identical document (and a credit edit that also writes the book row reports
// that through BooksChanged).
func (o *serverChangeObserver) BookCreditsChanged(ids ...string) {
	o.s.searchChanges.Record(ids...)
}

// AuthorRenamed fans out to every book carrying the author's name in its
// search document. It runs off the caller's goroutine because the store fires
// it while holding the author name-index lock. searchFanOutBusy covers the
// fan-out and its marks, so a test can wait for both.
func (o *serverChangeObserver) AuthorRenamed(authorID int) {
	o.fanOut(func() ([]database.BookCore, error) {
		return o.s.store.GetBooksByAuthorIDForRelinkCore(authorID)
	}, "author", authorID)
}

// SeriesRenamed is AuthorRenamed for series: every version, not just
// primaries, carries the series name in its document.
func (o *serverChangeObserver) SeriesRenamed(seriesID int) {
	o.fanOut(func() ([]database.BookCore, error) {
		return o.s.store.GetBooksBySeriesIDAllVersions(seriesID)
	}, "series", seriesID)
}

// fanOut queues a rename fan-out and returns at once: the store calls it while
// holding its name-index lock. At most renameFanOutWorkers run at a time;
// workers start on demand and exit when the queue is empty. searchFanOutBusy
// counts every queued fan-out.
func (o *serverChangeObserver) fanOut(load func() ([]database.BookCore, error), kind string, id int) {
	k := fanOutKey{kind: kind, id: id}
	o.mu.Lock()
	if _, queued := o.pending[k]; queued {
		o.mu.Unlock()
		return
	}
	if o.pending == nil {
		o.pending = map[fanOutKey]func() ([]database.BookCore, error){}
	}
	o.pending[k] = load
	o.queue = append(o.queue, k)
	atomic.AddInt32(&o.s.searchFanOutBusy, 1)
	start := o.workers < renameFanOutWorkers
	if start {
		o.workers++
	}
	o.mu.Unlock()
	if start {
		go o.drainFanOuts()
	}
}

func (o *serverChangeObserver) drainFanOuts() {
	for {
		o.mu.Lock()
		if len(o.queue) == 0 {
			o.workers--
			o.queue = nil
			o.mu.Unlock()
			return
		}
		k := o.queue[0]
		o.queue = o.queue[1:]
		load := o.pending[k]
		delete(o.pending, k)
		o.mu.Unlock()
		o.runFanOut(load, k.kind, k.id)
		atomic.AddInt32(&o.s.searchFanOutBusy, -1)
	}
}

func (o *serverChangeObserver) runFanOut(load func() ([]database.BookCore, error), kind string, id int) {
	s := o.s
	books, err := load()
	if err != nil {
		// The rename is in the store but the cached results naming the old
		// name cannot be found book by book: invalidate everything.
		searchCacheLog.Warn("search cache: %s %d rename fan-out failed, invalidating all: %v", kind, id, err)
		s.searchChanges.RecordAll()
		return
	}
	ids := make([]string, 0, len(books))
	for i := range books {
		ids = append(ids, books[i].ID)
	}
	s.searchChanges.Record(ids...)
	s.markRenamedBooks(ids)
}

// renameMarkChunk bounds the ids one bookIndexMarks call marks, so a rename of
// a prolific author commits as several modest batches, not one huge one.
const renameMarkChunk = 256

// markRenamedBooks queues ids for bookIndexMarks and makes sure one flusher is
// running. Ids queued while a flush runs are coalesced into its next pass. A
// no-op without a marker (no full-text index handed over).
func (s *Server) markRenamedBooks(ids []string) {
	if s.bookIndexMarks == nil || len(ids) == 0 {
		return
	}
	s.renameMarksMu.Lock()
	if s.renameMarks == nil {
		s.renameMarks = map[string]struct{}{}
	}
	for _, id := range ids {
		s.renameMarks[id] = struct{}{}
	}
	start := !s.renameMarksFlushing
	if start {
		s.renameMarksFlushing = true
		atomic.AddInt32(&s.searchFanOutBusy, 1)
	}
	s.renameMarksMu.Unlock()
	if start {
		go s.flushRenameMarks()
	}
}

// flushRenameMarks marks every queued id, a chunk per bookIndexMarks call,
// until the queue is empty. A failed chunk is logged with its size: those
// books keep their old author or series name in the index until they are
// next written or the index is rebuilt.
//
// It runs on a plain goroutine rather than bgWG: a mark is a short core
// batch, and Shutdown's bgWG drain must not wait on a rename that a write
// fired after the drain began. bgCtx bounds it, so a shutdown stops it.
func (s *Server) flushRenameMarks() {
	defer atomic.AddInt32(&s.searchFanOutBusy, -1)
	for {
		s.renameMarksMu.Lock()
		if len(s.renameMarks) == 0 {
			s.renameMarksFlushing = false
			s.renameMarksMu.Unlock()
			return
		}
		ids := make([]string, 0, len(s.renameMarks))
		for id := range s.renameMarks {
			ids = append(ids, id)
		}
		clear(s.renameMarks)
		s.renameMarksMu.Unlock()
		for chunk := range slices.Chunk(ids, renameMarkChunk) {
			if err := s.bookIndexMarks(s.bgCtx, chunk); err != nil {
				searchCacheLog.Warn("search index: marking %d renamed books dirty failed; they keep the old name in the index until rewritten or rebuilt: %v", len(chunk), err)
			}
		}
	}
}

// releaseSearchAndAuthority detaches this server's change observer from the
// store and unregisters its authority provider, each by identity. Idempotent.
func (s *Server) releaseSearchAndAuthority() {
	if s.releaseSearchObserver != nil {
		s.releaseSearchObserver()
	}
	if s.releaseAuthorityProvider != nil {
		s.releaseAuthorityProvider()
	}
}

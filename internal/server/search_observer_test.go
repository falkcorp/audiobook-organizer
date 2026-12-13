// file: internal/server/search_observer_test.go
// guid: d7e3b1a4-6f28-4c95-b0a7-8e2f5c1d9a36

package server

import (
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"golang.org/x/sync/errgroup"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex/searchindextest"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/search"
)

// newObserverServer builds a Server over a real in-memory Pebble store with the
// server's own change observer installed (NewServer does that) and no index.
func newObserverServer(t *testing.T) (*Server, *database.PebbleStore) {
	t.Helper()
	store, err := database.NewPebbleStoreInMemory(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("pebble: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	srv := newTestServer(t, store)
	return srv, store
}

// newLiveServer builds a Server over books' store on core storage with the
// full-text index open and the stager installed (searchindextest.LiveStore),
// handed over as the flip hands it (WithBookIndex, WithBookIndexMarks).
//
// The index's OnDocument records each document the reconciler loads into the
// server's change log, as books' module wires it (module.go), so the result
// cache sees reconciler commits here exactly as in production.
func newLiveServer(tb testing.TB) (*Server, *searchindextest.LiveStore) {
	tb.Helper()
	var srvRef atomic.Pointer[Server]
	live := searchindextest.OpenLive(tb, searchindex.Options{
		OnDocument: func(id string) { srvRef.Load().RecordSearchChange(id) },
	})
	srv := newTestServerWith(tb, live.Store, WithBookIndex(live.Index), WithBookIndexMarks(live.Marker()))
	srvRef.Store(srv)
	return srv, live
}

// changedSince is what the change log recorded after gen.
func changedSince(t *testing.T, srv *Server, gen uint64) []string {
	t.Helper()
	changed, _, ok := srv.searchChanges.ChangedSince(gen, 1000)
	if !ok {
		t.Fatal("the change log window overflowed")
	}
	return changed
}

// liveIDs searches the server's index in the app's query language.
func liveIDs(t *testing.T, srv *Server, text string) []string {
	t.Helper()
	ast, err := search.ParseQuery(text)
	must(t, err)
	q, _, err := search.TranslateAt(ast, time.Now())
	must(t, err)
	out, err := srv.searchIndex.AllIDs(t.Context(), q)
	must(t, err)
	slices.Sort(out)
	return out
}

// The server hands the registry, the services and the scanner the store it was
// given: no decorator sits between them and the observer's hooks, and a plain
// type assertion on it succeeds.
func TestNewServer_StoreIsTheRawObservedStore(t *testing.T) {
	srv, store := newObserverServer(t)
	if srv.store != database.Store(store) {
		t.Fatalf("server store %T is not the store NewServer was given", srv.store)
	}
	if !isRawStore(srv.store) {
		t.Fatalf("server store %T is a decorator", srv.store)
	}
	if _, ok := srv.store.(*database.PebbleStore); !ok {
		t.Fatal("a bare *PebbleStore assertion on the server store failed")
	}
	if srv.searchChanges == nil {
		t.Fatal("NewServer did not create the search change log")
	}
}

// Every write path HEAD's indexedStore decorator intercepted, plus the ones it
// never saw, records the book it touched in the result cache's change log (and
// nothing else), and stages that book's index mark in its own batch, so the
// index follows (searchindex's TestEveryBookWriteReachesTheIndex holds the
// index answers themselves).
func TestSearchObserver_EveryWritePathRecordsAndMarks(t *testing.T) {
	const target, control = "target-book", "control-book"
	paths := []struct {
		name string
		do   func(t *testing.T, s *database.PebbleStore)
	}{
		{"CreateBook", func(t *testing.T, s *database.PebbleStore) {
			must(t, createBook(s, "created-book", "Fresh Title"))
		}},
		{"UpdateBook", func(t *testing.T, s *database.PebbleStore) {
			b, err := s.GetBookByID(target)
			must(t, err)
			b.Title = "Updated Title"
			_, err = s.UpdateBook(target, b)
			must(t, err)
		}},
		{"ModifyBook", func(t *testing.T, s *database.PebbleStore) {
			_, err := s.ModifyBook(target, func(b *database.Book) error { b.Title = "Modified Title"; return nil })
			must(t, err)
		}},
		{"FillBookMediaInfo", func(t *testing.T, s *database.PebbleStore) {
			secs := 3600
			updated, err := s.FillBookMediaInfo(target, database.BookMediaInfoPatch{Duration: &secs})
			must(t, err)
			if updated == nil || updated.Duration == nil || *updated.Duration != secs {
				t.Fatalf("the patch did not apply (the test would prove nothing): %+v", updated)
			}
		}},
		{"DeleteBook", func(t *testing.T, s *database.PebbleStore) {
			must(t, s.DeleteBook(target))
		}},
		{"AddBookTag (tag write)", func(t *testing.T, s *database.PebbleStore) {
			must(t, s.AddBookTag(target, "synthetic-tag"))
		}},
	}
	for _, p := range paths {
		t.Run(p.name, func(t *testing.T) {
			srv, live := newLiveServer(t)
			must(t, createBook(live.Store, target, "Original Title"))
			must(t, createBook(live.Store, control, "Control Title"))
			live.Drain(t)
			gen := srv.searchChanges.Generation()

			p.do(t, live.Store)

			want := target
			if p.name == "CreateBook" {
				want = "created-book"
			}
			changed := changedSince(t, srv, gen)
			if len(changed) == 0 {
				t.Fatalf("%s: nothing reached the change log", p.name)
			}
			for _, id := range changed {
				if id != want {
					t.Fatalf("%s: recorded %q, want only %q (all: %v)", p.name, id, want, changed)
				}
			}
			if n := live.Marks(t); n != 1 {
				t.Fatalf("%s: %d books marked for the index, want exactly %s", p.name, n, want)
			}
		})
	}
}

// Credit junction rows are not in the search document (BookDocument reads
// AuthorID and Narrator off the book row), so rewriting them invalidates
// cached results and marks NO book for the index; a credit edit that also
// writes the book row marks exactly that book.
func TestSearchObserver_CreditJunctionWritesRecordButDoNotMark(t *testing.T) {
	srv, live := newLiveServer(t)
	store := live.Store
	const bookID = "credited-book"
	must(t, createBook(store, bookID, "Credited Title"))
	a, err := store.CreateAuthor("Synthetic Writer")
	must(t, err)
	n, err := store.CreateNarrator("Synthetic Reader")
	must(t, err)
	live.Drain(t)

	gen := srv.searchChanges.Generation()
	must(t, store.SetBookAuthors(bookID, []database.BookAuthor{{BookID: bookID, AuthorID: a.ID, Role: "author", Position: 0}}))
	must(t, store.SetBookNarrators(bookID, []database.BookNarrator{{BookID: bookID, NarratorID: n.ID, Role: "narrator", Position: 0}}))
	if m := live.Marks(t); m != 0 {
		t.Fatalf("junction-only writes marked %d books; the document does not read the junction", m)
	}
	if changed := changedSince(t, srv, gen); !slices.Contains(changed, bookID) {
		t.Fatalf("junction writes did not reach the result-cache change log (changed=%v)", changed)
	}

	_, _, err = store.ModifyBookCredits(bookID, func(b *database.Book, c *database.BookCreditsEdit) error {
		b.Title = "Credited Again"
		c.Authors = []database.BookAuthor{{AuthorID: a.ID, Role: "author", Position: 0}}
		c.Narrators = []database.BookNarrator{{NarratorID: n.ID, Role: "narrator", Position: 0}}
		return nil
	})
	must(t, err)
	if m := live.Marks(t); m != 1 {
		t.Fatalf("ModifyBookCredits marked %d books, want exactly 1", m)
	}
}

// Shutdown removes this server's observer and authority provider by identity:
// an older server shutting down leaves a newer server's observer on the store.
func TestReleaseSearchAndAuthority_IsByIdentity(t *testing.T) {
	store, err := database.NewPebbleStoreInMemory(filepath.Join(t.TempDir(), "db"))
	if err != nil {
		t.Fatalf("pebble: %v", err)
	}
	t.Cleanup(func() { _ = store.Close() })
	older := newTestServer(t, store)
	newer := newTestServer(t, store) // installs its observer over older's

	older.releaseSearchAndAuthority()
	oldGen, newGen := older.searchChanges.Generation(), newer.searchChanges.Generation()
	must(t, createBook(store, "still-observed", "Title"))
	if !slices.Contains(changedSince(t, newer, newGen), "still-observed") {
		t.Fatal("the newer server's observer was removed by the older server's release")
	}
	newer.releaseSearchAndAuthority()
	newGen = newer.searchChanges.Generation()
	must(t, createBook(store, "unobserved", "Title"))
	if got := append(changedSince(t, older, oldGen), changedSince(t, newer, newGen)...); slices.Contains(got, "unobserved") {
		t.Fatalf("a released observer still recorded a write (%v)", got)
	}
}

// StopHook (its body is stopSteps), and releaseUnstarted for a server that never started, must detach
// the observer and the authority provider only after every writer this server
// owns has stopped: a still-running op or background goroutine resolves
// credits and writes books until then. Pinned by source order within each
// function, because neither can be driven to a half-way state in a unit test.
func TestShutdown_ReleasesObserverAndProviderAfterWritersStop(t *testing.T) {
	raw, err := os.ReadFile("server_lifecycle.go")
	must(t, err)
	src := string(raw)
	body := func(sig string) string {
		t.Helper()
		start := strings.Index(src, sig)
		if start < 0 {
			t.Fatalf("server_lifecycle.go no longer declares %q; update this test", sig)
		}
		rest := src[start+len(sig):]
		if end := strings.Index(rest, "\nfunc "); end >= 0 {
			rest = rest[:end]
		}
		return rest
	}
	for _, c := range []struct {
		sig     string
		earlier []string
	}{
		{"func (s *Server) stopSteps(", []string{"s.opRegistry.Shutdown(", "s.bgCancel()", "s.bgWG.Wait()", "p.Stop()"}}, // the plugin registry and its ShutdownAll went at the F7-09 flip
		{"func (s *Server) releaseUnstarted(", []string{"s.bgCancel()", "s.bgWG.Wait()"}},
	} {
		fn := body(c.sig)
		release := strings.Index(fn, "s.releaseSearchAndAuthority()")
		if release < 0 {
			t.Fatalf("%s no longer calls releaseSearchAndAuthority", c.sig)
		}
		for _, earlier := range c.earlier {
			i := strings.Index(fn, earlier)
			if i < 0 {
				t.Fatalf("%s no longer contains %q; update this test", c.sig, earlier)
			}
			if i > release {
				t.Fatalf("%s: releaseSearchAndAuthority runs before %q: writers still running would resolve credits against no authority lists", c.sig, earlier)
			}
		}
	}
}

// A book_file edit reaches the index through the aggregate recompute the store
// runs after it (duration and size are in the search document): the recompute
// writes the book row, and that write stages the book's mark.
func TestSearchObserver_BookFileEditMarksTheBook(t *testing.T) {
	srv, live := newLiveServer(t)
	store := live.Store
	const bookID = "filed-book"
	must(t, createBook(store, bookID, "Filed Title"))
	must(t, store.CreateBookFile(&database.BookFile{ID: "file-1", BookID: bookID, FilePath: "/lib/filed-book.m4b", Format: "m4b", Duration: database.Secs(100)}))
	live.Drain(t)
	before, err := store.GetBookByID(bookID)
	must(t, err)
	gen := srv.searchChanges.Generation()

	_, err = store.ModifyBookFile(bookID, "file-1", func(f *database.BookFile) error { f.Duration = database.Secs(7200); return nil })
	must(t, err)
	after, err := store.GetBookByID(bookID)
	must(t, err)
	if before.Duration != nil && after.Duration != nil && *before.Duration == *after.Duration {
		t.Fatalf("the edit did not change the book aggregate (duration %d); the test proves nothing", *after.Duration)
	}
	if m := live.Marks(t); m != 1 {
		t.Fatalf("a book_file edit that changed the book's aggregates marked %d books, want 1", m)
	}
	if changed := changedSince(t, srv, gen); !slices.Equal(slices.Compact(changed), []string{bookID}) {
		t.Fatalf("recorded %v, want only %q", changed, bookID)
	}
}

// A failed write reports nothing: neither the observer nor the stager fires
// for a write the store did not commit.
func TestSearchObserver_RejectedWriteRecordsNothing(t *testing.T) {
	srv, live := newLiveServer(t)
	gen := srv.searchChanges.Generation()
	if err := createBook(live.Store, "bad:id", "Colon"); err == nil {
		t.Fatal("a colon in the book id was accepted; the test proves nothing")
	}
	if _, err := live.Store.ModifyBook("missing-book", func(*database.Book) error { return nil }); err != nil {
		t.Fatalf("ModifyBook of a missing book: %v", err)
	}
	if changed := changedSince(t, srv, gen); len(changed) != 0 {
		t.Fatalf("writes that committed nothing recorded %v", changed)
	}
	if m := live.Marks(t); m != 0 {
		t.Fatalf("writes that committed nothing marked %d books", m)
	}
}

// An author rename writes no book row: the server's fan-out reads the
// author's books and marks them through WithBookIndexMarks, so once the
// reconciler runs the index carries the new name.
func TestSearchObserver_AuthorRenameReachesTheIndex(t *testing.T) {
	srv, live := newLiveServer(t)
	store := live.Store
	a, err := store.CreateAuthor("Edward Nygma")
	must(t, err)
	_, err = store.CreateBook(&database.Book{ID: "riddle-book", Title: "Question Mark", AuthorID: &a.ID, FilePath: "/lib/riddle.m4b", Format: "m4b"})
	must(t, err)
	live.Drain(t)

	must(t, store.UpdateAuthorName(a.ID, "The Riddler"))
	waitFanOuts(t, srv)
	live.Drain(t)
	if got := liveIDs(t, srv, "author:riddler"); !slices.Equal(got, []string{"riddle-book"}) {
		t.Fatalf("author:riddler = %v after the rename, want [riddle-book]", got)
	}
	if got := liveIDs(t, srv, "author:nygma"); len(got) != 0 {
		t.Fatalf("author:nygma = %v after the rename, want nothing", got)
	}
}

// waitFanOuts waits for every queued rename fan-out and its marks.
func waitFanOuts(t testing.TB, srv *Server) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for atomic.LoadInt32(&srv.searchFanOutBusy) != 0 {
		if time.Now().After(deadline) {
			t.Fatalf("rename fan-outs still busy (%d)", atomic.LoadInt32(&srv.searchFanOutBusy))
		}
		time.Sleep(time.Millisecond)
	}
}

// Concurrent writers, then the reconciler: the index must end up agreeing with
// the store, book for book. Each owned book is written by one goroutine (so its
// final title is known) and one hot book is rewritten by every goroutine
// through ModifyBook (so the reconciler must index the LATEST row). Deleted
// books must be gone from the index. Runs the writers on a fixed pool of 8, and
// is meant for -race.
func TestSearchObserver_ConcurrentWritesLeaveIndexMatchingStore(t *testing.T) {
	srv, live := newLiveServer(t)
	store := live.Store

	const workers, perWorker, rounds = 8, 6, 5
	must(t, createBook(store, "hot-book", "Hot Start"))

	var g errgroup.Group
	g.SetLimit(workers)
	for w := range workers {
		g.Go(func() error {
			for i := range perWorker {
				id := fmt.Sprintf("w%d-b%d", w, i)
				if err := createBook(store, id, "Seed "+id); err != nil {
					return err
				}
				for r := range rounds {
					title := fmt.Sprintf("Round%d Of %s", r, id)
					if _, err := store.ModifyBook(id, func(b *database.Book) error { b.Title = title; return nil }); err != nil {
						return err
					}
					if _, err := store.ModifyBook("hot-book", func(b *database.Book) error {
						b.Title = fmt.Sprintf("Hot Writer%d Round%d", w, r)
						return nil
					}); err != nil {
						return err
					}
				}
				if i%3 == 0 {
					if err := store.DeleteBook(id); err != nil {
						return err
					}
				}
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		t.Fatalf("writer: %v", err)
	}
	live.Drain(t)

	live2, err := store.ListBookIDs()
	must(t, err)
	wantIndexed := map[string]bool{}
	for _, id := range live2 {
		if id != "hot-book" {
			wantIndexed[id] = true
		}
	}
	gotIndexed := map[string]bool{}
	for _, id := range liveIDs(t, srv, fmt.Sprintf("title:round%d", rounds-1)) {
		if id != "hot-book" {
			gotIndexed[id] = true
		}
	}
	if len(wantIndexed) != workers*perWorker-workers*(perWorker/3) {
		t.Fatalf("store holds %d owned books; the delete schedule changed under the test", len(wantIndexed))
	}
	if !maps.Equal(gotIndexed, wantIndexed) {
		t.Fatalf("index and store disagree\nindex: %v\nstore: %v", sortedKeys(gotIndexed), sortedKeys(wantIndexed))
	}
	final, err := store.GetBookByID("hot-book")
	must(t, err)
	if hot := liveIDs(t, srv, fmt.Sprintf("title:%q", final.Title)); !slices.Equal(hot, []string{"hot-book"}) {
		t.Fatalf("hot-book's index document does not carry the store's final title %q; hits = %v", final.Title, hot)
	}
}

func sortedKeys(m map[string]bool) []string {
	out := make([]string, 0, len(m))
	for k := range m {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

func createBook(s *database.PebbleStore, id, title string) error {
	_, err := s.CreateBook(&database.Book{ID: id, Title: title, FilePath: "/lib/" + id + ".m4b", Format: "m4b"})
	return err
}

func must(t *testing.T, err error) {
	t.Helper()
	if err != nil {
		t.Fatal(err)
	}
}

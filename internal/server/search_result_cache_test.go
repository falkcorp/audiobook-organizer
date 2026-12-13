// file: internal/server/search_result_cache_test.go
// guid: 220a3f36-7c10-426f-a8ee-c3fefa2ee20e

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"math/rand"
	"net/http"
	"net/http/httptest"
	"os"
	"slices"
	"sort"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/gin-gonic/gin"

	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex/searchindextest"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/searchcache"
)

type searchCacheFixture struct {
	srv     *Server
	live    *searchindextest.LiveStore
	pebble  *database.PebbleStore
	authors []*database.Author
	series  []*database.Series
	bookIDs []string
}

var fixtureWords = []string{"alpha", "bravo", "charlie", "delta", "echo", "foxtrot", "golf", "hotel", "india", "juliet"}

// newSearchCacheServer builds a Server over books' store on core storage with
// the core full-text index open (newLiveServer) and the result cache enabled,
// seeded with n books over a small vocabulary so queries overlap heavily.
func newSearchCacheServer(t testing.TB, n, ringSize int, cfg searchcache.Config) *searchCacheFixture {
	t.Helper()
	srv, live := newLiveServer(t)
	srv.audiobookService.SetSearchIndex(srv.searchIndex)
	if ringSize > 0 {
		srv.searchChanges = searchcache.NewChangeLog(ringSize)
	}
	srv.enableSearchResultCache(cfg)
	// Registered after the store and index cleanups, so it runs before them: a background build or drift rebuild still running when the
	// test ends must finish before what it reads is closed, and before the
	// next test changes a package knob it reads.
	t.Cleanup(func() { waitCacheIdle(t, srv) })

	fx := &searchCacheFixture{srv: srv, live: live, pebble: live.Store}
	rng := rand.New(rand.NewSource(7))
	for i := range 12 {
		a, err := srv.store.CreateAuthor(fmt.Sprintf("%s Writer%d", fixtureWords[i%len(fixtureWords)], i))
		if err != nil {
			t.Fatalf("author: %v", err)
		}
		fx.authors = append(fx.authors, a)
		s, err := srv.store.CreateSeries(fmt.Sprintf("%s Saga%d", fixtureWords[(i+3)%len(fixtureWords)], i), &a.ID)
		if err != nil {
			t.Fatalf("series: %v", err)
		}
		fx.series = append(fx.series, s)
	}
	for i := range n {
		title := fmt.Sprintf("%s %s %d", fixtureWords[rng.Intn(len(fixtureWords))], fixtureWords[rng.Intn(len(fixtureWords))], i)
		a := fx.authors[rng.Intn(len(fx.authors))]
		b := &database.Book{
			ID: fmt.Sprintf("book%04d", i), Title: title, FilePath: fmt.Sprintf("/lib/%d.m4b", i), Format: "m4b",
			AuthorID: &a.ID,
		}
		if rng.Intn(3) == 0 {
			s := fx.series[rng.Intn(len(fx.series))]
			b.SeriesID = &s.ID
		}
		if rng.Intn(5) == 0 {
			f := false
			b.IsPrimaryVersion = &f
		}
		if _, err := srv.store.CreateBook(b); err != nil {
			t.Fatalf("book: %v", err)
		}
		fx.bookIDs = append(fx.bookIDs, b.ID)
	}
	drainQueue(t, fx)
	return fx
}

func primaryOnly() audiobookspkg.ListFilters {
	t := true
	return audiobookspkg.ListFilters{IsPrimaryVersion: &t}
}

// list runs the list pipeline and returns the JSON of the parts a client
// reads (items and count), plus whether it was stale.
func (fx *searchCacheFixture) list(t testing.TB, q string, limit, offset int, f audiobookspkg.ListFilters) (string, bool) {
	t.Helper()
	// The quick-search picker request as the web client sends it: opted in
	// to the 202 and stale answers (Prefer: respond-async, allow-stale).
	ctx := audiobookspkg.WithStaleSearchResponse(audiobookspkg.WithPendingSearchResponse(context.Background()))
	resp, err := fx.srv.buildAudiobookListResponse(ctx, limit, offset, q, nil, nil, f, false)
	if err != nil {
		t.Fatalf("list %q: %v", q, err)
	}
	b, err := json.Marshal(gin.H{"items": resp["items"], "count": resp["count"]})
	if err != nil {
		t.Fatal(err)
	}
	stale, _ := resp["stale"].(bool)
	return string(b), stale
}

func (fx *searchCacheFixture) ids(t testing.TB, q string, f audiobookspkg.ListFilters) []string {
	t.Helper()
	// Same filters buildAudiobookListResponse applies, so ids and list share
	// one cache entry.
	f.ExcludeQuarantined = true
	books, _, _, err := fx.srv.audiobookService.GetAudiobooksPage(context.Background(), 100000, 0, q, nil, nil, f)
	if err != nil {
		t.Fatalf("ids %q: %v", q, err)
	}
	out := make([]string, len(books))
	for i := range books {
		out[i] = books[i].ID
	}
	return out
}

func containsID(ids []string, id string) bool {
	return slices.Contains(ids, id)
}

// TestSearchResultCache_PagesMatchUncached is the property test: over random
// queries, filters, sorts and pages, a page sliced from the cache is
// byte-identical to the same request run without the cache.
func TestSearchResultCache_PagesMatchUncached(t *testing.T) {
	fx := newSearchCacheServer(t, 400, 0, searchcache.Config{})
	cache := fx.srv.searchResults
	rng := rand.New(rand.NewSource(42))
	sorts := []struct{ by, order string }{{"", ""}, {"title", "asc"}, {"title", "desc"}, {"author", "asc"}}
	for range 250 {
		var q string
		switch rng.Intn(5) {
		case 0:
			q = fixtureWords[rng.Intn(len(fixtureWords))]
		case 1:
			q = fixtureWords[rng.Intn(len(fixtureWords))] + " " + fixtureWords[rng.Intn(len(fixtureWords))]
		case 2:
			q = fixtureWords[rng.Intn(len(fixtureWords))][:3] + "*"
		case 3:
			q = "  " + fixtureWords[rng.Intn(len(fixtureWords))] + "   Writer" + fmt.Sprint(rng.Intn(12))
		default:
			q = "Saga" + fmt.Sprint(rng.Intn(12))
		}
		f := audiobookspkg.ListFilters{}
		if rng.Intn(4) != 0 {
			f = primaryOnly()
		}
		f.ExcludeQuarantined = true
		s := sorts[rng.Intn(len(sorts))]
		f.SortBy, f.SortOrder = s.by, s.order
		limit := 1 + rng.Intn(60)
		offset := rng.Intn(120)

		fx.srv.audiobookService.SetSearchResultCache(nil)
		want, _ := fx.list(t, q, limit, offset, f)
		fx.srv.audiobookService.SetSearchResultCache(cache)
		got, stale := fx.list(t, q, limit, offset, f)
		if stale {
			t.Fatalf("query %q served stale with no writes", q)
		}
		if got != want {
			t.Fatalf("query %q limit=%d offset=%d sort=%v: cached page differs\n got: %.400s\nwant: %.400s", q, limit, offset, s, got, want)
		}
	}
	st := cache.Stats()
	if st.Hits == 0 || st.Misses == 0 {
		t.Fatalf("stats %+v: the property test never exercised both hits and misses", st)
	}
}

// TestSearchResultCache_CaseFoldSharesEntry pins that a plain query and its
// upper-case twin share one entry and return the same ranked list.
func TestSearchResultCache_CaseFoldSharesEntry(t *testing.T) {
	fx := newSearchCacheServer(t, 120, 0, searchcache.Config{})
	a := fx.ids(t, "Alpha  Bravo", primaryOnly())
	misses := fx.srv.searchResults.Stats().Misses
	b := fx.ids(t, "alpha bravo", primaryOnly())
	if fmt.Sprint(a) != fmt.Sprint(b) {
		t.Fatalf("folded queries differ: %v vs %v", a, b)
	}
	if fx.srv.searchResults.Stats().Misses != misses {
		t.Fatal("folded query did not share the cached entry")
	}
	// Evidence for NOT folding '_' into Bleve keys: log whether the uncached
	// ranked lists of "alpha_bravo" and "alpha bravo" agree.
	cache := fx.srv.searchResults
	fx.srv.audiobookService.SetSearchResultCache(nil)
	u := fx.ids(t, "alpha_bravo", primaryOnly())
	s := fx.ids(t, "alpha bravo", primaryOnly())
	fx.srv.audiobookService.SetSearchResultCache(cache)
	t.Logf("underscore fold: alpha_bravo=%d ids, alpha bravo=%d ids, identical=%v", len(u), len(s), fmt.Sprint(u) == fmt.Sprint(s))
}

// setupRenameTarget gives one primary book a unique title word, author and
// series, so each rename below moves exactly that book between two queries.
func setupRenameTarget(t *testing.T, fx *searchCacheFixture) (bookID string, authorID, seriesID int) {
	t.Helper()
	a, err := fx.srv.store.CreateAuthor("Zuluauthor Person")
	if err != nil {
		t.Fatal(err)
	}
	s, err := fx.srv.store.CreateSeries("Zuluseries Cycle", &a.ID)
	if err != nil {
		t.Fatal(err)
	}
	bookID = "target"
	if _, err := fx.srv.store.CreateBook(&database.Book{
		ID: bookID, Title: "Zulutitle Story", FilePath: "/lib/target.m4b", Format: "m4b",
		AuthorID: &a.ID, SeriesID: &s.ID,
	}); err != nil {
		t.Fatal(err)
	}
	drainQueue(t, fx)
	return bookID, a.ID, s.ID
}

func TestSearchResultCache_RenamesAreReflected(t *testing.T) {
	for _, overflow := range []bool{false, true} {
		for _, kind := range []string{"title", "author", "series"} {
			name := kind + map[bool]string{false: "/incremental", true: "/ring-overflow"}[overflow]
			t.Run(name, func(t *testing.T) {
				ring := 0
				if overflow {
					ring = 4
				}
				fx := newSearchCacheServer(t, 60, ring, searchcache.Config{})
				// newSearchCacheServer records its seeding into the small ring
				// too; the entry built below starts after it.
				id, authorID, seriesID := setupRenameTarget(t, fx)
				before, after := "zulu"+kind, "yankee"+kind
				if !containsID(fx.ids(t, before, primaryOnly()), id) {
					t.Fatalf("%q does not match the target before the rename", before)
				}
				if containsID(fx.ids(t, after, primaryOnly()), id) {
					t.Fatalf("%q matches the target before the rename", after)
				}
				patchesBefore := fx.srv.searchResults.Stats().Patches

				switch kind {
				case "title":
					if _, err := fx.srv.store.ModifyBook(id, func(b *database.Book) error { b.Title = "Yankeetitle Story"; return nil }); err != nil {
						t.Fatal(err)
					}
				case "author":
					if err := fx.srv.store.UpdateAuthorName(authorID, "Yankeeauthor Person"); err != nil {
						t.Fatal(err)
					}
				case "series":
					if err := fx.srv.store.UpdateSeriesName(seriesID, "Yankeeseries Cycle"); err != nil {
						t.Fatal(err)
					}
				}
				if overflow {
					// Unrelated writes push the rename's records out of the ring.
					for i := range 8 {
						bid := fx.bookIDs[i]
						if _, err := fx.srv.store.ModifyBook(bid, func(b *database.Book) error { b.Title += " x"; return nil }); err != nil {
							t.Fatal(err)
						}
					}
				}
				drainQueue(t, fx)

				if overflow {
					_, stale := fx.list(t, before, 50, 0, primaryOnly())
					if !stale {
						t.Fatalf("ring overflow did not serve the entry stale: gen=%d stats=%+v", fx.srv.searchChanges.Generation(), fx.srv.searchResults.Stats())
					}
					for _, q := range []string{before, after} {
						waitUntil(t, func() bool {
							_, stale := fx.list(t, q, 50, 0, primaryOnly())
							return !stale
						})
					}
				}
				if containsID(fx.ids(t, before, primaryOnly()), id) {
					t.Fatalf("%q still matches the target after the %s rename", before, kind)
				}
				// The "after" entry was built (warm) before the rename, so this
				// is a patched or rebuilt entry, not a fresh miss.
				if !containsID(fx.ids(t, after, primaryOnly()), id) {
					t.Fatalf("%q does not match the target after the %s rename", after, kind)
				}
				if !overflow && fx.srv.searchResults.Stats().Patches <= patchesBefore {
					t.Fatalf("the %s rename was not applied by a patch", kind)
				}
				// Byte-identity after the change: the patched entry agrees with
				// an uncached run.
				cache := fx.srv.searchResults
				got, _ := fx.list(t, "story", 50, 0, primaryOnly())
				fx.srv.audiobookService.SetSearchResultCache(nil)
				want, _ := fx.list(t, "story", 50, 0, primaryOnly())
				fx.srv.audiobookService.SetSearchResultCache(cache)
				if got != want {
					t.Fatalf("after the %s rename the cached page differs from uncached\n got: %.300s\nwant: %.300s", kind, got, want)
				}
			})
		}
	}
}

// TestSearchResultCache_DisconnectStillCaches: a request whose client goes
// away mid-search still leaves the result in the cache, and the retry is a hit
// that runs no second search.
func TestSearchResultCache_DisconnectStillCaches(t *testing.T) {
	fx := newSearchCacheServer(t, 200, 0, searchcache.Config{})
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	_, _, _, err := fx.srv.audiobookService.GetAudiobooksPage(ctx, 10, 0, "alpha", nil, nil, primaryOnly())
	if err != nil && !errors.Is(err, context.Canceled) {
		t.Fatalf("err = %v", err)
	}
	waitUntil(t, func() bool { return fx.srv.searchResults.Stats().Entries == 1 })
	before := fx.srv.searchResults.Stats()
	if _, _, meta, err := fx.srv.audiobookService.GetAudiobooksPage(context.Background(), 10, 0, "alpha", nil, nil, primaryOnly()); err != nil || !meta.Cached {
		t.Fatalf("retry: meta=%+v err=%v", meta, err)
	}
	after := fx.srv.searchResults.Stats()
	if after.Hits != before.Hits+1 || after.Rebuilds != before.Rebuilds {
		t.Fatalf("retry was not a hit: before %+v after %+v", before, after)
	}
}

// TestSearchResultCache_PendingReturns202 drives the list handler with a wait
// too short for any search, and polls the search ID to completion.
func TestSearchResultCache_PendingReturns202(t *testing.T) {
	fx := newSearchCacheServer(t, 200, 0, searchcache.Config{Wait: time.Nanosecond})
	// A caller that has not opted in blocks instead of getting a 202.
	if _, _, _, err := fx.srv.audiobookService.GetAudiobooksPage(context.Background(), 10, 0, "charlie", nil, nil, primaryOnly()); err != nil {
		t.Fatalf("non-handler caller got %v, want results", err)
	}
	_, _, _, err := fx.srv.audiobookService.GetAudiobooksPage(audiobookspkg.WithPendingSearchResponse(context.Background()), 10, 0, "bravo", nil, nil, primaryOnly())
	var pe *searchcache.PendingError
	if !errors.As(err, &pe) {
		t.Fatalf("err = %v, want *searchcache.PendingError", err)
	}
	gin.SetMode(gin.TestMode)
	poll := func() map[string]any {
		w := httptest.NewRecorder()
		c, _ := gin.CreateTestContext(w)
		c.Params = gin.Params{{Key: "search_id", Value: pe.SearchID}}
		c.Request = httptest.NewRequest(http.MethodGet, "/api/v1/search/"+pe.SearchID, nil)
		fx.srv.getSearchJob(c)
		if w.Code != http.StatusOK {
			t.Fatalf("poll status %d: %s", w.Code, w.Body.String())
		}
		var body map[string]any
		_ = json.Unmarshal(w.Body.Bytes(), &body)
		if d, ok := body["data"].(map[string]any); ok {
			return d
		}
		return body
	}
	waitUntil(t, func() bool { return poll()["status"] == "done" })
	if _, _, meta, err := fx.srv.audiobookService.GetAudiobooksPage(context.Background(), 10, 0, "bravo", nil, nil, primaryOnly()); err != nil || !meta.Cached {
		t.Fatalf("after done: meta=%+v err=%v", meta, err)
	}
}

// TestSearchResultCache_ConcurrentReadsAndWrites runs searches while books are
// renamed, under -race, then checks every entry converges on the uncached truth.
func TestSearchResultCache_ConcurrentReadsAndWrites(t *testing.T) {
	fx := newSearchCacheServer(t, 150, 0, searchcache.Config{})
	var wg sync.WaitGroup
	for w := range 6 {
		wg.Add(1)
		go func(w int) {
			defer wg.Done()
			for i := range 40 {
				if w%2 == 0 {
					id := fx.bookIDs[(i*5+w)%len(fx.bookIDs)]
					word := fixtureWords[(i+w)%len(fixtureWords)]
					if _, err := fx.srv.store.ModifyBook(id, func(b *database.Book) error { b.Title = word + " renamed"; return nil }); err != nil {
						t.Error(err)
						return
					}
					continue
				}
				q := fixtureWords[(i+w)%len(fixtureWords)]
				if _, _, _, err := fx.srv.audiobookService.GetAudiobooksPage(context.Background(), 20, i%3*20, q, nil, nil, primaryOnly()); err != nil {
					t.Error(err)
					return
				}
			}
		}(w)
	}
	wg.Wait()
	drainQueue(t, fx)
	cache := fx.srv.searchResults
	for _, q := range fixtureWords {
		waitUntil(t, func() bool {
			got, stale := fx.list(t, q, 100, 0, primaryOnly())
			fx.srv.audiobookService.SetSearchResultCache(nil)
			want, _ := fx.list(t, q, 100, 0, primaryOnly())
			fx.srv.audiobookService.SetSearchResultCache(cache)
			return !stale && got == want
		})
	}
}

// drainQueue brings the fixture's index up to every write made so far: it
// waits for the rename fan-outs (and their dirty marks) to finish, then runs
// the reconciler until the dirty set is empty. The signal is the fan-out
// counter reaching zero, never a fixed sleep.
func drainQueue(t testing.TB, fx *searchCacheFixture) {
	t.Helper()
	waitFanOuts(t, fx.srv)
	fx.live.Drain(t)
	if n := fx.live.Marks(t); n != 0 {
		t.Fatalf("the reconciler left %d books marked dirty", n)
	}
}

// waitCacheIdle waits for every background search the result cache is
// running (builds, drift-correcting rebuilds, detached patches) to finish.
func waitCacheIdle(tb testing.TB, srv *Server) {
	tb.Helper()
	if srv.searchResults == nil {
		return
	}
	ctx, cancel := context.WithTimeout(context.Background(), 60*time.Second)
	defer cancel()
	if err := srv.searchResults.WaitIdle(ctx); err != nil {
		tb.Fatalf("search result cache did not go idle: %v", err)
	}
}

func waitUntil(t *testing.T, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(10 * time.Second)
	for time.Now().Before(deadline) {
		if cond() {
			return
		}
		time.Sleep(10 * time.Millisecond)
	}
	t.Fatal("condition not met within 10s")
}

// TestSearchResultCache_Timing measures uncached vs cached pages on a ~100k
// synthetic library. Opt-in (SEARCH_CACHE_BENCH=1): it seeds 100k books.
func TestSearchResultCache_Timing(t *testing.T) {
	if os.Getenv("SEARCH_CACHE_BENCH") == "" {
		t.Skip("set SEARCH_CACHE_BENCH=1 to run the 100k timing")
	}
	start := time.Now()
	fx := newSearchCacheServer(t, 100000, 0, searchcache.Config{})
	t.Logf("seeded 100000 books + index in %v", time.Since(start).Round(time.Millisecond))
	cache := fx.srv.searchResults
	f := primaryOnly()
	f.ExcludeQuarantined = true
	timeIt := func(q string, offset int) time.Duration {
		t0 := time.Now()
		fx.list(t, q, 50, offset, primaryOnly())
		return time.Since(t0)
	}
	for _, q := range []string{"alpha", "alpha bravo", "writer3"} {
		fx.srv.audiobookService.SetSearchResultCache(nil)
		_, n, err := fx.srv.audiobookService.GetAudiobooksWithTotal(context.Background(), 1, 0, q, nil, nil, f)
		if err != nil {
			t.Fatal(err)
		}
		deep := max(0, (n/50-1)*50)
		u1, uN := timeIt(q, 0), timeIt(q, deep)
		fx.srv.audiobookService.SetSearchResultCache(cache)
		c1miss := timeIt(q, 0)
		c1, cN := timeIt(q, 0), timeIt(q, deep)
		t.Logf("q=%-13q matches=%-6d uncached p1=%-10v pN(offset %d)=%-10v | cached first(miss)=%-10v p1 hit=%-10v pN hit=%v",
			q, n, u1.Round(time.Microsecond), deep, uN.Round(time.Microsecond), c1miss.Round(time.Microsecond), c1.Round(time.Microsecond), cN.Round(time.Microsecond))
	}
}

// TestSearchResultCache_IndexLagIsRepatched: a read that lands between a book
// write and the reconciler's commit re-evaluates against the old document and
// is stamped current. The commit must record the book again (OnDocument) so the
// next read re-patches it. The lag is real here: the write stages its dirty
// mark and the observer records it, but nothing reconciles until drainQueue.
func TestSearchResultCache_IndexLagIsRepatched(t *testing.T) {
	fx := newSearchCacheServer(t, 60, 0, searchcache.Config{})
	id, _, _ := setupRenameTarget(t, fx)
	if !containsID(fx.ids(t, "zulutitle", primaryOnly()), id) {
		t.Fatal("target missing before the rename")
	}
	if _, err := fx.pebble.ModifyBook(id, func(b *database.Book) error { b.Title = "Yankeetitle Story"; return nil }); err != nil {
		t.Fatal(err)
	}
	// The index still holds the old title: the patch keeps the target.
	if !containsID(fx.ids(t, "zulutitle", primaryOnly()), id) {
		t.Fatal("index was updated before the reconciler ran")
	}
	drainQueue(t, fx)
	if containsID(fx.ids(t, "zulutitle", primaryOnly()), id) {
		t.Fatal("the index commit did not re-patch an entry read during the lag")
	}
}

// uncachedIDs is the per-request pipeline's answer for q, with the cache off.
func (fx *searchCacheFixture) uncachedIDs(t *testing.T, q string, f audiobookspkg.ListFilters) []string {
	t.Helper()
	fx.srv.audiobookService.SetSearchResultCache(nil)
	defer fx.srv.audiobookService.SetSearchResultCache(fx.srv.searchResults)
	return fx.ids(t, q, f)
}

// Review findings 8/17: a caller that did not opt in (a batch op, a script, an
// old client) never receives the pre-change list, even when the change ring
// has overflowed and the cache can only serve its entry stale.
func TestSearchResultCache_ExactCallerNeverStale(t *testing.T) {
	fx := newSearchCacheServer(t, 200, 8, searchcache.Config{})
	fx.list(t, "alpha", 50, 0, primaryOnly()) // warm the entry (web client)
	var target string
	for _, id := range fx.bookIDs {
		b, _ := fx.srv.store.GetBookByID(id)
		if b != nil && !strings.Contains(b.Title, "alpha") && (b.IsPrimaryVersion == nil || *b.IsPrimaryVersion) {
			target = id
			break
		}
	}
	if _, err := fx.srv.store.ModifyBook(target, func(b *database.Book) error { b.Title = "alpha kilo"; return nil }); err != nil {
		t.Fatal(err)
	}
	for i := range 20 { // overflow the 8-record ring
		if _, err := fx.srv.store.ModifyBook(fx.bookIDs[i], func(b *database.Book) error { b.Title += " x"; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	drainQueue(t, fx)
	if !containsID(fx.ids(t, "alpha", primaryOnly()), target) {
		t.Fatal("an exact caller got the pre-change list")
	}
	resp, err := fx.srv.buildAudiobookListResponse(context.Background(), 50, 0, "alpha", nil, nil, primaryOnly(), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, stale := resp["stale"]; stale {
		t.Fatal("a request without Prefer: allow-stale was served a stale list")
	}
}

// Review 2, finding 3: the Library list opts in to the 202 (Prefer:
// respond-async) but not to stale lists, because bulk actions run on its rows.
// After a change the cache cannot patch, it gets the current membership, not
// the pre-change list flagged stale. Before the fix respond-async alone
// admitted stale lists.
func TestSearchResultCache_LibraryListNeverStale(t *testing.T) {
	fx := newSearchCacheServer(t, 200, 8, searchcache.Config{})
	fx.list(t, "alpha", 50, 0, primaryOnly()) // warm the entry
	var target string
	for _, id := range fx.bookIDs {
		b, _ := fx.srv.store.GetBookByID(id)
		if b != nil && !strings.Contains(b.Title, "alpha") && (b.IsPrimaryVersion == nil || *b.IsPrimaryVersion) {
			target = id
			break
		}
	}
	if _, err := fx.srv.store.ModifyBook(target, func(b *database.Book) error { b.Title = "alpha kilo"; return nil }); err != nil {
		t.Fatal(err)
	}
	for i := range 20 { // overflow the 8-record ring: the entry cannot be patched
		if _, err := fx.srv.store.ModifyBook(fx.bookIDs[i], func(b *database.Book) error { b.Title += " x"; return nil }); err != nil {
			t.Fatal(err)
		}
	}
	drainQueue(t, fx)
	ctx := audiobookspkg.WithPendingSearchResponse(context.Background())
	resp, err := fx.srv.buildAudiobookListResponse(ctx, 100000, 0, "alpha", nil, nil, primaryOnly(), false)
	if err != nil {
		t.Fatal(err)
	}
	if _, stale := resp["stale"]; stale {
		t.Fatal("the Library list (Prefer: respond-async only) was served a stale list")
	}
	b, err := json.Marshal(resp["items"])
	if err != nil {
		t.Fatal(err)
	}
	if !strings.Contains(string(b), `"`+target+`"`) {
		t.Fatal("the Library list is missing a book that matches since a change")
	}
}

// Review finding 9: a build never truncates at an unreadable row. The row is
// skipped by itself and every match after it is still in the cached list.
func TestSearchResultCache_UnreadableRowIsSkippedNotTruncating(t *testing.T) {
	fx := newSearchCacheServer(t, 200, 0, searchcache.Config{})
	truth := fx.uncachedIDs(t, "bravo", primaryOnly())
	if len(truth) < 6 {
		t.Fatalf("fixture too small: %d matches", len(truth))
	}
	bad := truth[2]
	if err := fx.pebble.DB().Set([]byte("book:"+bad), []byte("{not json"), nil); err != nil {
		t.Fatal(err)
	}
	got := fx.ids(t, "bravo", primaryOnly())
	var want []string
	for _, id := range truth {
		if id != bad {
			want = append(want, id)
		}
	}
	if fmt.Sprint(got) != fmt.Sprint(want) {
		t.Fatalf("cached list after an unreadable row:\n got %v\nwant %v", got, want)
	}
}

// Review findings 3/23: a cache build sees every match, not the per-request
// post-filter window, so its count is exact and a patch (which re-evaluates
// with no window) agrees with a rebuild.
func TestSearchResultCache_BuildIsNotWindowed(t *testing.T) {
	fx := newSearchCacheServer(t, 200, 0, searchcache.Config{})
	truth := fx.uncachedIDs(t, "charlie", primaryOnly()) // window 10000: complete
	restore := audiobookspkg.SetSearchPostFilterWindowForTesting(5)
	defer restore()
	if len(truth) <= 5 {
		t.Fatalf("fixture too small: %d matches", len(truth))
	}
	got := fx.ids(t, "charlie", primaryOnly())
	if fmt.Sprint(got) != fmt.Sprint(truth) {
		t.Fatalf("cached build was windowed: got %d ids, want %d", len(got), len(truth))
	}
	// A far-ranked edit is patched in; the list still equals a fresh truth.
	var target string
	for _, id := range fx.bookIDs {
		if !containsID(truth, id) {
			b, _ := fx.srv.store.GetBookByID(id)
			if b != nil && (b.IsPrimaryVersion == nil || *b.IsPrimaryVersion) {
				target = id
				break
			}
		}
	}
	if _, err := fx.srv.store.ModifyBook(target, func(b *database.Book) error { b.Title += " charlie"; return nil }); err != nil {
		t.Fatal(err)
	}
	drainQueue(t, fx)
	got = fx.ids(t, "charlie", primaryOnly())
	// The patch above queued a drift-correcting rebuild (relevance order is
	// an OrderDrifter) that runs on the cache's goroutine and reads the
	// window. Restoring it while that rebuild ran was the -race failure seen
	// on Woodpecker 2026-09-28; the knob is atomic now, and waiting here also
	// keeps the rebuild on the window this test set.
	waitCacheIdle(t, fx.srv)
	restore()
	truth = fx.uncachedIDs(t, "charlie", primaryOnly())
	sort.Strings(got)
	sort.Strings(truth)
	if fmt.Sprint(got) != fmt.Sprint(truth) {
		t.Fatalf("patched membership differs from a fresh search: got %d, want %d", len(got), len(truth))
	}
}

// Review finding 27: every index write is recorded in the change log, not only
// the store writes the observer sees. A book marked dirty with no store write
// (a rename's fan-out mark, or one left by a crash) is recorded when the
// reconciler loads its document, for a live book and for a delete alike.
func TestSearchResultCache_EveryIndexWriteIsRecorded(t *testing.T) {
	fx := newSearchCacheServer(t, 20, 0, searchcache.Config{})
	mark := fx.live.Marker()
	for name, id := range map[string]string{
		"live book":    fx.bookIDs[3],
		"deleted book": "never-stored",
	} {
		g := fx.srv.searchChanges.Generation()
		if err := mark(t.Context(), []string{id}); err != nil {
			t.Fatalf("%s: mark: %v", name, err)
		}
		if changed, _, _ := fx.srv.searchChanges.ChangedSince(g, 0); containsID(changed, id) {
			t.Fatalf("%s: recorded before the reconciler loaded it, so the test proves nothing", name)
		}
		drainQueue(t, fx)
		changed, _, ok := fx.srv.searchChanges.ChangedSince(g, 0)
		if !ok || !containsID(changed, id) {
			t.Fatalf("%s: the reconciler's write of %s was not recorded: %v ok=%v", name, id, changed, ok)
		}
	}
}

// Review finding 7: only requests the result cache actually serves skip the
// list response cache.
func TestSearchResultCache_SearchIsCached(t *testing.T) {
	fx := newSearchCacheServer(t, 5, 0, searchcache.Config{})
	svc := fx.srv.audiobookService
	if !svc.SearchIsCached("alpha", nil, nil, primaryOnly()) {
		t.Fatal("a plain search is not reported as cached")
	}
	f := primaryOnly()
	f.RestrictToIDs = map[string]struct{}{"x": {}}
	if svc.SearchIsCached("alpha", nil, nil, f) {
		t.Fatal("a has_file_errors search is reported as cached")
	}
}

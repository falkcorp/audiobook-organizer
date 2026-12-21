// file: internal/server/duplicates_series_cache_test.go
// guid: 7c1d94b6-2ea8-4f30-9c57-1b0e6a8d3f42

package server

import (
	"context"
	"encoding/json"
	"errors"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
)

// seriesPruneNoopProgress discards every reporting call — executeSeriesPrune is
// exercised for its cache side effect here, not its progress output.
type seriesPruneNoopProgress struct{}

func (seriesPruneNoopProgress) UpdateProgress(_, _ int, _ string) error { return nil }
func (seriesPruneNoopProgress) Log(_, _ string, _ *string) error        { return nil }
func (seriesPruneNoopProgress) IsCanceled() bool                        { return false }

// seriesRefCountingStore is a MockStore that also answers the unfiltered
// reference count. executeSeriesPrune refuses to delete anything unless
// database.AsSeriesBookRefStore(store) succeeds, so a bare MockStore would fail
// the guard before reaching the code under test.
type seriesRefCountingStore struct {
	*database.MockStore
	refCounts map[int]int
}

func (s seriesRefCountingStore) GetAllSeriesBookRefCounts() (map[int]int, error) {
	return s.refCounts, nil
}

// newSeriesPruneServer builds the minimum Server needed by executeSeriesPrune,
// with a primed series cache so the test can observe whether it was dropped.
func newSeriesPruneServer(t *testing.T) *Server {
	t.Helper()
	s := &Server{
		seriesCache: cache.NewWithLimit[*audiobookspkg.SeriesWithCountsResponse]("series-test", time.Hour, 1),
	}
	s.seriesCache.Set("all", &audiobookspkg.SeriesWithCountsResponse{Count: 99})
	return s
}

func seriesCacheIsPrimed(s *Server) bool {
	_, ok := s.seriesCache.Get("all")
	return ok
}

// TestExecuteSeriesPrune_InvalidatesSeriesCacheWhenRowsRemoved locks the fix for
// the 2026-08-14 production observation: a prune reported "17 duplicates merged,
// 326 orphans deleted" while /api/v1/series kept serving the pre-prune list,
// which is indistinguishable from a prune that did nothing. The cache carries a
// 24-hour TTL, so "it expires eventually" is not a defence.
func TestExecuteSeriesPrune_InvalidatesSeriesCacheWhenRowsRemoved(t *testing.T) {
	s := newSeriesPruneServer(t)

	// Two distinctly-named series (so Phase 1 merges nothing) that NOTHING
	// references, so Phase 2 deletes both.
	deleted := []int{}
	mock := &database.MockStore{}
	mock.GetAllSeriesFunc = func() ([]database.Series, error) {
		return []database.Series{{ID: 1, Name: "Discworld"}, {ID: 2, Name: "Safehold"}}, nil
	}
	mock.GetBooksBySeriesIDCoreFunc = func(int) ([]database.BookCore, error) { return nil, nil }
	mock.DeleteSeriesFunc = func(id int) error {
		deleted = append(deleted, id)
		return nil
	}
	store := seriesRefCountingStore{MockStore: mock, refCounts: map[int]int{}}

	if !seriesCacheIsPrimed(s) {
		t.Fatal("precondition: series cache should be primed before the prune")
	}
	if err := s.executeSeriesPrune(context.Background(), store, seriesPruneNoopProgress{}, ""); err != nil {
		t.Fatalf("executeSeriesPrune: %v", err)
	}

	if len(deleted) != 2 {
		t.Fatalf("expected both orphan series deleted, got %v", deleted)
	}
	if seriesCacheIsPrimed(s) {
		t.Error("series cache still primed after a prune that deleted 2 rows — " +
			"/api/v1/series would serve the pre-prune list for up to 24h")
	}
}

// TestExecuteSeriesPrune_KeepsSeriesCacheWhenNothingRemoved is the other half of
// the guard. A run that cleaned nothing changed nothing, and dropping a warm
// cache costs a full recount for no reason — the same rule the author
// conjunction repair follows. Without this case, "invalidate unconditionally"
// would pass the test above.
func TestExecuteSeriesPrune_KeepsSeriesCacheWhenNothingRemoved(t *testing.T) {
	s := newSeriesPruneServer(t)

	mock := &database.MockStore{}
	mock.GetAllSeriesFunc = func() ([]database.Series, error) {
		return []database.Series{{ID: 1, Name: "Discworld"}, {ID: 2, Name: "Safehold"}}, nil
	}
	mock.GetBooksBySeriesIDCoreFunc = func(int) ([]database.BookCore, error) { return nil, nil }
	mock.DeleteSeriesFunc = func(id int) error {
		t.Errorf("DeleteSeries(%d) called, but every series is referenced", id)
		return nil
	}
	// Both series are referenced, so neither is an orphan and nothing merges.
	store := seriesRefCountingStore{MockStore: mock, refCounts: map[int]int{1: 3, 2: 5}}

	if err := s.executeSeriesPrune(context.Background(), store, seriesPruneNoopProgress{}, ""); err != nil {
		t.Fatalf("executeSeriesPrune: %v", err)
	}

	if !seriesCacheIsPrimed(s) {
		t.Error("series cache dropped by a prune that removed nothing — " +
			"a no-op run must not force a full recount")
	}
}

// TestExecuteSeriesPrune_InvalidatesSeriesCacheWhenOnlyBooksWereRepointed is the
// case the two tests above cannot produce, and the one the booksRepointed
// counter exists for.
//
// The pair above only ever exercise totalCleaned>0 with booksRepointed==0, and
// both counters zero. Neither reaches totalCleaned==0 && booksRepointed>0 — so
// before this test, reverting the predicate to `if totalCleaned > 0` left the
// entire package green and the fix was decorative.
//
// That state is not exotic: it is what EVERY refused merge produces. Phase 1
// repoints the books it can, hits a failure, refuses the delete, and removes no
// rows at all — while every book it did move now belongs to a different series.
// Serving the pre-merge membership for the cache's 24-hour TTL is the 2026-08-14
// production symptom reached from the opposite direction.
func TestExecuteSeriesPrune_InvalidatesSeriesCacheWhenOnlyBooksWereRepointed(t *testing.T) {
	const (
		keepID  = 1
		mergeID = 2
		primary = "cache-primary"
		altRip  = "cache-alternate-rip"
	)

	s := newSeriesPruneServer(t)
	mock, assignments := seriesPruneMergeFixture(keepID, mergeID, primary, altRip)

	// The rip's write fails, so phase 1 repoints the primary and then REFUSES the
	// delete: books changed, zero rows removed.
	mock.UpdateBookFunc = func(id string, b *database.Book) (*database.Book, error) {
		if id == altRip {
			return nil, errors.New("simulated write failure")
		}
		if b.SeriesID != nil {
			assignments[id] = *b.SeriesID
		}
		return b, nil
	}
	mock.DeleteSeriesFunc = func(id int) error {
		t.Errorf("DeleteSeries(%d) called; the refusal should have blocked every delete", id)
		return nil
	}

	store := seriesRefCountingStore{MockStore: mock, refCounts: map[int]int{keepID: 2, mergeID: 2}}
	if err := s.executeSeriesPrune(context.Background(), store, seriesPruneNoopProgress{}, ""); err == nil {
		t.Fatal("a refused merge must be reported as an error")
	}

	// Not vacuous: the repoint has to have actually happened.
	if assignments[primary] != keepID {
		t.Fatalf("%s was not repointed (still series %d); nothing changed, so the cache "+
			"assertion below would pass for the wrong reason", primary, assignments[primary])
	}

	if seriesCacheIsPrimed(s) {
		t.Error("series cache still primed after a run that repointed books but removed no rows — " +
			"/api/v1/series serves pre-merge membership for up to 24h, which is exactly the " +
			"2026-08-14 symptom the invalidation was added to prevent")
	}
}

// TestExecuteSeriesPrune_InvalidatesSeriesCacheOnAnEarlyExit covers the shape,
// not one branch: the invalidation must survive a return that happens BEFORE the
// end of the function.
//
// executeSeriesPrune has seven exits and six of them are early. Phase 1 can have
// repointed books before any of them fires, so an invalidation written at the
// normal exit is skipped precisely when the cache is most wrong. Here the
// unfiltered reference count fails after phase 1 has merged -- a real, documented
// case, since MemStore refuses that call when memdb is short.
//
// It is the SECOND reference-count call that fails, not the first. Phase 1 now
// takes its own counts up front and aborts before merging anything if they are
// unavailable (SERIES-DELETE-UNGUARDED, #2908), so a store that fails every call
// exits before phase 1 runs and this test would observe nothing. Failing only
// phase 2's call models memdb going short BETWEEN the phases, which is the
// early exit that can actually follow a completed merge.
func TestExecuteSeriesPrune_InvalidatesSeriesCacheOnAnEarlyExit(t *testing.T) {
	const (
		keepID  = 1
		mergeID = 2
		primary = "early-primary"
		altRip  = "early-alternate-rip"
	)

	s := newSeriesPruneServer(t)
	mock, assignments := seriesPruneMergeFixture(keepID, mergeID, primary, altRip)
	mock.DeleteSeriesFunc = func(int) error { return nil }

	store := &seriesRefCountFailStore{
		MockStore: mock,
		// Phase 1's read succeeds and agrees with what its getter returns, so
		// the merge completes and repoints both rows.
		firstCall: map[int]int{keepID: 2, mergeID: 2},
	}
	if err := s.executeSeriesPrune(context.Background(), store, seriesPruneNoopProgress{}, ""); err == nil {
		t.Fatal("a failed reference count must abort the prune")
	}
	if store.calls < 2 {
		t.Fatalf("expected phase 2 to make a second reference-count call, got %d — "+
			"the abort happened before the merge and the assertions below prove nothing",
			store.calls)
	}

	if assignments[primary] != keepID {
		t.Fatalf("%s was not repointed before the early exit; this test cannot observe "+
			"what it is meant to observe", primary)
	}

	if seriesCacheIsPrimed(s) {
		t.Error("series cache still primed after an early exit that followed a completed merge — " +
			"the invalidation must run on every exit path, not just the last one")
	}
}

// seriesRefCountFailStore satisfies the unfiltered-refcount interface (so the
// fail-closed guard is passed) but fails the call itself, which is what MemStore
// does when memdb is missing tables.
//
// It answers firstCall once and then fails every later call, so a test can put
// the failure at phase 2 while letting phase 1's own read succeed. calls is
// exported to the test so it can prove the second call actually happened rather
// than inferring it from the returned error, which both aborts produce.
type seriesRefCountFailStore struct {
	*database.MockStore
	firstCall map[int]int
	calls     int
}

func (s *seriesRefCountFailStore) GetAllSeriesBookRefCounts() (map[int]int, error) {
	s.calls++
	if s.calls == 1 && s.firstCall != nil {
		return s.firstCall, nil
	}
	return nil, errors.New("simulated: memdb tables incomplete")
}

// runRegisteredSeriesNormalize drives the REGISTERED dedup.series-normalize def
// over store, because the cache invalidation under test lives in that def's Run
// body, not in executeSeriesNormalizeCore. The store hands out no book rows
// (GetBookByID returns nil), so the organize step counts each affected book as
// unresolved instead of moving a file; the run therefore ends in an error when
// a rename happened, which is irrelevant here -- the cache is invalidated
// before organize starts.
func runRegisteredSeriesNormalize(t *testing.T, s *Server, store *database.MockStore) error {
	t.Helper()
	def := relinkOpDef(t, s.RegisterSeriesNormalizeOp, "dedup.series-normalize")
	s.store = store
	return def.Run(context.Background(), json.RawMessage(`{"dry_run":false}`), &relinkOpReporter{})
}

func newSeriesNormalizeCacheStore(series []database.Series, renamed map[int]string) *database.MockStore {
	store := &database.MockStore{}
	store.GetAllSeriesFunc = func() ([]database.Series, error) { return series, nil }
	store.GetBooksBySeriesIDCoreFunc = func(int) ([]database.BookCore, error) {
		return []database.BookCore{{ID: "book-1"}}, nil
	}
	store.GetBooksBySeriesIDAllVersionsFunc = func(int) ([]database.BookCore, error) {
		return []database.BookCore{{ID: "book-1"}}, nil
	}
	store.UpdateSeriesNameFunc = func(id int, name string) error {
		renamed[id] = name
		return nil
	}
	store.GetBookByIDFunc = func(string) (*database.Book, error) { return nil, nil }
	return store
}

// TestSeriesNormalizeOp_InvalidatesSeriesCacheWhenRowsRenamed locks the
// invalidation dedup.series-normalize inherited from the merged
// maintenance.series-normalize (04-P5). Without it a rename lands in the store
// while /api/v1/series serves the old names for the cache's 24-hour TTL.
func TestSeriesNormalizeOp_InvalidatesSeriesCacheWhenRowsRenamed(t *testing.T) {
	s := newSeriesPruneServer(t)
	renamed := map[int]string{}
	store := newSeriesNormalizeCacheStore([]database.Series{{ID: 1, Name: "Example Saga, Book 1"}}, renamed)

	require.True(t, seriesCacheIsPrimed(s), "precondition: series cache should be primed")
	_ = runRegisteredSeriesNormalize(t, s, store)

	require.NotEmpty(t, renamed, "precondition: the fixture series must actually be renamed, "+
		"or the cache assertion below would pass for the wrong reason")
	if seriesCacheIsPrimed(s) {
		t.Error("series cache still primed after a normalize that renamed a series row")
	}
}

// TestSeriesNormalizeOp_KeepsSeriesCacheWhenNothingRenamed is the other half: a
// run with nothing to normalize changed nothing, and dropping the warm cache
// costs a full recount. Without this case "invalidate unconditionally" would
// pass the test above.
func TestSeriesNormalizeOp_KeepsSeriesCacheWhenNothingRenamed(t *testing.T) {
	s := newSeriesPruneServer(t)
	renamed := map[int]string{}
	store := newSeriesNormalizeCacheStore([]database.Series{{ID: 1, Name: "Discworld"}}, renamed)

	require.NoError(t, runRegisteredSeriesNormalize(t, s, store))

	require.Empty(t, renamed, "precondition: nothing should have been renamed")
	if !seriesCacheIsPrimed(s) {
		t.Error("series cache dropped by a normalize that renamed nothing")
	}
}

// file: internal/server/books_t7_catalog_test.go
// version: 1.0.0
// guid: 4c8e1b72-d035-4a97-8f26-b19d7a3e5c04
// last-edited: 2026-11-28

package server

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/tasks/taskstest"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// Group B's cluster 1 (collections.refresh-relative-dynamic, dedup.author-scan,
// dedup.series-normalize, dedup.series-prune, metadata.candidate-fetch): the cells
// of its real bodies, its Effects, its Start and its params.

const (
	booksT7CollectionsKind = tasks.Kind("books.collections.refresh-relative-dynamic")
	booksT7AuthorScanKind  = tasks.Kind("books.dedup.author-scan")
	booksT7SeriesPruneKind = tasks.Kind("books.dedup.series-prune")
	booksT7SeriesNormKind  = tasks.Kind("books.dedup.series-normalize")
	booksT7CandidateKind   = tasks.Kind("books.metadata.candidate-fetch")
)

// booksT7Names is the string form of a row, sorted, to pin a set by eye.
func booksT7Names(row []ops.Resource) []string {
	out := make([]string, len(row))
	for i, r := range row {
		out[i] = string(r)
	}
	slices.Sort(out)
	return out
}

// booksT7StampKeys is the fence's Stamped keys for a row.
func booksT7StampKeys(row []ops.Resource) map[string]bool {
	out := map[string]bool{}
	for _, r := range row {
		out["books/"+string(r)] = true
	}
	return out
}

// booksT7CatalogFence is the run's writer for kind, declared as the kind declares.
func booksT7CatalogFence(t *testing.T, kind tasks.Kind, mode tasks.Mode) *writertest.Writer {
	t.Helper()
	return writertest.ForSet(kind, tasks.CommonOf(mustKind(t, kind)).Effects.WriteSet(), mode)
}

// Cell: the door builds the four cluster 1 kinds that need no retired-family
// write, and leaves out candidate-fetch while its two op_result: methods are
// unbuilt, naming them (the HOLD of 2026-11-28: no op_result: write and no new
// home for the rows).
// Mutants, each killed by the named FAIL: leave PruneSeries out of
// booksT7CatalogBuilt (TestBooksT7Catalog_DoorBuildsTheClusterOneKinds: "the door
// leaves out series-prune"); build CreateOperationResult too (".../candidate-fetch
// stays out: unbuilt methods").
func TestBooksT7Catalog_DoorBuildsTheClusterOneKinds(t *testing.T) {
	booksT7OnlyBuilt(t, append(slices.Clone(booksT7SharedBuilt), booksT7CatalogBuilt...)...)
	spy := &booksT7SpyStore{}
	s := &Server{
		store:                spy,
		metadataFetchService: metafetch.NewService(spy),
		organizeService:      organizer.NewService(spy),
		aiScanStore:          &database.AIScanStore{},
		dedupCache:           cache.New[gin.H]("books-t7-catalog-dedup", time.Hour),
		seriesCache:          cache.New[*audiobooks.SeriesWithCountsResponse]("books-t7-catalog-series", time.Hour),
	}
	before := booksT7StubEntries.Load()
	res, err := s.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	built := booksT7KindsOf(res.Defs)
	for _, k := range []tasks.Kind{booksT7CollectionsKind, booksT7AuthorScanKind, booksT7SeriesPruneKind, booksT7SeriesNormKind} {
		require.Contains(t, built, k, "the door leaves out %s", k)
	}
	require.NotContains(t, built, booksT7CandidateKind)
	t.Run("candidate-fetch stays out", func(t *testing.T) {
		var got []string
		for _, nb := range res.NotBuilt {
			if nb.Kind == booksT7CandidateKind {
				got = nb.Unbuilt
			}
		}
		require.Equal(t, []string{"CreateOperationResult", "GetOperationResults"}, got, "unbuilt methods")
	})
}

// Cell: every store write a cluster 1 gated method can make has a row (a name the
// tables lack is silently dropped from a union, so a typo would narrow a row), each
// method's row is the pinned set, the table the gate reads carries it, and each
// kind's Effects are exactly the union of the rows of its gated calls: none fewer
// (an under-declaration refuses the write at run time) and none more.
// author-scan declares no write: its cache publish (authorDedupScanCore's
// env.Cache.SetWithTTL, duplicates_ops.go:1116-1117, handed the server's
// dedupCache by authorDedupScanNative at duplicates_ops.go:1154-1155) is
// in-process memory, not a store row, so a reviewer can verify no row is missing.
// Mutants, each killed by the named FAIL: misspell DeleteSeries in
// booksT7SeriesWrites (TestBooksT7CatalogRows_Resolve: "DeleteSerie has no row");
// leave booksT7WriterRows without the catalog rows (".../the gate's table"); drop
// WriteBackBooks from the series-normalize Effects (".../series-normalize Effects").
func TestBooksT7CatalogRows_Resolve(t *testing.T) {
	shared, apply := writer.SharedRows(), writer.MetafetchApplyRows()
	for _, list := range [][]string{booksT7SeriesWrites, booksT7NormalizeOnlyWrites, booksT7OrganizeBookWrites, booksT7FetchCandidateWrites} {
		for _, n := range list {
			_, a := shared[n]
			_, b := apply[n]
			_, c := booksT7OwnWriteRows[n]
			require.True(t, a || b || c, "%s has no row", n)
		}
	}
	rows := booksT7CatalogRows()
	seriesRow := []string{"books", "indexes", "metadata_cache", "operations", "series"}
	for m, want := range map[string][]string{
		"MarkIdentDirty":         {"indexes"},
		"RefreshRelativeDynamic": {"collections"},
		"PruneSeries":            seriesRow,
		"NormalizeSeries":        seriesRow,
		"FetchCandidate":         {"indexes", "metadata_cache"},
		"OrganizeBook": {"authors", "book_files", "books", "embeddings", "field_states", "indexes",
			"metadata_cache", "operations", "sync_identity", "user_state"},
	} {
		require.Equal(t, want, booksT7Names(rows[m]), "pinned: the row of %s", m)
	}
	gate := booksT7WriterRows()
	for m, row := range rows {
		require.Equal(t, booksT7Names(row), booksT7Names(gate[m]), "the gate's table: %s", m)
	}

	effects := func(kind tasks.Kind) []string {
		var out []string
		for _, r := range tasks.CommonOf(mustKind(t, kind)).Effects.WriteSet() {
			out = append(out, r.String())
		}
		slices.Sort(out)
		return out
	}
	refs := func(rows ...[]ops.Resource) []string {
		var out []string
		for _, r := range t7Res(resources.Union(rows...)...) {
			out = append(out, r.String())
		}
		slices.Sort(out)
		return out
	}
	require.Equal(t, refs(rows["RefreshRelativeDynamic"]), effects(booksT7CollectionsKind), "collections.refresh Effects")
	require.Equal(t, refs(rows["PruneSeries"]), effects(booksT7SeriesPruneKind), "series-prune Effects")
	require.Equal(t, refs(rows["NormalizeSeries"], rows["OrganizeBook"], booksT7WriteBackBooksRow()), effects(booksT7SeriesNormKind), "series-normalize Effects")
	// candidate-fetch also declares operations for the per-book result rows its
	// held methods will write; the rows of the built ones must fit inside it.
	require.Equal(t, refs(rows["FetchCandidate"], rows["MarkIdentDirty"], []ops.Resource{ops.ResOperations}), effects(booksT7CandidateKind), "candidate-fetch Effects")
	require.Empty(t, effects(booksT7AuthorScanKind), "author-scan writes no store row (its cache publish is in-process)")
}

// Cell: series-normalize's Effects cover the row of the shared WriteBackBooks the
// kind reaches (group A pinned it), referenced by symbol: the day that row grows
// or the kind drops it, this fails.
// Mutant: build the Effects from NormalizeSeries and OrganizeBook alone (killed by
// FAIL TestBooksT7SeriesNormalize_EffectsCoverWriteBackBooks: "covers the row of
// WriteBackBooks").
func TestBooksT7SeriesNormalize_EffectsCoverWriteBackBooks(t *testing.T) {
	have := tasks.CommonOf(mustKind(t, booksT7SeriesNormKind)).Effects.WriteSet()
	for _, want := range t7Res(booksT7WriteBackBooksRow()...) {
		require.Contains(t, have, want, "covers the row of WriteBackBooks: %s", want)
	}
	require.NotEmpty(t, booksT7WriteBackBooksRow())
}

// booksT7SeriesSpy answers the reads a gated series write starts with.
type booksT7SeriesSpy struct{ booksT7SpyStore }

func (s *booksT7SeriesSpy) GetAllSeries() ([]database.Series, error) {
	s.rec("GetAllSeries", nil)
	return nil, errors.New("GetAllSeries")
}

func (s *booksT7SeriesSpy) MarkIdentDirty(bookID string) (uint64, error) {
	s.rec("MarkIdentDirty", bookID)
	return 1, nil
}

// ListCollections answers the collection refresh's first read, so a refresh that
// ran without the gate shows as a store call and not as a nil dereference.
func (s *booksT7SeriesSpy) ListCollections(string, int, int) ([]database.Collection, int, error) {
	s.rec("ListCollections", nil)
	return nil, 0, nil
}

func (s *booksT7SeriesSpy) GetAllAuthorBookCounts() (map[int]int, error) {
	s.rec("GetAllAuthorBookCounts", nil)
	return map[int]int{7: 4242}, nil
}

// GetBookByID answers "no such book", which the candidate fetch reports as the
// book's error result without any provider call.
func (s *booksT7SeriesSpy) GetBookByID(id string) (*database.Book, error) {
	s.rec("GetBookByID", id)
	return nil, nil
}

// Cell: PruneSeries and NormalizeSeries are each one gated write of their row, and
// reach HEAD's body of the same name: the first store read of each is GetAllSeries
// and the error text of each is its own core's ("failed to get series" is the
// prune's, "failed to list series" the normalize's), so one calling the other's
// core is told apart. A run outside Effects or in Preview never reaches the store.
// Mutants, each killed by the named FAIL: PruneSeries calls
// executeSeriesNormalizeCore (TestBooksT7Catalog_SeriesWritersAreGated/PruneSeries/
// inside effects: "the prune's own core"); drop the gate from NormalizeSeries
// (.../NormalizeSeries/outside effects: "store untouched"); stamp the series row
// alone (.../PruneSeries/inside effects: "stamped the row of PruneSeries").
func TestBooksT7Catalog_SeriesWritersAreGated(t *testing.T) {
	type call func(w t7Writer) error
	for _, tc := range []struct {
		method, kind, coreErr string
		kindID                tasks.Kind
		run                   call
	}{
		{"PruneSeries", "prune", "failed to get series", booksT7SeriesPruneKind, func(w t7Writer) error {
			return w.PruneSeries(t.Context(), "op-prune", booksT7SpyReporter())
		}},
		{"NormalizeSeries", "normalize", "failed to list series", booksT7SeriesNormKind, func(w t7Writer) error {
			_, err := w.NormalizeSeries(t.Context(), "op-normalize")
			return err
		}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			row := booksT7CatalogRows()[tc.method]
			t.Run("inside effects", func(t *testing.T) {
				spy := &booksT7SeriesSpy{}
				fence := booksT7CatalogFence(t, tc.kindID, tasks.ModeLive)
				err := tc.run((&Server{store: spy}).booksT7Deps("").NewWriter(fence))
				require.ErrorContains(t, err, tc.coreErr, "the %s's own core", tc.kind)
				require.Equal(t, []string{"GetAllSeries"}, spy.called(), "store method reached")
				require.Equal(t, booksT7StampKeys(row), fence.Stamped(), "stamped the row of %s", tc.method)
				require.Len(t, fence.Writes(), 1)
				require.Equal(t, "books."+tc.method, fence.Writes()[0].Name)
				require.NoError(t, fence.RequireClean())
			})
			t.Run("outside effects", func(t *testing.T) {
				spy := &booksT7SeriesSpy{}
				fence := booksT7LiveWriter(t, tc.kindID, tasks.ModeLive, ops.ResCollections)
				err := tc.run((&Server{store: spy}).booksT7Deps("").NewWriter(fence))
				require.ErrorIs(t, err, tasks.ErrOutsideEffects)
				require.Empty(t, spy.called(), "store untouched")
			})
			t.Run("preview", func(t *testing.T) {
				spy := &booksT7SeriesSpy{}
				fence := booksT7CatalogFence(t, tc.kindID, tasks.ModePreview)
				err := tc.run((&Server{store: spy}).booksT7Deps("").NewWriter(fence))
				require.ErrorIs(t, err, tasks.ErrPreview)
				require.Empty(t, spy.called(), "store untouched")
			})
			t.Run("no store", func(t *testing.T) {
				err := tc.run((&Server{}).booksT7Deps("").NewWriter(&t7GateWriter{}))
				require.ErrorContains(t, err, "Server.store", "refuses by field")
			})
		})
	}
}

// Cell: OrganizeBook is one gated write of its row, refused outside Effects and in
// Preview with the store untouched; the recorded move itself is held by the
// flip-on cell (TestBooksT7Catalog_FlipOnRunsTouchNoRetiredClaim), which reads the
// journal back.
// Mutant: drop the gate from OrganizeBook (killed by FAIL
// TestBooksT7Catalog_OrganizeBookIsGated/outside_effects: "store untouched").
func TestBooksT7Catalog_OrganizeBookIsGated(t *testing.T) {
	mk := func(spy *booksT7SeriesSpy) *Server {
		return &Server{store: spy, organizeService: organizer.NewService(spy)}
	}
	book := &database.Book{ID: "book-court-of-owls"}
	t.Run("outside effects", func(t *testing.T) {
		spy := &booksT7SeriesSpy{}
		fence := booksT7LiveWriter(t, booksT7SeriesNormKind, tasks.ModeLive, ops.ResSeries)
		err := mk(spy).booksT7Deps("").NewWriter(fence).OrganizeBook(book, "op")
		require.ErrorIs(t, err, tasks.ErrOutsideEffects)
		require.Empty(t, spy.called(), "store untouched")
	})
	t.Run("preview", func(t *testing.T) {
		spy := &booksT7SeriesSpy{}
		fence := booksT7CatalogFence(t, booksT7SeriesNormKind, tasks.ModePreview)
		err := mk(spy).booksT7Deps("").NewWriter(fence).OrganizeBook(book, "op")
		require.ErrorIs(t, err, tasks.ErrPreview)
		require.Empty(t, spy.called(), "store untouched")
	})
	t.Run("no organize service", func(t *testing.T) {
		err := (&Server{store: &booksT7SeriesSpy{}}).booksT7Deps("").NewWriter(&t7GateWriter{}).OrganizeBook(book, "op")
		require.ErrorContains(t, err, "Server.organizeService")
	})
}

// Cell: RefreshRelativeDynamic is one gated write of the collections row, refused
// outside Effects and in Preview with the store untouched; MarkIdentDirty is one
// gated write of the indexes row that reaches the store's marker with the book and
// reports false for a mark that did not happen; FetchCandidate is one gated write
// of its row and reports a refusal as the book's error result.
// Mutants, each killed by the named FAIL: drop the gate from MarkIdentDirty
// (TestBooksT7Catalog_SmallGatedWriters/MarkIdentDirty/outside_effects: "store
// untouched"); return true on a refusal (".../MarkIdentDirty/preview: a refused
// mark is not a mark"); drop the gate from FetchCandidate
// (".../FetchCandidate/outside_effects: store untouched"); drop it from
// RefreshRelativeDynamic (".../RefreshRelativeDynamic/outside_effects: store
// untouched").
func TestBooksT7Catalog_SmallGatedWriters(t *testing.T) {
	t.Run("MarkIdentDirty", func(t *testing.T) {
		mk := func(spy *booksT7SeriesSpy, fence *writertest.Writer) t7Writer {
			return (&Server{store: spy}).booksT7Deps("").NewWriter(fence)
		}
		t.Run("inside effects", func(t *testing.T) {
			spy := &booksT7SeriesSpy{}
			fence := booksT7CatalogFence(t, booksT7CandidateKind, tasks.ModeLive)
			require.True(t, mk(spy, fence).MarkIdentDirty("book-year-one", "candidate_fetch safety net"))
			require.Equal(t, []string{"MarkIdentDirty"}, spy.called(), "store method reached")
			require.Equal(t, "book-year-one", spy.args["MarkIdentDirty"])
			require.Equal(t, map[string]bool{"books/indexes": true}, fence.Stamped())
			require.NoError(t, fence.RequireClean())
		})
		t.Run("outside effects", func(t *testing.T) {
			spy := &booksT7SeriesSpy{}
			fence := booksT7LiveWriter(t, booksT7CandidateKind, tasks.ModeLive, ops.ResMetadataCache)
			require.False(t, mk(spy, fence).MarkIdentDirty("book-year-one", "x"))
			require.Empty(t, spy.called(), "store untouched")
		})
		t.Run("preview", func(t *testing.T) {
			spy := &booksT7SeriesSpy{}
			fence := booksT7CatalogFence(t, booksT7CandidateKind, tasks.ModePreview)
			require.False(t, mk(spy, fence).MarkIdentDirty("book-year-one", "x"), "a refused mark is not a mark")
			require.Empty(t, spy.called(), "store untouched")
		})
		t.Run("no store", func(t *testing.T) {
			require.False(t, (&Server{}).booksT7Deps("").NewWriter(&t7GateWriter{}).MarkIdentDirty("book-year-one", "x"))
		})
	})
	t.Run("FetchCandidate", func(t *testing.T) {
		mk := func(spy *booksT7SeriesSpy, fence *writertest.Writer) t7Writer {
			s := &Server{store: spy, metadataFetchService: metafetch.NewService(spy)}
			return s.booksT7Deps("").NewWriter(fence)
		}
		fetch := func(w t7Writer) CandidateResult {
			return w.FetchCandidate(t.Context(), nil, "op-fetch", "book-year-one", false, false, nil, false)
		}
		t.Run("inside effects", func(t *testing.T) {
			spy := &booksT7SeriesSpy{}
			fence := booksT7CatalogFence(t, booksT7CandidateKind, tasks.ModeLive)
			res := fetch(mk(spy, fence))
			require.Equal(t, "error", res.Status)
			require.Contains(t, res.Error, "book not found", "HEAD's fetchCandidateForBook answered")
			require.Equal(t, []string{"GetBookByID"}, spy.called(), "store method reached")
			require.Equal(t, "book-year-one", spy.args["GetBookByID"])
			require.Equal(t, booksT7StampKeys(booksT7CatalogRows()["FetchCandidate"]), fence.Stamped())
			require.Equal(t, "books.FetchCandidate", fence.Writes()[0].Name)
			require.NoError(t, fence.RequireClean())
		})
		t.Run("outside effects", func(t *testing.T) {
			spy := &booksT7SeriesSpy{}
			fence := booksT7LiveWriter(t, booksT7CandidateKind, tasks.ModeLive, ops.ResOperations)
			res := fetch(mk(spy, fence))
			require.Equal(t, "error", res.Status)
			require.Contains(t, res.Error, "outside", "refused by the gate")
			require.Empty(t, spy.called(), "store untouched")
			require.Equal(t, "book-year-one", res.Book.ID)
		})
		t.Run("preview", func(t *testing.T) {
			spy := &booksT7SeriesSpy{}
			fence := booksT7CatalogFence(t, booksT7CandidateKind, tasks.ModePreview)
			res := fetch(mk(spy, fence))
			require.Equal(t, "error", res.Status)
			require.Empty(t, spy.called(), "store untouched")
		})
		t.Run("no backing", func(t *testing.T) {
			res := fetch((&Server{}).booksT7Deps("").NewWriter(&t7GateWriter{}))
			require.Equal(t, "error", res.Status)
			require.Contains(t, res.Error, "Server.")
		})
	})
	t.Run("RefreshRelativeDynamic", func(t *testing.T) {
		spy := &booksT7SeriesSpy{}
		fence := booksT7LiveWriter(t, booksT7CollectionsKind, tasks.ModeLive, ops.ResBooks)
		_, err := (&Server{store: spy}).booksT7Deps("").NewWriter(fence).RefreshRelativeDynamic(t.Context(), nil)
		require.ErrorIs(t, err, tasks.ErrOutsideEffects)
		require.Empty(t, spy.called(), "store untouched")

		fence = booksT7CatalogFence(t, booksT7CollectionsKind, tasks.ModePreview)
		_, err = (&Server{store: spy}).booksT7Deps("").NewWriter(fence).RefreshRelativeDynamic(t.Context(), nil)
		require.ErrorIs(t, err, tasks.ErrPreview)
		require.Empty(t, spy.called(), "store untouched")
	})
}

// Cell: the ungated methods reach HEAD's state, none of them a store write:
// GetAllAuthorBookCounts is the store's count, FilterReviewedAuthorGroups leaves a
// group alone when the server has no AI scan store (HEAD's rule), the series list
// cache is dropped and a missing one tolerated, a second claim of one book waits
// for the first's release, and NewFolderMemo is nil without a store.
// Mutants, each killed by the named FAIL: GetAllAuthorBookCounts returns an empty
// map (TestBooksT7Catalog_ReadsAndInProcessState/GetAllAuthorBookCounts:
// "store method reached"); FilterReviewedAuthorGroups returns nil
// (.../FilterReviewedAuthorGroups: "groups left alone"); InvalidateSeriesCache a
// no-op (.../InvalidateSeriesCache: "series list survives"); ClaimBook returns a
// no-op release without claiming (.../ClaimBook: "second claim waits").
func TestBooksT7Catalog_ReadsAndInProcessState(t *testing.T) {
	t.Run("GetAllAuthorBookCounts", func(t *testing.T) {
		spy := &booksT7SeriesSpy{}
		got, err := (&Server{store: spy}).booksT7Deps("").Store.GetAllAuthorBookCounts()
		require.NoError(t, err)
		require.Equal(t, map[int]int{7: 4242}, got, "store method reached")
		_, err = (&Server{}).booksT7Deps("").Store.GetAllAuthorBookCounts()
		require.ErrorContains(t, err, "Server.store")
	})
	t.Run("FilterReviewedAuthorGroups", func(t *testing.T) {
		groups := []dedup.AuthorDedupGroup{{Canonical: database.Author{ID: 1, Name: "Bruce Wayne"}}}
		got := (&Server{}).booksT7Deps("").Store.FilterReviewedAuthorGroups(groups)
		require.Equal(t, groups, got, "groups left alone")
	})
	t.Run("InvalidateSeriesCache", func(t *testing.T) {
		c := cache.New[*audiobooks.SeriesWithCountsResponse]("books-t7-catalog-series-inv", time.Hour)
		c.Set("series", &audiobooks.SeriesWithCountsResponse{})
		(&Server{seriesCache: c}).booksT7Deps("").NewWriter(&t7GateWriter{}).InvalidateSeriesCache()
		_, ok := c.Get("series")
		require.False(t, ok, "series list survives")
		require.NotPanics(t, func() { (&Server{}).booksT7Deps("").NewWriter(&t7GateWriter{}).InvalidateSeriesCache() })
	})
	t.Run("ClaimBook", func(t *testing.T) {
		w := (&Server{}).booksT7Deps("").NewWriter(&t7GateWriter{})
		release, err := w.ClaimBook(t.Context(), "book-year-one")
		require.NoError(t, err)
		ctx, cancel := context.WithTimeout(t.Context(), 50*time.Millisecond)
		defer cancel()
		_, err = w.ClaimBook(ctx, "book-year-one")
		require.ErrorIs(t, err, context.DeadlineExceeded, "second claim waits")
		release()
		release2, err := w.ClaimBook(t.Context(), "book-year-one")
		require.NoError(t, err, "released claim is free")
		release2()
	})
	t.Run("NewFolderMemo", func(t *testing.T) {
		require.Nil(t, (&Server{}).booksT7Deps("").Store.NewFolderMemo())
		require.NotNil(t, (&Server{store: &booksT7SeriesSpy{}}).booksT7Deps("").Store.NewFolderMemo())
	})
}

// booksT7ScanStore answers the three reads of the author scan and nothing else.
type booksT7ScanStore struct{ t7Store }

func (booksT7ScanStore) GetAllAuthors() ([]database.Author, error) { return nil, nil }
func (booksT7ScanStore) GetAllAuthorBookCounts() (map[int]int, error) {
	return map[int]int{}, nil
}
func (booksT7ScanStore) FilterReviewedAuthorGroups(g []dedup.AuthorDedupGroup) []dedup.AuthorDedupGroup {
	return g
}

// booksT7ReachStore panics with the reach marker at the first store method each
// kind's core reads, so a start that got past its params is told from one refused.
type booksT7ReachStore struct{ t7Store }

func (booksT7ReachStore) NewFolderMemo() *metabatch.FolderMemo { panic(t7ReachedCore{}) }
func (booksT7ReachStore) SelectUnfetched(context.Context) (unfetchedSelection, error) {
	panic(t7ReachedCore{})
}

// booksT7RunAs is t7RunKind with the run's trigger chosen.
type booksT7TriggerHost struct {
	*t7Host
	trigger tasks.Trigger
}

func (h *booksT7TriggerHost) Trigger() tasks.Trigger { return h.trigger }

func booksT7RunKindAs(t *testing.T, d tasks.Definition, trigger tasks.Trigger, params string) (reached bool, err error) {
	t.Helper()
	r, ok := d.(interface {
		ExecutorRunners() (func(json.RawMessage) (any, error), *tasks.TaskSpec[any, json.RawMessage], *tasks.BatchSpec[any, any, json.RawMessage], *tasks.FixerSpec[any, any])
	})
	require.True(t, ok, "%T has no ExecutorRunners", d)
	decode, task, _, _ := r.ExecutorRunners()
	require.NotNil(t, task, "%s is not a Task", d.Kind())
	var raw json.RawMessage
	if params != "" {
		raw = json.RawMessage(params)
	}
	p, derr := decode(raw)
	if derr != nil {
		return false, derr
	}
	h := &booksT7TriggerHost{t7Host: &t7Host{FakeRun: taskstest.NewFakeRun(context.Background(), d.Kind()), mode: tasks.ModeLive, w: &t7GateWriter{name: "params"}}, trigger: trigger}
	defer func() {
		if rec := recover(); rec != nil {
			if _, ok := rec.(t7ReachedCore); !ok {
				panic(rec)
			}
			reached = true
		}
	}()
	_, err = task.Run(tasks.NewRC(h), p)
	return false, err
}

// Cell (ruling ii, keep today's behaviour): each direct-route kind refuses params
// outside what its route sent, with a named error, and starts HEAD's accepted set.
//   - author-scan: POST /authors/duplicates/refresh sends none.
//   - series-prune: POST /series/prune sends {"detail":"series-prune"}; the scheduler {}.
//   - candidate-fetch: POST /metadata/batch-fetch-candidates sends a book list;
//     the scheduler {unfetched:true[, mark_dirty_only]}, which a manual start never takes.
//
// Mutants, each killed by the named FAIL: drop the author-scan check
// (TestBooksT7Catalog_ParamsAreTheRoutes/author-scan: "refused"); accept any detail
// (.../series-prune: "refused"); accept the scheduled shape from a manual start
// (.../candidate-fetch/manual: "refused"); refuse the scheduled shape from the
// scheduler (.../candidate-fetch/scheduler: "did not reach the core").
func TestBooksT7Catalog_ParamsAreTheRoutes(t *testing.T) {
	deps := t7TestDeps(t)
	deps.NewWriter = func(tasks.Writer) t7Writer { panic(t7ReachedCore{}) }
	s := &Server{}
	check := func(t *testing.T, d tasks.Definition, trigger tasks.Trigger, params string, wantStart bool) {
		t.Helper()
		reached, err := booksT7RunKindAs(t, d, trigger, params)
		if wantStart {
			require.False(t, errors.Is(err, ErrT7ParamsOutsideRoute), "%s refused: %v", params, err)
			require.True(t, reached || err == nil, "%s did not reach the core: %v", params, err)
			return
		}
		require.ErrorIs(t, err, ErrT7ParamsOutsideRoute, "%s refused", params)
		require.False(t, reached, "%s refused before the core", params)
	}

	t.Run("author-scan", func(t *testing.T) {
		d := s.authorDedupScanNative(booksT7DepsWithStore(deps, booksT7ScanStore{}), nil)
		for _, ok := range []string{``, `{}`, `null`} {
			check(t, d, tasks.TriggerManual, ok, true)
		}
		for _, bad := range []string{`{"force":true}`, `{"threshold":0.5}`} {
			check(t, d, tasks.TriggerManual, bad, false)
		}
	})
	t.Run("series-prune", func(t *testing.T) {
		d := s.seriesPruneNative(deps, nil)
		for _, ok := range []string{``, `{}`, `{"detail":""}`, `{"detail":"series-prune"}`} {
			check(t, d, tasks.TriggerManual, ok, true)
		}
		for _, bad := range []string{`{"detail":"series-merge"}`, `{"dedup":1}`} {
			check(t, d, tasks.TriggerManual, bad, false)
		}
		// A detail that is not a string does not decode: refused before the check.
		reached, err := booksT7RunKindAs(t, d, tasks.TriggerManual, `{"detail":3}`)
		require.Error(t, err)
		require.False(t, reached)
	})
	t.Run("candidate-fetch", func(t *testing.T) {
		d := s.candidateFetchNative(booksT7DepsWithStore(deps, booksT7ReachStore{}), nil)
		route := `{"book_ids":["book-a","book-b"],"total_books":2,"force":true,"interactive":false}`
		scheduled := `{"unfetched":true}`
		scheduledMark := `{"unfetched":true,"mark_dirty_only":true}`
		t.Run("manual", func(t *testing.T) {
			check(t, d, tasks.TriggerManual, route, true)
			check(t, d, tasks.TriggerManual, `{"book_ids":["book-a"]}`, true)
			for _, bad := range []string{scheduled, scheduledMark, `{}`, `{"book_ids":[]}`,
				`{"book_ids":["book-a"],"unfetched":true}`, `{"book_ids":["book-a"],"mark_dirty_only":true}`,
				`{"book_ids":["book-a"],"total_books":9}`, `{"book_ids":["book-a"],"google_capped_book_ids":["book-a"]}`} {
				check(t, d, tasks.TriggerManual, bad, false)
			}
		})
		t.Run("scheduler", func(t *testing.T) {
			check(t, d, tasks.TriggerSchedule, scheduled, true)
			check(t, d, tasks.TriggerSchedule, scheduledMark, true)
			check(t, d, tasks.TriggerSchedule, `{"unfetched":true,"force":true}`, false)
			check(t, d, tasks.TriggerSchedule, `{"unfetched":true,"book_ids":["book-a"]}`, false)
		})
		t.Run("resume", func(t *testing.T) {
			check(t, d, tasks.TriggerResume, route, true)
		})
	})
}

func booksT7DepsWithStore(deps t7Deps, store t7Store) t7Deps {
	deps.Store = store
	return deps
}

// Cell: the author scan publishes its groups to the server's cached duplicate list,
// the list GET /authors/duplicates serves (headDedupScanEnv's Cache); a server with
// no cache scans without one.
// Mutant: leave env.Cache unset in authorDedupScanNative (killed by FAIL
// TestBooksT7Catalog_AuthorScanPublishesTheCachedList: "the cached list is set").
func TestBooksT7Catalog_AuthorScanPublishesTheCachedList(t *testing.T) {
	deps := t7TestDeps(t)
	deps.Store = booksT7ScanStore{}
	c := cache.New[gin.H]("books-t7-catalog-author-scan", time.Hour)
	_, err := booksT7RunKindAs(t, (&Server{dedupCache: c}).authorDedupScanNative(deps, nil), tasks.TriggerManual, `{}`)
	require.NoError(t, err)
	got, ok := c.Get("author-duplicates")
	require.True(t, ok, "the cached list is set")
	require.Equal(t, 0, got["count"])

	_, err = booksT7RunKindAs(t, (&Server{}).authorDedupScanNative(deps, nil), tasks.TriggerManual, `{}`)
	require.NoError(t, err, "a server with no cache scans without one")
}

// booksT7RecordedSessions is the R0 recording's TASK-START verdicts for the seven
// session principals (the key principals are held by the registered-reach oracle,
// internal/books/cutover TestRegisteredReach_Oracle, which boots the flip), with
// each principal's HEAD permissions: the seed roles (internal/auth/seed.go) and
// the custom ones of principals.json.
type booksT7Recording struct {
	Principals []string `json:"principals"`
	Tasks      []struct {
		ID      string `json:"id"`
		Verdict string `json:"verdict"`
	} `json:"tasks"`
}

type booksT7Principals struct {
	Users       map[string]string `json:"users"`
	CustomRoles map[string]struct {
		Permissions []auth.Permission `json:"permissions"`
	} `json:"custom_roles"`
	Principals []struct {
		Name string `json:"name"`
		Kind string `json:"kind"`
		Role string `json:"role"`
	} `json:"principals"`
}

func booksT7ReadJSON(t *testing.T, path string, into any) {
	t.Helper()
	raw, err := os.ReadFile(path)
	require.NoError(t, err)
	require.NoError(t, json.Unmarshal(raw, into))
}

// booksT7SeedRolePerms is internal/auth/seed.go's editor and viewer sets, which the
// package does not export; admin is every permission (auth.All).
func booksT7SeedRolePerms(role string) ([]auth.Permission, bool) {
	switch role {
	case auth.SeedRoleAdmin:
		return auth.All(), true
	case auth.SeedRoleEditor:
		return []auth.Permission{auth.PermLibraryView, auth.PermLibraryEditMetadata, auth.PermLibraryDelete,
			auth.PermLibraryOrganize, auth.PermScanTrigger, auth.PermPlaylistsCreate, auth.PermRequestsCreate,
			auth.PermRequestsApprove}, true
	case auth.SeedRoleViewer:
		return []auth.Permission{auth.PermLibraryView, auth.PermRequestsCreate}, true
	case auth.SeedRoleFPWorker:
		return []auth.Permission{auth.PermFingerprintWorker}, true
	}
	return nil, false
}

// Cell (reach rows, ruling 2026-11-28): the two kinds whose HEAD start routes need
// scan.trigger besides their def permission start under AllOf of both scopes, and
// every session principal of the R0 recording is admitted exactly where HEAD's raw
// start route (POST /api/v3/ops/defs/:id/runs) admitted it. Both directions: the
// editor is refused collections.refresh (no collections.manage), custom-subset is
// refused both (no scan.trigger), custom-all is admitted both, the editor is
// admitted series-normalize. The kind's own Start is also pinned, so a principal
// the recording does not hold is not the only guard.
//
// The settings.manage arm (POST /tasks/:name/run, fixed params) is dropped by
// owner ruling 20/24 (2026-11-28): /tasks/:name/run refuses every name under the
// flip. Still OPEN for the routestart build: the three direct edit arms (POST
// /authors/duplicates/refresh, /series/prune, /metadata/batch-fetch-candidates),
// held meanwhile at books:edit plus in-kind params validation.
//
// Mutants, each killed by the named FAIL: translate the def's atom alone
// (Start = AllOf(books:collections.manage)) for collections.refresh
// (TestBooksT7Catalog_StartIsTheRawRouteGate/collections.refresh: "custom-subset
// refused", and the pinned Start); the same for series-normalize with books:edit
// ("custom-subset refused").
func TestBooksT7Catalog_StartIsTheRawRouteGate(t *testing.T) {
	var rec booksT7Recording
	booksT7ReadJSON(t, "../books/rbacreach/verdicts.json", &rec)
	var pr booksT7Principals
	booksT7ReadJSON(t, "../books/rbacreach/principals.json", &pr)

	for _, tc := range []struct {
		kind  tasks.Kind
		defID string
		want  rbac.Requirement
	}{
		{booksT7CollectionsKind, "collections.refresh-relative-dynamic", rbac.AllOf("books:collections.manage", "books:scan")},
		{booksT7SeriesNormKind, "dedup.series-normalize", rbac.AllOf("books:edit", "books:scan")},
	} {
		t.Run(strings.TrimPrefix(string(tc.kind), "books."), func(t *testing.T) {
			start := tasks.CommonOf(mustKind(t, tc.kind)).Perms.Start
			require.Equal(t, tc.want, start, "the kind's Start")

			var verdict string
			for _, tk := range rec.Tasks {
				if tk.ID == tc.defID {
					verdict = tk.Verdict
				}
			}
			require.NotEmpty(t, verdict, "R0 recorded no start of %s", tc.defID)

			checked := 0
			for _, p := range pr.Principals {
				if p.Kind != "session" {
					continue
				}
				i := slices.Index(rec.Principals, p.Name)
				require.GreaterOrEqual(t, i, 0, p.Name)
				perms, ok := booksT7SeedRolePerms(p.Role)
				if !ok {
					perms = pr.CustomRoles[p.Role].Permissions
				}
				held := map[rbac.Permission]bool{}
				for _, perm := range perms {
					for _, sc := range t7AtomScopes[perm] {
						held[sc] = true
					}
				}
				admitted := start.Kind() == rbac.KindAllOf
				for _, need := range start.Permissions() {
					admitted = admitted && held[need]
				}
				require.Equal(t, verdict[i] == 'A', admitted, "%s: HEAD's verdict %c", p.Name, verdict[i])
				checked++
			}
			require.Equal(t, 7, checked, "the seven session principals")
		})
	}

	// The three direct-route kinds keep Start = books:edit (ruling): custom-subset
	// (edit, no scan) is admitted, as HEAD's direct routes admitted it, and held to
	// the route's params by TestBooksT7Catalog_ParamsAreTheRoutes.
	for _, kind := range []tasks.Kind{booksT7AuthorScanKind, booksT7SeriesPruneKind, booksT7CandidateKind} {
		require.Equal(t, rbac.AllOf("books:edit"), tasks.CommonOf(mustKind(t, kind)).Perms.Start, "%s Start", kind)
	}
}

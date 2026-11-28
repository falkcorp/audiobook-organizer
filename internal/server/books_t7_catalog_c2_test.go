// file: internal/server/books_t7_catalog_c2_test.go
// version: 1.0.0
// guid: 5b1f7e36-8c42-4d09-a1e5-3d96c0b7f428
// last-edited: 2026-11-28

package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/maintenance/resources"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// Group B's cluster 2 (dedup.book-scan, dedup.series-scan, dedup.series-dedup,
// dedup.series-merge): the cells of its real bodies, its Effects, its Start and
// its params.

const (
	booksT7BookScanKind     = tasks.Kind("books.dedup.book-scan")
	booksT7SeriesScanKind   = tasks.Kind("books.dedup.series-scan")
	booksT7SeriesDedupKind  = tasks.Kind("books.dedup.series-dedup")
	booksT7SeriesMergeKind  = tasks.Kind("books.dedup.series-merge")
	booksT7C2NoOperationsID = ""
)

// booksT7C2Spy answers the reads the cluster 2 bodies start with, each recording
// its name so a body that reached a same-signature neighbour is told apart.
type booksT7C2Spy struct {
	booksT7SeriesSpy
	dismissed string
	groups    [][]database.Book
	// haveSeries makes GetSeriesByID find the series, so MergeSeries goes on to the
	// stand-down gate.
	haveSeries bool
}

func (s *booksT7C2Spy) GetSeriesByID(id int) (*database.Series, error) {
	s.rec("GetSeriesByID", id)
	if s.haveSeries {
		return &database.Series{ID: id, Name: "Gotham Central"}, nil
	}
	return nil, nil
}

func (s *booksT7C2Spy) GetUserPreference(key string) (*database.UserPreference, error) {
	s.rec("GetUserPreference", key)
	if s.dismissed == "" {
		return nil, nil
	}
	return &database.UserPreference{Key: key, Value: &s.dismissed}, nil
}

func (s *booksT7C2Spy) GetDuplicateBooks() ([][]database.Book, error) {
	s.rec("GetDuplicateBooks", nil)
	return s.groups, nil
}

func (s *booksT7C2Spy) GetFolderDuplicatesCore() ([][]database.BookCore, error) {
	s.rec("GetFolderDuplicatesCore", nil)
	return nil, nil
}

func (s *booksT7C2Spy) GetDuplicateBooksByMetadataCore(float64) ([][]database.BookCore, error) {
	s.rec("GetDuplicateBooksByMetadataCore", nil)
	return nil, nil
}

// booksT7FakeScan is the scan stand-down controller of a direct DedupSeries call.
type booksT7FakeScan struct{ acquired []string }

func (f *booksT7FakeScan) AcquireScanStandDown(_ context.Context, holder, _ string) (func(), error) {
	f.acquired = append(f.acquired, holder)
	return func() {}, nil
}

func (f *booksT7FakeScan) RenewScanStandDown(string) bool { return true }

// booksT7BusyScan refuses the stand-down, as a scan that cannot be parked does.
type booksT7BusyScan struct{ booksT7FakeScan }

func (f *booksT7BusyScan) AcquireScanStandDown(_ context.Context, holder, _ string) (func(), error) {
	f.acquired = append(f.acquired, holder)
	return nil, errors.New("scan busy")
}

// booksT7C2ScanStore is the scans' store with nothing to find, and the reach
// markers of the two the params cell starts.
type booksT7C2ScanStore struct{ t7Store }

func (booksT7C2ScanStore) GetUserPreference(string) (*database.UserPreference, error) {
	return nil, nil
}

func (booksT7C2ScanStore) ScanBookDuplicates(context.Context, map[string]bool, dedup.ProgressReporter) (dedup.BookScanResult, error) {
	return dedup.BookScanResult{}, nil
}

func (booksT7C2ScanStore) ScanSeriesDuplicates(context.Context, dedup.ProgressReporter) (dedup.SeriesScanResult, error) {
	return dedup.SeriesScanResult{}, nil
}

type booksT7C2ReachStore struct{ t7Store }

func (booksT7C2ReachStore) ScanSeriesDuplicates(context.Context, dedup.ProgressReporter) (dedup.SeriesScanResult, error) {
	panic(t7ReachedCore{})
}

// Cell: the door builds the four cluster 2 kinds once their methods are built.
// Mutant, killed by the named FAIL: leave MergeSeries out of booksT7CatalogBuilt
// (TestBooksT7CatalogC2_DoorBuildsTheClusterTwoKinds: "the door leaves out
// dedup.series-merge").
func TestBooksT7CatalogC2_DoorBuildsTheClusterTwoKinds(t *testing.T) {
	booksT7OnlyBuilt(t, append(slices.Clone(booksT7SharedBuilt), booksT7CatalogBuilt...)...)
	spy := &booksT7SpyStore{}
	s := &Server{
		store:                spy,
		metadataFetchService: metafetch.NewService(spy),
		organizeService:      organizer.NewService(spy),
		aiScanStore:          &database.AIScanStore{},
		dedupCache:           cache.New[gin.H]("books-t7-catalog-c2-dedup", time.Hour),
		seriesCache:          cache.New[*audiobooks.SeriesWithCountsResponse]("books-t7-catalog-c2-series", time.Hour),
	}
	before := booksT7StubEntries.Load()
	res, err := s.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	built := booksT7KindsOf(res.Defs)
	for _, k := range []tasks.Kind{booksT7BookScanKind, booksT7SeriesScanKind, booksT7SeriesDedupKind, booksT7SeriesMergeKind} {
		require.Contains(t, built, k, "the door leaves out %s", k)
	}
}

// Cell: the rows of the two new gated writers resolve (a name the tables lack is
// silently dropped from a union), are the pinned sets, are in the table the gate
// reads, and are exactly the Effects of their kinds: series-dedup's is the apply's
// row, series-merge's the merge's row (HEAD declared series alone for it, which a
// merge's book, author and ledger writes exceed), and the two scans declare no
// write.
// Mutants, each killed by the named FAIL: misspell SetBookAuthors in
// booksT7SeriesMergeWrites (TestBooksT7CatalogC2_RowsAndEffects: "has no row");
// restore Effects = series alone on series-merge (".../series-merge Effects");
// drop ApplySeriesDedup from the gate's table (".../the gate's table").
func TestBooksT7CatalogC2_RowsAndEffects(t *testing.T) {
	shared := writer.SharedRows()
	for _, n := range booksT7SeriesMergeWrites {
		_, a := shared[n]
		_, c := booksT7OwnWriteRows[n]
		require.True(t, a || c, "%s has no row", n)
	}
	rows := booksT7CatalogRows()
	seriesRow := []string{"books", "indexes", "metadata_cache", "operations", "series"}
	for m, want := range map[string][]string{
		"ApplySeriesDedup": seriesRow,
		"MergeSeries":      {"authors", "books", "indexes", "metadata_cache", "operations", "series"},
	} {
		require.Equal(t, want, booksT7Names(rows[m]), "pinned: the row of %s", m)
	}
	gate := booksT7WriterRows()
	for _, m := range []string{"ApplySeriesDedup", "MergeSeries"} {
		require.Equal(t, booksT7Names(rows[m]), booksT7Names(gate[m]), "the gate's table: %s", m)
	}

	effects := func(kind tasks.Kind) []string {
		var out []string
		for _, r := range tasks.CommonOf(mustKind(t, kind)).Effects.WriteSet() {
			out = append(out, r.String())
		}
		slices.Sort(out)
		return out
	}
	refs := func(row ...[]ops.Resource) []string {
		var out []string
		for _, r := range t7Res(resources.Union(row...)...) {
			out = append(out, r.String())
		}
		slices.Sort(out)
		return out
	}
	require.Equal(t, refs(rows["ApplySeriesDedup"]), effects(booksT7SeriesDedupKind), "series-dedup Effects")
	require.Equal(t, refs(rows["MergeSeries"]), effects(booksT7SeriesMergeKind), "series-merge Effects")
	require.Empty(t, effects(booksT7BookScanKind), "book-scan writes no store row (its cache is in-process)")
	require.Empty(t, effects(booksT7SeriesScanKind), "series-scan writes no store row (its cache is in-process)")
}

// Cell: ApplySeriesDedup and MergeSeries are each one gated write of their row,
// reach HEAD's body of the same name, and PreviewSeriesDedup is the dry run of the
// same loop. The first store read of each tells it from its neighbours:
// ApplySeriesDedup and PreviewSeriesDedup both start at GetAllSeries (told apart by
// the apply's refusal of an empty operation id, which a dry run does not make),
// MergeSeries at GetSeriesByID with the keep id. Outside Effects or in Preview the
// store is never reached.
// Mutants, each killed by the named FAIL: ApplySeriesDedup passes dryRun true
// (TestBooksT7CatalogC2_SeriesWritersAreGated/ApplySeriesDedup/inside_effects:
// "the apply refuses an empty operation id"); PreviewSeriesDedup passes dryRun false
// (".../PreviewSeriesDedup: a dry run needs no operation id"); drop the gate from
// MergeSeries (".../MergeSeries/outside_effects: store untouched"); drop it from
// ApplySeriesDedup (".../ApplySeriesDedup/preview: store untouched"); MergeSeries
// forgets opts (".../MergeSeries/stand-down: the stand-down is taken").
func TestBooksT7CatalogC2_SeriesWritersAreGated(t *testing.T) {
	mk := func(spy *booksT7C2Spy, fence tasks.Writer) t7Writer {
		return (&Server{store: spy}).booksT7Deps("").NewWriter(fence)
	}
	t.Run("ApplySeriesDedup", func(t *testing.T) {
		row := booksT7CatalogRows()["ApplySeriesDedup"]
		run := func(w t7Writer, opID string, scan dedup.ScanStandDownController) error {
			_, err := w.ApplySeriesDedup(t.Context(), opID, scan, nil)
			return err
		}
		t.Run("inside effects", func(t *testing.T) {
			spy := &booksT7C2Spy{}
			fence := booksT7CatalogFence(t, booksT7SeriesDedupKind, tasks.ModeLive)
			scan := &booksT7FakeScan{}
			err := run(mk(spy, fence), "op-dedup", scan)
			require.ErrorContains(t, err, "failed to get series", "HEAD's DedupSeries answered")
			require.Equal(t, []string{"GetAllSeries"}, spy.called(), "store method reached")
			require.Equal(t, []string{"op-dedup"}, scan.acquired, "the stand-down is taken under the run's id")
			require.Equal(t, booksT7StampKeys(row), fence.Stamped(), "stamped the row of ApplySeriesDedup")
			require.Len(t, fence.Writes(), 1)
			require.Equal(t, "books.ApplySeriesDedup", fence.Writes()[0].Name)
			require.NoError(t, fence.RequireClean())

			fence = booksT7CatalogFence(t, booksT7SeriesDedupKind, tasks.ModeLive)
			err = run(mk(&booksT7C2Spy{}, fence), booksT7C2NoOperationsID, scan)
			require.ErrorContains(t, err, "refusing to apply without an operation id", "the apply refuses an empty operation id")
		})
		t.Run("outside effects", func(t *testing.T) {
			spy := &booksT7C2Spy{}
			fence := booksT7LiveWriter(t, booksT7SeriesDedupKind, tasks.ModeLive, ops.ResCollections)
			err := run(mk(spy, fence), "op-dedup", &booksT7FakeScan{})
			require.ErrorIs(t, err, tasks.ErrOutsideEffects)
			require.Empty(t, spy.called(), "store untouched")
		})
		t.Run("preview", func(t *testing.T) {
			spy := &booksT7C2Spy{}
			fence := booksT7CatalogFence(t, booksT7SeriesDedupKind, tasks.ModePreview)
			err := run(mk(spy, fence), "op-dedup", &booksT7FakeScan{})
			require.ErrorIs(t, err, tasks.ErrPreview)
			require.Empty(t, spy.called(), "store untouched")
		})
		t.Run("no store", func(t *testing.T) {
			err := run((&Server{}).booksT7Deps("").NewWriter(&t7GateWriter{}), "op-dedup", &booksT7FakeScan{})
			require.ErrorContains(t, err, "Server.store", "refuses by field")
		})
	})
	t.Run("PreviewSeriesDedup", func(t *testing.T) {
		spy := &booksT7C2Spy{}
		_, err := (&Server{store: spy}).booksT7Deps("").Store.PreviewSeriesDedup(t.Context(), booksT7C2NoOperationsID, nil)
		require.ErrorContains(t, err, "failed to get series", "HEAD's DedupSeries answered")
		require.NotContains(t, err.Error(), "refusing to apply", "a dry run needs no operation id")
		require.Equal(t, []string{"GetAllSeries"}, spy.called(), "store method reached")
		_, err = (&Server{}).booksT7Deps("").Store.PreviewSeriesDedup(t.Context(), "op", nil)
		require.ErrorContains(t, err, "Server.store")
	})
	t.Run("MergeSeries", func(t *testing.T) {
		row := booksT7CatalogRows()["MergeSeries"]
		run := func(w t7Writer, scan dedup.ScanStandDownController) error {
			_, err := w.MergeSeries(t.Context(), "op-merge", 9, []int{10, 11}, "", nil, dedup.MergeSeriesOptions{HonorLocks: true, Scan: scan})
			return err
		}
		t.Run("inside effects", func(t *testing.T) {
			spy := &booksT7C2Spy{}
			fence := booksT7CatalogFence(t, booksT7SeriesMergeKind, tasks.ModeLive)
			err := run(mk(spy, fence), nil)
			require.ErrorContains(t, err, "keep series 9 not found", "HEAD's MergeSeries answered with the keep id")
			require.Equal(t, []string{"GetSeriesByID"}, spy.called(), "store method reached")
			require.Equal(t, 9, spy.args["GetSeriesByID"])
			require.Equal(t, booksT7StampKeys(row), fence.Stamped(), "stamped the row of MergeSeries")
			require.Len(t, fence.Writes(), 1)
			require.Equal(t, "books.MergeSeries", fence.Writes()[0].Name)
			require.NoError(t, fence.RequireClean())
		})
		t.Run("stand-down", func(t *testing.T) {
			// The opts HEAD's handler builds reach dedup.MergeSeries: the merge asks the
			// scan controller for the stand-down under the run's id, and a refusal
			// stops it before any write.
			spy := &booksT7C2Spy{haveSeries: true}
			fence := booksT7CatalogFence(t, booksT7SeriesMergeKind, tasks.ModeLive)
			scan := &booksT7BusyScan{}
			err := run(mk(spy, fence), scan)
			require.ErrorContains(t, err, "while a library.scan is running or queued", "the stand-down is taken")
			require.Equal(t, []string{"op-merge"}, scan.acquired, "under the run's id")
			require.Equal(t, []string{"GetSeriesByID"}, spy.called(), "nothing written before the gate")
		})
		t.Run("outside effects", func(t *testing.T) {
			spy := &booksT7C2Spy{}
			fence := booksT7LiveWriter(t, booksT7SeriesMergeKind, tasks.ModeLive, ops.ResCollections)
			err := run(mk(spy, fence), nil)
			require.ErrorIs(t, err, tasks.ErrOutsideEffects)
			require.Empty(t, spy.called(), "store untouched")
		})
		t.Run("preview", func(t *testing.T) {
			spy := &booksT7C2Spy{}
			fence := booksT7CatalogFence(t, booksT7SeriesMergeKind, tasks.ModePreview)
			err := run(mk(spy, fence), nil)
			require.ErrorIs(t, err, tasks.ErrPreview)
			require.Empty(t, spy.called(), "store untouched")
		})
		t.Run("no store", func(t *testing.T) {
			err := run((&Server{}).booksT7Deps("").NewWriter(&t7GateWriter{}), nil)
			require.ErrorContains(t, err, "Server.store", "refuses by field")
		})
	})
}

// Cell: the scans' reads reach HEAD's: GetUserPreference is the store's read of
// the key it is given; ScanBookDuplicates runs dedup.ScanBookDuplicates over the
// store and drops a group whose key was dismissed (the set the adapter is handed);
// ScanSeriesDuplicates runs dedup.ScanSeriesDuplicates. The first store read of
// each tells a body that called its neighbour.
// Mutants, each killed by the named FAIL: GetUserPreference reads a fixed key
// (TestBooksT7CatalogC2_ScanReads/GetUserPreference: "key reached"); drop the
// dismissed set in ScanBookDuplicates (".../ScanBookDuplicates: the dismissed group
// is dropped"); ScanSeriesDuplicates calls ScanBookDuplicates
// (".../ScanSeriesDuplicates: store method reached").
func TestBooksT7CatalogC2_ScanReads(t *testing.T) {
	t.Run("GetUserPreference", func(t *testing.T) {
		val := `["a+b"]`
		spy := &booksT7C2Spy{dismissed: val}
		got, err := (&Server{store: spy}).booksT7Deps("").Store.GetUserPreference("dedup_dismissed_groups")
		require.NoError(t, err)
		require.Equal(t, val, *got.Value)
		require.Equal(t, "dedup_dismissed_groups", spy.args["GetUserPreference"], "key reached")
		_, err = (&Server{}).booksT7Deps("").Store.GetUserPreference("k")
		require.ErrorContains(t, err, "Server.store")
	})
	t.Run("ScanBookDuplicates", func(t *testing.T) {
		group := []database.Book{{ID: "book-a", Title: "Hush"}, {ID: "book-b", Title: "Hush"}}
		spy := &booksT7C2Spy{groups: [][]database.Book{group}}
		st := (&Server{store: spy}).booksT7Deps("").Store
		res, err := st.ScanBookDuplicates(t.Context(), nil, nil)
		require.NoError(t, err)
		require.Len(t, res.Groups, 1, "the hash group is reported")
		require.Contains(t, spy.called(), "GetDuplicateBooks", "store method reached")

		res, err = st.ScanBookDuplicates(t.Context(), map[string]bool{"book-a+book-b": true}, nil)
		require.NoError(t, err)
		require.Empty(t, res.Groups, "the dismissed group is dropped")

		_, err = (&Server{}).booksT7Deps("").Store.ScanBookDuplicates(t.Context(), nil, nil)
		require.ErrorContains(t, err, "Server.store")
	})
	t.Run("ScanSeriesDuplicates", func(t *testing.T) {
		spy := &booksT7C2Spy{}
		_, err := (&Server{store: spy}).booksT7Deps("").Store.ScanSeriesDuplicates(t.Context(), nil)
		require.Error(t, err)
		require.Equal(t, []string{"GetAllSeries"}, spy.called(), "store method reached")
		_, err = (&Server{}).booksT7Deps("").Store.ScanSeriesDuplicates(t.Context(), nil)
		require.ErrorContains(t, err, "Server.store")
	})
}

// Cell (ruling ii, keep today's behaviour): the direct-route kinds refuse params
// outside what their route sent, with a named error, and start HEAD's accepted set.
//   - series-scan: POST /series/duplicates/refresh sends none.
//   - series-dedup: POST /series/deduplicate sends {"detail":"series-deduplicate"}
//     and dry_run, which is the run's mode here (a dry_run key is refused at decode).
//   - series-merge: POST /series/merge sends keep_id, a non-empty merge_ids,
//     custom_name, honor_locks and the detail it builds from the two ids.
//
// book-scan has no direct route (POST /dedup/scan is retired), so it takes the
// raw routes' params as before.
// Mutants, each killed by the named FAIL: drop the series-scan check
// (TestBooksT7CatalogC2_ParamsAreTheRoutes/series-scan: "refused"); accept any
// series-dedup detail (".../series-dedup: refused"); accept an empty merge_ids
// (".../series-merge: refused"); refuse the route's own detail
// (".../series-merge: did not reach the core").
func TestBooksT7CatalogC2_ParamsAreTheRoutes(t *testing.T) {
	deps := t7TestDeps(t)
	deps.NewWriter = func(tasks.Writer) t7Writer { panic(t7ReachedCore{}) }
	s := &Server{}
	check := func(t *testing.T, d tasks.Definition, params string, wantStart bool) {
		t.Helper()
		reached, err := booksT7RunKindAs(t, d, tasks.TriggerManual, params)
		if wantStart {
			require.False(t, errors.Is(err, ErrT7ParamsOutsideRoute), "%s refused: %v", params, err)
			require.True(t, reached || err == nil, "%s did not reach the core: %v", params, err)
			return
		}
		require.Error(t, err, "%s refused", params)
		require.False(t, reached, "%s refused before the core", params)
	}
	checkRoute := func(t *testing.T, d tasks.Definition, params string) {
		t.Helper()
		reached, err := booksT7RunKindAs(t, d, tasks.TriggerManual, params)
		require.ErrorIs(t, err, ErrT7ParamsOutsideRoute, "%s refused", params)
		require.False(t, reached, "%s refused before the core", params)
	}

	t.Run("series-scan", func(t *testing.T) {
		d := s.seriesDedupScanNative(booksT7DepsWithStore(deps, booksT7C2ReachStore{}), nil)
		for _, ok := range []string{``, `{}`, `null`} {
			check(t, d, ok, true)
		}
		for _, bad := range []string{`{"force":true}`, `{"detail":"x"}`} {
			checkRoute(t, d, bad)
		}
	})
	t.Run("series-dedup", func(t *testing.T) {
		d := s.seriesDedupNative(deps, nil)
		for _, ok := range []string{``, `{}`, `{"detail":""}`, `{"detail":"series-deduplicate"}`} {
			check(t, d, ok, true)
		}
		for _, bad := range []string{`{"detail":"series-prune"}`, `{"threshold":1}`} {
			checkRoute(t, d, bad)
		}
		// dry_run is the run's mode, so the decode refuses it as a param.
		check(t, d, `{"dry_run":false}`, false)
	})
	t.Run("series-merge", func(t *testing.T) {
		d := s.seriesMergeNative(deps, nil)
		for _, ok := range []string{
			`{"keep_id":3,"merge_ids":[4,5]}`,
			`{"keep_id":3,"merge_ids":[4],"custom_name":"Gotham Central","honor_locks":false}`,
			`{"keep_id":3,"merge_ids":[4,5],"detail":"merge-series:keep=3,merge=[4 5]"}`,
			`{"keep_id":3,"merge_ids":[4],"detail":""}`,
		} {
			check(t, d, ok, true)
		}
		for _, bad := range []string{
			`{}`, ``, `{"merge_ids":[4]}`, `{"keep_id":3}`, `{"keep_id":3,"merge_ids":[]}`,
			`{"keep_id":3,"merge_ids":[4],"detail":"series-merge"}`,
			`{"keep_id":3,"merge_ids":[4,5],"detail":"merge-series:keep=3,merge=[4]"}`,
			`{"keep_id":3,"merge_ids":[4],"force":true}`,
		} {
			checkRoute(t, d, bad)
		}
	})
}

// Cell: the scans publish their groups to the server's cached duplicate lists, the
// lists the GET routes serve (book-scan: "book-dedup-scan"; series-scan:
// "series-duplicates", handlers/duplicates/handler.go:492); a server with no cache
// scans without one.
// Mutants, each killed by the named FAIL: leave Cache unset in seriesDedupScanNative
// (TestBooksT7CatalogC2_ScansPublishTheCachedLists/series-scan: "the cached list is
// set"); the same in bookDedupScanNative (".../book-scan: the cached list is set").
func TestBooksT7CatalogC2_ScansPublishTheCachedLists(t *testing.T) {
	deps := t7TestDeps(t)
	deps.Store = booksT7C2ScanStore{}
	for _, tc := range []struct {
		name, key string
		def       func(s *Server) tasks.Definition
	}{
		{"book-scan", "book-dedup-scan", func(s *Server) tasks.Definition { return s.bookDedupScanNative(deps, nil) }},
		{"series-scan", "series-duplicates", func(s *Server) tasks.Definition { return s.seriesDedupScanNative(deps, nil) }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			c := cache.New[gin.H]("books-t7-catalog-c2-"+tc.name, time.Hour)
			_, err := booksT7RunKindAs(t, tc.def(&Server{dedupCache: c}), tasks.TriggerManual, `{}`)
			require.NoError(t, err)
			got, ok := c.Get(tc.key)
			require.True(t, ok, "the cached list is set")
			require.NotNil(t, got)

			_, err = booksT7RunKindAs(t, tc.def(&Server{}), tasks.TriggerManual, `{}`)
			require.NoError(t, err, "a server with no cache scans without one")
		})
	}
}

// Cell: the cluster 2 kinds keep Start = books:edit, which HEAD's direct routes
// (series-scan, series-dedup, series-merge) admitted a caller on; book-scan has no
// direct route, and its raw routes' scan.trigger co-requirement is the open
// books:scan class held by the F6/F7 lead, not changed here.
// Mutant: change one Start (killed by FAIL TestBooksT7CatalogC2_StartIsUnchanged).
func TestBooksT7CatalogC2_StartIsUnchanged(t *testing.T) {
	for _, kind := range []tasks.Kind{booksT7BookScanKind, booksT7SeriesScanKind, booksT7SeriesDedupKind, booksT7SeriesMergeKind} {
		require.Equal(t, rbac.AllOf("books:edit"), tasks.CommonOf(mustKind(t, kind)).Perms.Start, "%s Start", kind)
	}
}

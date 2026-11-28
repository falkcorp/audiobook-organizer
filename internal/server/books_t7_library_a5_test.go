// file: internal/server/books_t7_library_a5_test.go
// version: 1.0.1
// guid: 6c1f8a37-2d95-4b40-8e73-a0d5b9c1e482
// last-edited: 2026-11-28

package server

import (
	"slices"
	"testing"

	"github.com/gin-gonic/gin"
	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const a5Kind tasks.Kind = "books.entities.series-rename"

// a5Store is the guard store with the series rename's four store calls recorded.
// The series reads back as "The Dark Knight Returns"; renameErr is what
// RenameSeriesIfCurrent answers, nil for a rename that lands.
type a5Store struct {
	a1GuardStore
	renameErr error
	changes   []*database.OperationChange
	marked    [][]string
}

func (s *a5Store) GetSeriesByID(id int) (*database.Series, error) {
	s.rec("GetSeriesByID", id)
	return &database.Series{ID: id, Name: "The Dark Knight Returns"}, nil
}

func (s *a5Store) RenameSeriesIfCurrent(id int, expect, name string) error {
	s.rec("RenameSeriesIfCurrent", id)
	return s.renameErr
}

func (s *a5Store) CreateOperationChange(c *database.OperationChange) error {
	s.rec("CreateOperationChange", c.OperationID)
	s.mu.Lock()
	s.changes = append(s.changes, c)
	s.mu.Unlock()
	return nil
}

func (s *a5Store) MarkOperationChangesReverted(op string, ids []string) error {
	s.rec("MarkOperationChangesReverted", op)
	s.mu.Lock()
	s.marked = append(s.marked, ids)
	s.mu.Unlock()
	return nil
}

// Cell: the door builds entities.series-rename once its five methods are built,
// enters no stub body for it, and refuses by field name a server missing a cache
// the cache drop needs.
// Mutants, each killed by the named FAIL: leave "RenameSeriesIfCurrent" out of
// booksT7Built (TestBooksT7A5_DoorBuildsTheKind: "the door leaves out"); drop
// seriesCache from InvalidateSeriesCaches' Needs entry (".../without the series
// cache: needs Server.seriesCache").
func TestBooksT7A5_DoorBuildsTheKind(t *testing.T) {
	s := a1Server(&a5Store{})
	before := booksT7StubEntries.Load()
	res, err := s.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	require.Contains(t, booksT7KindsOf(res.Defs), a5Kind, "the door leaves out %s", a5Kind)
	t.Run("without the series cache", func(t *testing.T) {
		s := a1Server(&a5Store{})
		s.seriesCache = nil
		_, err := s.BooksT7Kinds("books.library.scan", nil)
		requireDoorNeeds(t, err, a5Kind, "seriesCache")
	})
}

// Cell: the rows of the three gated methods are pinned by literal set, and the
// kind declares exactly their union. HEAD declared series alone: operations is the
// under-declaration (the undo row the op writes with CreateOperationChange and
// retires with MarkOperationChangesReverted). The rename writes no book row, so
// books is not declared.
// Mutants, each killed by the named FAIL: restore HEAD's Effects in
// seriesRenameNative (TestBooksT7A5_EffectsAreTheRows: "the kind declares the
// row"); map RenameSeriesIfCurrent to books in booksT7SeriesRenameLocalRows
// (".../the pinned set: RenameSeriesIfCurrent"); map CreateOperationChange to
// series in booksT7LibraryRowsA5 (".../the writer's row: CreateOperationChange").
func TestBooksT7A5_EffectsAreTheRows(t *testing.T) {
	rows := booksT7WriterRows()
	require.Equal(t, []string{"series"}, a4Pin(rows["RenameSeriesIfCurrent"]), "the writer's row: RenameSeriesIfCurrent")
	require.Equal(t, []string{"operations"}, a4Pin(rows["CreateOperationChange"]), "the writer's row: CreateOperationChange")
	require.Equal(t, []string{"operations"}, a4Pin(rows["MarkOperationChangesReverted"]), "the writer's row: MarkOperationChangesReverted")
	require.Equal(t, []string{"operations", "series"}, a4Pin(booksT7SeriesRenameRow()), "the pinned set: the kind")
	defs := a1Defs(a1Server(&a5Store{}))
	require.ElementsMatch(t, t7Res(ops.ResSeries, ops.ResOperations), tasks.CommonOf(defs[a5Kind]).Effects.WriteSet(), "the kind declares the row")
}

// Cell: each gated method is one gated write stamped with its whole row. Inside
// the kind's Effects it reaches the store method of the same name; a kind that
// does not declare the row is refused before it; a preview run is refused before it.
// Mutants, each killed by the named FAIL: drop the gate from RenameSeriesIfCurrent
// (TestBooksT7A5_GatedMethods/RenameSeriesIfCurrent/outside_effects: "refused
// before"); drop it from CreateOperationChange (".../CreateOperationChange/preview:
// refused before"); call CreateOperationChange's store method from
// MarkOperationChangesReverted (".../MarkOperationChangesReverted/live: store
// method reached").
func TestBooksT7A5_GatedMethods(t *testing.T) {
	for _, tc := range []struct {
		method string
		call   func(w t7Writer) error
		row    []string
	}{
		{"RenameSeriesIfCurrent", func(w t7Writer) error {
			return w.RenameSeriesIfCurrent(7, "The Dark Knight Returns", "Batman: Year One")
		}, []string{"series"}},
		{"CreateOperationChange", func(w t7Writer) error {
			return w.CreateOperationChange(&database.OperationChange{ID: "c1", OperationID: "op-1", ChangeType: "series_rename"})
		}, []string{"operations"}},
		{"MarkOperationChangesReverted", func(w t7Writer) error { return w.MarkOperationChangesReverted("op-1", []string{"c1"}) }, []string{"operations"}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			run := func(mode tasks.Mode, effects tasks.Kind) (*writertest.Writer, *a5Store, error) {
				g := &a5Store{}
				s := a1Server(g)
				fence := writertest.ForSet(a5Kind, tasks.CommonOf(a1Defs(s)[effects]).Effects.WriteSet(), mode)
				return fence, g, tc.call(s.booksT7Deps("").NewWriter(fence))
			}
			t.Run("live", func(t *testing.T) {
				fence, g, err := run(tasks.ModeLive, a5Kind)
				require.NoError(t, err)
				require.Equal(t, []string{tc.method}, g.called(), "store method reached")
				require.NoError(t, fence.RequireClean(), "the kind's Effects refuse the stamp")
				require.Len(t, fence.Writes(), 1, "one gated write for the call")
				var got []string
				for _, r := range fence.Writes()[0].Resources {
					got = append(got, r.Kind)
				}
				slices.Sort(got)
				require.Equal(t, tc.row, got, "the stamp is the whole row")
			})
			t.Run("outside effects", func(t *testing.T) {
				_, g, err := run(tasks.ModeLive, "books.diagnostics.ai-analyze")
				require.ErrorIs(t, err, tasks.ErrOutsideEffects)
				require.Empty(t, g.called(), "refused before the store")
			})
			t.Run("preview", func(t *testing.T) {
				_, g, err := run(tasks.ModePreview, a5Kind)
				require.ErrorIs(t, err, tasks.ErrPreview)
				require.Empty(t, g.called(), "refused before the store")
			})
		})
	}
}

// Cell: the series read reaches the store's GetSeriesByID with its argument and
// returns its answer; the cache drop drops both caches it names; a method called
// on a server without its store is refused by name and stamps nothing.
// Mutants, each killed by the named FAIL: drop the dedup drop from
// invalidateSeriesCaches' use (make InvalidateSeriesCaches a no-op:
// TestBooksT7A5_StoreAndCaches/InvalidateSeriesCaches: "series list cache
// dropped"); write the journal row with the store's CreateOperationChange
// instead of database.RecordOperationChange (".../an unclassified change type: the
// checked journal path refuses it"); drop the need() check of GetSeriesByID (".../refusals/GetSeriesByID:
// a nil-pointer panic").
func TestBooksT7A5_StoreAndCaches(t *testing.T) {
	t.Run("GetSeriesByID", func(t *testing.T) {
		g := &a5Store{}
		got, err := a1Server(g).booksT7Deps("").Store.GetSeriesByID(7)
		require.NoError(t, err)
		require.Equal(t, 7, got.ID)
		require.Equal(t, "The Dark Knight Returns", got.Name)
		require.Equal(t, []string{"GetSeriesByID"}, g.called())
	})
	t.Run("InvalidateSeriesCaches", func(t *testing.T) {
		s := a1Server(&a5Store{})
		s.dedupCache.Set("series-duplicates", gin.H{"k": "v"})
		s.seriesCache.Set("page-1", &audiobookspkg.SeriesWithCountsResponse{})
		s.booksT7Deps("").NewWriter(writertest.ForSet(a5Kind, nil, tasks.ModeLive)).InvalidateSeriesCaches()
		_, dedup := s.dedupCache.Get("series-duplicates")
		_, series := s.seriesCache.Get("page-1")
		require.False(t, dedup, "series-duplicates dropped")
		require.False(t, series, "series list cache dropped")
	})
	t.Run("an unclassified change type", func(t *testing.T) {
		g := &a5Store{}
		w := a1Server(g).booksT7Deps("").NewWriter(writertest.ForSet(a5Kind, t7Res(booksT7SeriesRenameRow()...), tasks.ModeLive))
		err := w.CreateOperationChange(&database.OperationChange{ID: "c1", OperationID: "op-1", ChangeType: "no_such_change_type"})
		require.ErrorIs(t, err, database.ErrUnclassifiedChangeType, "the checked journal path refuses it")
		require.Empty(t, g.changes, "no row was stored")
	})
	t.Run("refusals", func(t *testing.T) {
		fence := writertest.ForSet(a5Kind, nil, tasks.ModeLive)
		deps := (&Server{}).booksT7Deps("")
		w := deps.NewWriter(fence)
		_, err := deps.Store.GetSeriesByID(7)
		require.ErrorContains(t, err, "needs Server.store")
		require.ErrorContains(t, w.RenameSeriesIfCurrent(7, "a", "b"), "needs Server.store")
		require.ErrorContains(t, w.CreateOperationChange(&database.OperationChange{}), "needs Server.store")
		require.ErrorContains(t, w.MarkOperationChangesReverted("op-1", nil), "needs Server.store")
		require.Empty(t, fence.Writes(), "no write was stamped")
	})
}

// Cell: the kind run end to end over the guard store, live, as the flip runs it.
// A rename that lands journals one undo row under the run id, then renames, and
// drops the caches; a series renamed by another writer in between retires its
// undo row and retries to the attempt limit. No M4 family is written either way.
// Mutants, each killed by the named FAIL: have MarkOperationChangesReverted
// return nil without retiring (TestBooksT7A5_RunsTheRename/renamed_since: "every
// attempt retires its row"); have RenameSeriesIfCurrent call store.CreateOperation
// before its gated write (".../lands: retired-family writes").
func TestBooksT7A5_RunsTheRename(t *testing.T) {
	const params = `{"series_id":7,"name":"Batman: Year One"}`
	t.Run("lands", func(t *testing.T) {
		g := &a5Store{}
		s := a1Server(g)
		s.seriesCache.Set("page-1", &audiobookspkg.SeriesWithCountsResponse{})
		def := a1Defs(s)[a5Kind]
		fence := a1Fence(def, tasks.ModeLive)
		require.NoError(t, a1RunKind(t, def, fence, params))
		require.Equal(t, []string{"GetSeriesByID", "CreateOperationChange", "RenameSeriesIfCurrent"}, g.called(), "journal row before the rename")
		require.Len(t, g.changes, 1)
		require.Equal(t, "series_rename", g.changes[0].ChangeType)
		require.Equal(t, "The Dark Knight Returns", g.changes[0].OldValue)
		require.Equal(t, "Batman: Year One", g.changes[0].NewValue)
		require.NoError(t, fence.RequireClean())
		require.Empty(t, g.retiredCalls(), "retired-family writes")
		_, cached := s.seriesCache.Get("page-1")
		require.False(t, cached, "the series list cache is dropped after a rename that landed")
	})
	t.Run("renamed since", func(t *testing.T) {
		g := &a5Store{renameErr: database.ErrRenameSeriesRenamedSince}
		s := a1Server(g)
		def := a1Defs(s)[a5Kind]
		fence := a1Fence(def, tasks.ModeLive)
		err := a1RunKind(t, def, fence, params)
		require.ErrorContains(t, err, "kept being renamed by another writer")
		require.Len(t, g.changes, seriesRenameMaxAttempts)
		require.Len(t, g.marked, seriesRenameMaxAttempts, "every attempt retires its row")
		require.NoError(t, fence.RequireClean())
		require.Empty(t, g.retiredCalls(), "retired-family writes")
	})
}

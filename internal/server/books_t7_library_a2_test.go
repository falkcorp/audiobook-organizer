// file: internal/server/books_t7_library_a2_test.go
// version: 1.0.0
// guid: 9d41c6a8-2e57-4b13-8f70-c5a1e3b94d02
// last-edited: 2026-11-28

package server

import (
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/internal/transcode"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

// a2GuardStore is the guard store with the three store calls the cluster's
// HEAD implementations reach first that a bare spy would panic on: the version
// record's row creation (it fails, so the record takes its in-place fallback and
// returns), the trash listing, and the book listing a diagnostics read pages.
type a2GuardStore struct{ a1GuardStore }

func (s *a2GuardStore) CreateBook(*database.Book) (*database.Book, error) {
	s.rec("CreateBook", nil)
	return nil, errors.New("CreateBook")
}

func (s *a2GuardStore) ListSoftDeletedBooks(int, int, *time.Time) ([]database.Book, error) {
	s.rec("ListSoftDeletedBooks", nil)
	return nil, nil
}

func (s *a2GuardStore) ScanPrefix(string) ([]database.KVPair, error) {
	s.rec("ScanPrefix", nil)
	return nil, nil
}

func (s *a2GuardStore) GetRaw(string) ([]byte, error) {
	s.rec("GetRaw", nil)
	return nil, nil
}

// a2Server is a Server over the guard store with the services the cluster's
// kinds need: the audiobook service and the diagnostics service.
func a2Server(t *testing.T, g *a2GuardStore) *Server {
	t.Helper()
	return a1Server(g)
}

var a2Kinds = []tasks.Kind{
	"books.library.transcode", "books.library.purge-soft-deleted", "books.diagnostics.ai-analyze",
}

// Cell: the door builds the cluster's three kinds once their methods are built,
// enters no stub body for them, and refuses by field name a server missing the
// service a kind's method needs.
// Mutants, each killed by the named FAIL: leave "RunPurgePreview" out of
// booksT7Built (TestBooksT7A2_DoorBuildsTheCluster: "the door leaves out");
// drop audiobookService from RunPurge's Needs entry (".../without the audiobook
// service: needs Server.audiobookService").
func TestBooksT7A2_DoorBuildsTheCluster(t *testing.T) {
	s := a2Server(t, &a2GuardStore{})
	before := booksT7StubEntries.Load()
	res, err := s.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	got := booksT7KindsOf(res.Defs)
	for _, k := range a2Kinds {
		require.Contains(t, got, k, "the door leaves out %s", k)
	}
	t.Run("without the audiobook service", func(t *testing.T) {
		s := a2Server(t, &a2GuardStore{})
		s.audiobookService = nil
		_, err := s.BooksT7Kinds("books.library.scan", nil)
		require.ErrorContains(t, err, "needs Server.audiobookService")
	})
}

// Cell: the rows of the cluster's gated methods are pinned, and each kind
// declares exactly the rows of its gated calls. HEAD declared library.transcode
// as books, book_files and files: indexes and metadata_cache are
// under-declarations (CreateBook and ModifyBook), and the files row is only the
// transcode's output. It declared library.purge-soft-deleted as books
// alone: the purge also deletes authors, field states, embeddings, external ids
// and user state rows, moves sync identity, and removes files.
// Mutants, each killed by the named FAIL: restore HEAD's purge Effects
// (TestBooksT7A2_EffectsAreTheRows/books.library.purge-soft-deleted: "declares
// the row"); map RecordVersion to booksT7TranscodeRow in booksT7LibraryRowsA2
// (".../the writer's row: RecordVersion"); drop CreateBookFile from
// booksT7RecordVersionRow (".../the pinned set: RecordVersion").
func TestBooksT7A2_EffectsAreTheRows(t *testing.T) {
	defs := a1Defs(a2Server(t, &a2GuardStore{}))
	pin := func(rs []ops.Resource) []string {
		var out []string
		for _, r := range rs {
			out = append(out, string(r))
		}
		slices.Sort(out)
		return out
	}
	require.Equal(t, []string{"files"}, pin(booksT7TranscodeRow()), "the pinned set: Transcode")
	require.Equal(t, []string{"book_files", "books", "indexes", "metadata_cache"}, pin(booksT7RecordVersionRow()), "the pinned set: RecordVersion")
	require.Equal(t, []string{"authors", "books", "embeddings", "external_ids", "field_states", "files", "indexes", "metadata_cache", "sync_identity", "user_state"}, pin(booksT7PurgeRow()), "the pinned set: RunPurge")
	for kind, want := range map[tasks.Kind][]ops.Resource{
		"books.library.transcode":          append(booksT7TranscodeRow(), booksT7RecordVersionRow()...),
		"books.library.purge-soft-deleted": booksT7PurgeRow(),
		"books.diagnostics.ai-analyze":     nil,
	} {
		t.Run(string(kind), func(t *testing.T) {
			require.ElementsMatch(t, t7Res(want...), tasks.CommonOf(defs[kind]).Effects.WriteSet(), "declares the row")
		})
	}
	rows := booksT7WriterRows()
	for m, want := range booksT7LibraryRowsA2() {
		require.Equal(t, want, rows[m], "%s: the writer's row", m)
	}
	// The writer's table entry for each method is the row of its own call, pinned
	// by literal set (the loop above compares the table with its own source).
	require.Equal(t, []string{"files"}, pin(rows["Transcode"]), "the writer's row: Transcode")
	require.Equal(t, []string{"book_files", "books", "indexes", "metadata_cache"}, pin(rows["RecordVersion"]), "the writer's row: RecordVersion")
	require.Equal(t, pin(booksT7PurgeRow()), pin(rows["RunPurge"]), "the writer's row: RunPurge")
}

// a2Reached runs call and reports whether HEAD's implementation was reached.
// The guard store embeds a nil store, so a store method it does not override
// panics; a panic is therefore proof that HEAD's body ran and touched the store,
// which is what a gate-refused call never does. A refusal is returned as the
// error, never a panic.
func a2Reached(call func() error) (reached bool, err error) {
	defer func() {
		if r := recover(); r != nil {
			reached, err = true, nil
		}
	}()
	err = call()
	return err == nil || (!errors.Is(err, tasks.ErrOutsideEffects) && !errors.Is(err, tasks.ErrPreview)), err
}

// Cell: each gated method of the cluster is one gated write of its row, and the
// kind's own Effects admit it: inside Effects it reaches HEAD's call; a kind
// that does not declare the row is refused before the call; a preview run is
// refused before it.
// Mutants, each killed by the named FAIL: drop the gate from Transcode
// (TestBooksT7A2_GatedMethods/Transcode/outside_effects: "refused
// before"); gate RecordVersion with ResFiles ("RecordVersion/live: the kind's
// Effects refuse the stamp"); drop the gate from RunPurge
// (".../RunPurge/preview: refused before").
func TestBooksT7A2_GatedMethods(t *testing.T) {
	book := &database.Book{ID: "book-year-one", Title: "Batman: Year One"}
	for _, tc := range []struct {
		method string
		kind   tasks.Kind
		call   func(w t7Writer) error
	}{
		{"Transcode", "books.library.transcode", func(w t7Writer) error {
			_, err := w.Transcode(t.Context(), transcode.TranscodeOpts{BookID: "book-year-one"}, nil)
			return err
		}},
		{"RecordVersion", "books.library.transcode", func(w t7Writer) error {
			_, _, err := w.RecordVersion(t.Context(), book, "/nonexistent/year-one.m4b", 64, "", func(string, string) {})
			return err
		}},
		{"RunPurge", "books.library.purge-soft-deleted", func(w t7Writer) error {
			_, err := w.RunPurge(t.Context(), audiobooks.PurgeOptions{})
			return err
		}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			run := func(mode tasks.Mode, effects tasks.Kind) (*writertest.Writer, bool, error) {
				g := &a2GuardStore{}
				s := a2Server(t, g)
				defs := a1Defs(s)
				fence := writertest.ForSet(tc.kind, tasks.CommonOf(defs[effects]).Effects.WriteSet(), mode)
				w := s.booksT7Deps("").NewWriter(fence)
				reached, err := a2Reached(func() error { return tc.call(w) })
				return fence, reached, err
			}
			t.Run("live", func(t *testing.T) {
				fence, reached, err := run(tasks.ModeLive, tc.kind)
				require.True(t, reached, "HEAD's implementation was reached: %v", err)
				require.NoError(t, fence.RequireClean(), "the kind's Effects refuse the stamp")
				require.Len(t, fence.Writes(), 1, "one gated write for the call")
			})
			t.Run("outside effects", func(t *testing.T) {
				_, reached, err := run(tasks.ModeLive, "books.diagnostics.ai-analyze")
				require.ErrorIs(t, err, tasks.ErrOutsideEffects)
				require.False(t, reached, "refused before HEAD's implementation")
			})
			t.Run("preview", func(t *testing.T) {
				_, reached, err := run(tasks.ModePreview, tc.kind)
				require.ErrorIs(t, err, tasks.ErrPreview)
				require.False(t, reached, "refused before HEAD's implementation")
			})
		})
	}
}

// Cell: each store-view method of the cluster reaches the store method of the
// same name its HEAD implementation reads, writes nothing, and a server missing
// the service it needs is refused by field name.
// Mutants, each killed by the named FAIL: make CollectDiagnosticsBooks read
// through GetAllBooks instead of GetAllBooksCore (TestBooksT7A2_StoreViews/
// CollectDiagnosticsBooks: "store method reached"); make RunPurgePreview call
// RunPurge (".../RunPurgePreview: no write"; the live purge asks the store for the
// trash and the spy would see a DeleteBook, a SetRaw or a Delete).
func TestBooksT7A2_StoreViews(t *testing.T) {
	t.Run("CollectDiagnosticsBooks", func(t *testing.T) {
		g := &a2GuardStore{}
		s := a2Server(t, g)
		_, err := s.booksT7Deps("").Store.CollectDiagnosticsBooks()
		require.ErrorContains(t, err, "GetAllBooksCore")
		require.Contains(t, g.called(), "GetAllBooksCore", "store method reached")
		require.Empty(t, g.retiredCalls())
	})
	t.Run("RunPurgePreview", func(t *testing.T) {
		g := &a2GuardStore{}
		s := a2Server(t, g)
		_, reached, _ := func() (*audiobooks.PurgeResult, bool, error) {
			var res *audiobooks.PurgeResult
			r, err := a2Reached(func() error {
				var e error
				res, e = s.booksT7Deps("").Store.RunPurgePreview(t.Context(), audiobooks.PurgeOptions{})
				return e
			})
			return res, r, err
		}()
		require.True(t, reached, "HEAD's RunPurge(DryRun) was reached")
		for _, w := range []string{"DeleteBook", "UpdateBook", "ModifyBook", "SetRaw", "DeleteRaw", "DeleteExternalIDsForBook"} {
			require.NotContains(t, g.called(), w, "no write")
		}
	})
	t.Run("without the service", func(t *testing.T) {
		s := a2Server(t, &a2GuardStore{})
		s.audiobookService = nil
		_, err := s.booksT7Deps("").Store.RunPurgePreview(t.Context(), audiobooks.PurgeOptions{})
		require.ErrorContains(t, err, "Server.audiobookService")
		s = a2Server(t, &a2GuardStore{})
		s.diagnosticsService = nil
		_, err = s.booksT7Deps("").Store.CollectDiagnosticsBooks()
		require.ErrorContains(t, err, "Server.diagnosticsService")
	})
}

// Cell: under the tasks flip the M4 source families are retired, and a kind's
// run must not write one. Each of the cluster's kinds runs live over the guard
// store, which records every store method that writes a retired family, and
// none is called. The transcode and the purge each reach the store.
// Mutant, killed by the named FAIL: have the Transcode adapter method call
// store.AddOperationLog before its gated write (TestBooksT7A2_FlipOn_
// NoRetiredFamilyWrite/books.library.transcode: "retired-family writes").
func TestBooksT7A2_FlipOn_NoRetiredFamilyWrite(t *testing.T) {
	for _, tc := range []struct {
		kind   tasks.Kind
		params string
		// reads is false for the purge and the diagnostics runs: the purge is
		// refused at its library-root check (no root_dir in the test), and the
		// diagnostics run with OpenAI batch submission off, each before any store
		// read, so their guard is a watch on a path that writes nothing today (as
		// the AI parse's is).
		reads bool
	}{
		{"books.library.transcode", `{"book_id":"book-year-one"}`, true},
		{"books.library.purge-soft-deleted", `{"trashed_before":"2026-11-27T00:00:00Z","delete_files":true}`, false},
		{"books.diagnostics.ai-analyze", ``, false},
	} {
		t.Run(string(tc.kind), func(t *testing.T) {
			g := &a2GuardStore{}
			def := a1Defs(a2Server(t, g))[tc.kind]
			require.NotNil(t, def)
			var err error
			reached, _ := a2Reached(func() error {
				err = a1RunKind(t, def, a1Fence(def, tasks.ModeLive), tc.params)
				return err
			})
			t.Logf("%s ended with: %v (reached=%v)", tc.kind, err, reached)
			require.Empty(t, g.retiredCalls(), "retired-family writes")
			if tc.reads {
				require.NotEmpty(t, g.called(), "the kind reached the store, so the guard watched something")
			}
		})
	}
}

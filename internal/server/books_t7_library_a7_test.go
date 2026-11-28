// file: internal/server/books_t7_library_a7_test.go
// version: 1.0.0
// guid: 9d3a5e71-4b08-4c26-a7f1-c8e2b6094d35
// last-edited: 2026-11-28

package server

import (
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const a7Kind tasks.Kind = "books.entities.author-reclassify"

// a7Store is a small stateful store for the reclassify: author 5 (Selina Kyle) is
// the only author of one book, there is no narrator of her name yet, and the
// Unknown Author placeholder is author 9. It records every call in order. A
// store call it does not model panics through the nil embedded interface, which
// a cell reports as a failure.
type a7Store struct {
	a1GuardStore
	mu2      sync.Mutex
	linked   bool
	changes  []string
	order    []string
	narrator *database.Narrator
}

func newA7Store() *a7Store { return &a7Store{linked: true} }

func (s *a7Store) step(m string) {
	s.mu2.Lock()
	s.order = append(s.order, m)
	s.mu2.Unlock()
	s.rec(m, nil)
}

func (s *a7Store) GetAuthorByID(id int) (*database.Author, error) {
	s.step("GetAuthorByID")
	switch id {
	case 5:
		return &database.Author{ID: 5, Name: "Selina Kyle"}, nil
	case 9:
		return &database.Author{ID: 9, Name: database.UnknownAuthorName}, nil
	}
	return nil, nil
}

func (s *a7Store) GetAuthorByName(name string) (*database.Author, error) {
	s.step("GetAuthorByName")
	if name == database.UnknownAuthorName {
		return &database.Author{ID: 9, Name: name}, nil
	}
	return &database.Author{ID: 5, Name: name}, nil
}

func (s *a7Store) GetNarratorByName(string) (*database.Narrator, error) {
	s.step("GetNarratorByName")
	return s.narrator, nil
}

func (s *a7Store) CreateNarrator(name string) (*database.Narrator, error) {
	s.step("CreateNarrator")
	s.narrator = &database.Narrator{ID: 11, Name: name}
	return s.narrator, nil
}

func (s *a7Store) GetBooksByAuthorIDForRelinkCore(int) ([]database.BookCore, error) {
	s.step("GetBooksByAuthorIDForRelinkCore")
	if !s.linked {
		return nil, nil
	}
	five := 5
	return []database.BookCore{{ID: "book-year-one", AuthorID: &five}}, nil
}

func (s *a7Store) GetBookAuthors(string) ([]database.BookAuthor, error) {
	s.step("GetBookAuthors")
	return []database.BookAuthor{{BookID: "book-year-one", AuthorID: 5, Role: "author"}}, nil
}

func (s *a7Store) GetBookNarrators(string) ([]database.BookNarrator, error) {
	s.step("GetBookNarrators")
	return nil, nil
}

func (s *a7Store) GetAuthorAliases(int) ([]database.AuthorAlias, error) {
	s.step("GetAuthorAliases")
	return []database.AuthorAlias{{ID: 21, AuthorID: 5, AliasName: "Catwoman", AliasType: "pen_name"}}, nil
}

func (s *a7Store) SetBookAuthors(string, []database.BookAuthor) error {
	s.step("SetBookAuthors")
	s.linked = false
	return nil
}

func (s *a7Store) SetBookNarrators(string, []database.BookNarrator) error {
	s.step("SetBookNarrators")
	return nil
}

func (s *a7Store) ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error) {
	s.step("ModifyBook")
	five := 5
	b := &database.Book{ID: id, AuthorID: &five}
	return b, fn(b)
}

func (s *a7Store) CreateOperationChange(c *database.OperationChange) error {
	s.step("CreateOperationChange")
	s.changes = append(s.changes, c.ChangeType+"@"+c.OperationID)
	return nil
}

func (s *a7Store) DeleteAuthor(int) error {
	s.step("DeleteAuthor")
	return nil
}

func a7Writer(t *testing.T, s *Server, mode tasks.Mode, effects tasks.Kind) (t7Writer, *writertest.Writer) {
	t.Helper()
	fence := writertest.ForSet(a7Kind, tasks.CommonOf(a1Defs(s)[effects]).Effects.WriteSet(), mode)
	return s.booksT7Deps("").NewWriter(fence), fence
}

// Cell: the door builds entities.author-reclassify once its methods are built,
// enters no stub body for it, and refuses it by field name when the server has no
// authors cache (the cache drop reads it).
// Mutants, each killed by the named FAIL: leave "DeleteAuthor" out of booksT7Built
// (TestBooksT7A7_DoorBuildsTheKind: "the door leaves out"); drop authorsCache from
// InvalidateAuthorCaches's Needs entry is already pinned by the reach table, so the
// mutant is to remove the Needs entry of DeleteAuthor (".../a server with no
// store: needs Server.store").
func TestBooksT7A7_DoorBuildsTheKind(t *testing.T) {
	s := a1Server(newA7Store())
	before := booksT7StubEntries.Load()
	res, err := s.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	require.Contains(t, booksT7KindsOf(res.Defs), a7Kind, "the door leaves out %s", a7Kind)

	t.Run("a server with no authors cache", func(t *testing.T) {
		s := a1Server(newA7Store())
		s.authorsCache = nil
		_, err := s.BooksT7Kinds("books.library.scan", nil)
		requireDoorNeeds(t, err, a7Kind, "authorsCache")
	})
	t.Run("a server with no store", func(t *testing.T) {
		s := a1Server(newA7Store())
		s.store = nil
		_, err := s.BooksT7Kinds("books.library.scan", nil)
		requireDoorNeeds(t, err, a7Kind, "store")
	})
}

// Cell: the call map lists what the core reaches through its journal, which the
// SSA walk of TestBooksT7Reaches_MatchTheCores cannot see (the journal's store is
// a struct field, not an interface parameter): the undo row's writer and the
// alias read the delete's row needs.
// Mutants, each killed by the named FAIL: drop "GetAuthorAliases" from the kind's
// row in booksT7Reaches (TestBooksT7A7_ReachNamesTheJournalMethods: "journal
// method"); drop "CreateOperationChange" (same FAIL).
func TestBooksT7A7_ReachNamesTheJournalMethods(t *testing.T) {
	for _, m := range []string{"GetAuthorAliases", "CreateOperationChange"} {
		require.Contains(t, booksT7Reaches[a7Kind], m, "journal method")
	}
}

// Cell: the five gated rows are pinned by literal set, and the kind declares the
// union of them plus CreateAuthor's and the journal's. HEAD declared books,
// authors and operations: indexes and metadata_cache are under-declarations (the
// primary repoint and the author delete).
// Mutants, each killed by the named FAIL: restore HEAD's Effects in
// authorReclassifyNative (TestBooksT7A7_EffectsAreTheRows: "the kind declares the
// row"); map SetBookNarrators to authors in booksT7AuthorReclassifyRows ("... the
// writer's row: SetBookNarrators"); drop DeleteAuthor from the row union ("... the
// pinned set: the kind").
func TestBooksT7A7_EffectsAreTheRows(t *testing.T) {
	rows := booksT7WriterRows()
	require.Equal(t, []string{"books"}, a4Pin(rows["CreateNarrator"]), "the writer's row: CreateNarrator")
	require.Equal(t, []string{"books"}, a4Pin(rows["SetBookNarrators"]), "the writer's row: SetBookNarrators")
	require.Equal(t, []string{"authors"}, a4Pin(rows["SetBookAuthors"]), "the writer's row: SetBookAuthors")
	require.Equal(t, []string{"books", "indexes", "metadata_cache"}, a4Pin(rows["ModifyBook"]), "the writer's row: ModifyBook")
	require.Equal(t, []string{"authors", "books", "indexes", "metadata_cache"}, a4Pin(rows["DeleteAuthor"]), "the writer's row: DeleteAuthor")
	all := []string{"authors", "books", "indexes", "metadata_cache", "operations"}
	require.Equal(t, all, a4Pin(booksT7AuthorReclassifyRow()), "the pinned set: the kind")
	defs := a1Defs(a1Server(newA7Store()))
	require.ElementsMatch(t, t7Res(booksT7AuthorReclassifyRow()...), tasks.CommonOf(defs[a7Kind]).Effects.WriteSet(), "the kind declares the row")
	for _, head := range []ops.Resource{ops.ResBooks, ops.ResAuthors, ops.ResOperations} {
		require.Contains(t, a4Pin(booksT7AuthorReclassifyRow()), string(head), "HEAD's %s stays declared", head)
	}
}

// Cell: each of the five reads reaches the store method of the same name with its
// own argument and returns that method's answer; a server with no store refuses by
// name.
// Mutants, each killed by the named FAIL: GetBookNarrators calls GetBookAuthors
// (TestBooksT7A7_Reads/GetBookNarrators: "store method reached"); drop the need()
// check from GetAuthorAliases (".../no store: a nil-pointer panic").
func TestBooksT7A7_Reads(t *testing.T) {
	g := newA7Store()
	deps := a1Server(g).booksT7Deps("")
	al, err := deps.Store.GetAuthorAliases(5)
	require.NoError(t, err)
	require.Equal(t, "Catwoman", al[0].AliasName)
	_, err = deps.Store.GetBookNarrators("book-year-one")
	require.NoError(t, err)
	books, err := deps.Store.GetBooksByAuthorIDForRelinkCore(5)
	require.NoError(t, err)
	require.Equal(t, "book-year-one", books[0].ID)
	_, err = deps.Store.GetNarratorByName("Selina Kyle")
	require.NoError(t, err)
	for _, m := range []string{"GetAuthorAliases", "GetBookNarrators", "GetBooksByAuthorIDForRelinkCore", "GetNarratorByName"} {
		require.Contains(t, g.called(), m, "store method reached")
	}
	none := (&Server{}).booksT7Deps("").Store
	_, err = none.GetAuthorAliases(5)
	require.ErrorContains(t, err, "needs Server.store")
	_, err = none.GetBookNarrators("x")
	require.ErrorContains(t, err, "needs Server.store")
	_, err = none.GetBooksByAuthorIDForRelinkCore(5)
	require.ErrorContains(t, err, "needs Server.store")
	_, err = none.GetNarratorByName("x")
	require.ErrorContains(t, err, "needs Server.store")
}

// Cell: each gated method is one gated write stamped with its whole row. Inside
// the kind's Effects it reaches the store method of the same name; a kind that does
// not declare the row is refused before it; a preview run is refused before it.
// Mutants, each killed by the named FAIL: drop the gate from DeleteAuthor
// (TestBooksT7A7_GatedMethods/DeleteAuthor/outside_effects: "refused before");
// drop it from ModifyBook (".../ModifyBook/preview: refused before"); stamp
// SetBookAuthors with books' row (".../SetBookAuthors/live: the stamp is the whole
// row"); call SetBookAuthors's neighbour SetBookNarrators from SetBookAuthors
// (".../SetBookAuthors/live: store method reached").
func TestBooksT7A7_GatedMethods(t *testing.T) {
	for _, tc := range []struct {
		method string
		call   func(w t7Writer) error
		row    []string
	}{
		{"CreateNarrator", func(w t7Writer) error { _, err := w.CreateNarrator("Selina Kyle"); return err }, []string{"books"}},
		{"DeleteAuthor", func(w t7Writer) error { return w.DeleteAuthor(5) }, []string{"authors", "books", "indexes", "metadata_cache"}},
		{"ModifyBook", func(w t7Writer) error {
			_, err := w.ModifyBook("book-year-one", func(*database.Book) error { return nil })
			return err
		}, []string{"books", "indexes", "metadata_cache"}},
		{"SetBookAuthors", func(w t7Writer) error { return w.SetBookAuthors("book-year-one", nil) }, []string{"authors"}},
		{"SetBookNarrators", func(w t7Writer) error { return w.SetBookNarrators("book-year-one", nil) }, []string{"books"}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			run := func(mode tasks.Mode, effects tasks.Kind) (*writertest.Writer, *a7Store, error) {
				g := newA7Store()
				w, fence := a7Writer(t, a1Server(g), mode, effects)
				return fence, g, tc.call(w)
			}
			t.Run("live", func(t *testing.T) {
				fence, g, err := run(tasks.ModeLive, a7Kind)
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
			for name, c := range map[string]struct {
				mode    tasks.Mode
				effects tasks.Kind
				want    error
			}{
				"outside effects": {tasks.ModeLive, "books.diagnostics.ai-analyze", tasks.ErrOutsideEffects},
				"preview":         {tasks.ModePreview, a7Kind, tasks.ErrPreview},
			} {
				t.Run(name, func(t *testing.T) {
					_, g, err := run(c.mode, c.effects)
					require.ErrorIs(t, err, c.want)
					require.Empty(t, g.called(), "refused before HEAD's call")
				})
			}
		})
	}
}

// Cell: a writer on a server without its store is refused by name for each of the
// five writes and stamps nothing; the cache drop reaches both caches and none is
// stamped.
// Mutants, each killed by the named FAIL: drop the need() check from DeleteAuthor
// (TestBooksT7A7_NeedsAndCaches: a nil-pointer panic); make InvalidateAuthorCaches
// drop only the dedup cache (".../the authors cache was dropped").
func TestBooksT7A7_NeedsAndCaches(t *testing.T) {
	fence := writertest.ForSet(a7Kind, nil, tasks.ModeLive)
	w := (&Server{}).booksT7Deps("").NewWriter(fence)
	_, err := w.CreateNarrator("x")
	require.ErrorContains(t, err, "needs Server.store")
	require.ErrorContains(t, w.DeleteAuthor(5), "needs Server.store")
	_, err = w.ModifyBook("b", func(*database.Book) error { return nil })
	require.ErrorContains(t, err, "needs Server.store")
	require.ErrorContains(t, w.SetBookAuthors("b", nil), "needs Server.store")
	require.ErrorContains(t, w.SetBookNarrators("b", nil), "needs Server.store")
	require.Empty(t, fence.Writes(), "no write was stamped")

	s := a1Server(newA7Store())
	s.dedupCache.Set("author-duplicates", map[string]any{"k": 1})
	s.authorsCache.Set("authors", nil)
	s.booksT7Deps("").NewWriter(writertest.ForSet(a7Kind, nil, tasks.ModeLive)).InvalidateAuthorCaches()
	_, hit := s.dedupCache.Get("author-duplicates")
	require.False(t, hit, "the dedup cache was dropped")
	_, hit = s.authorsCache.Get("authors")
	require.False(t, hit, "the authors cache was dropped")
}

// Cell: the kind run end to end over the stateful store, live, as the flip runs
// it: the narrator is created, the book's credit moves through the journal, the
// author is deleted last, every stamp is inside the kind's Effects, both journal
// rows are written under the run's id, and no M4 family is written.
// Mutants, each killed by the named FAIL: leave CreateOperationChange built but
// ungated in a5 (the a5 cell, not this one); drop "GetAuthorAliases" from the
// built table (TestBooksT7A7_RunsTheReclassify: the delete's undo row is never
// written, "journal rows"); call AddOperationLog from the adapter's DeleteAuthor
// ("retired-family writes").
func TestBooksT7A7_RunsTheReclassify(t *testing.T) {
	g := newA7Store()
	s := a1Server(g)
	def := a1Defs(s)[a7Kind]
	fence := a1Fence(def, tasks.ModeLive)
	require.NoError(t, a1RunKind(t, def, fence, `{"author_id":5}`))
	require.NoError(t, fence.RequireClean(), "the kind's Effects admit every stamp")
	require.Empty(t, g.retiredCalls(), "retired-family writes")
	require.Equal(t, "DeleteAuthor", g.order[len(g.order)-1], "the author is deleted last")
	for _, m := range []string{"CreateNarrator", "SetBookAuthors", "SetBookNarrators", "DeleteAuthor"} {
		require.Contains(t, g.order, m)
	}
	require.Len(t, g.changes, 2, "journal rows: the credit move and the delete")
	require.Contains(t, g.changes[0], "author_reclassify_credits@")
	require.Contains(t, g.changes[1], "author_reclassify_delete@")
}

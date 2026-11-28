// file: internal/server/books_t7_library_a6_test.go
// version: 1.0.0
// guid: 1e7b3d94-8c52-4a16-b0f9-5d2a6c81e437
// last-edited: 2026-11-28

package server

import (
	"slices"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const a6Kind tasks.Kind = "books.ai.author-merge-apply"

// a6Store is the guard store with the apply's store calls recorded. The author
// reads answer "not found", so HEAD's reassign stops at its first read ("keep
// author N no longer exists") and HEAD's merge-delete stops at its re-check
// (the variant still credits one book): each proves HEAD's helper ran and writes
// nothing. MergeDeleteAuthor makes the store a database.AuthorMergeDeleter.
type a6Store struct{ a1GuardStore }

func (s *a6Store) GetAuthorByID(id int) (*database.Author, error) {
	s.rec("GetAuthorByID", id)
	return nil, nil
}

func (s *a6Store) GetBooksByAuthorIDForRelinkCore(id int) ([]database.BookCore, error) {
	s.rec("GetBooksByAuthorIDForRelinkCore", id)
	return []database.BookCore{{ID: "book-killing-joke"}}, nil
}

func (s *a6Store) UpdateAuthorName(id int, _ string) error {
	s.rec("UpdateAuthorName", id)
	return nil
}

func (s *a6Store) CreateAuthorAlias(id int, alias, aliasType string) (*database.AuthorAlias, error) {
	s.rec("CreateAuthorAlias", id)
	return &database.AuthorAlias{AuthorID: id, AliasName: alias, AliasType: aliasType}, nil
}

func (s *a6Store) MergeDeleteAuthor(int, int) (*database.AuthorMergeDeleteResult, error) {
	s.rec("MergeDeleteAuthor", nil)
	return &database.AuthorMergeDeleteResult{}, nil
}

// a6NoDeleter is the guard store without the merge-delete capability.
type a6NoDeleter struct{ a1GuardStore }

// Cell: the door builds ai.author-merge-apply once its methods are built, enters
// no stub body for it, and the capability read answers from the store: true for a
// store that merge-deletes, false for one that cannot, false with no store.
// Mutants, each killed by the named FAIL: leave "MergeDeleteAuthor" out of
// booksT7Built (TestBooksT7A6_DoorBuildsTheKind: "the door leaves out"); answer
// true unconditionally from CanMergeDeleteAuthors (".../CanMergeDeleteAuthors/
// a store without the capability").
func TestBooksT7A6_DoorBuildsTheKind(t *testing.T) {
	s := a1Server(&a6Store{})
	before := booksT7StubEntries.Load()
	res, err := s.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	require.Contains(t, booksT7KindsOf(res.Defs), a6Kind, "the door leaves out %s", a6Kind)
	t.Run("CanMergeDeleteAuthors", func(t *testing.T) {
		require.True(t, a1Server(&a6Store{}).booksT7Deps("").Store.CanMergeDeleteAuthors(), "a store that merge-deletes")
		require.False(t, a1Server(&a6NoDeleter{}).booksT7Deps("").Store.CanMergeDeleteAuthors(), "a store without the capability")
		require.False(t, (&Server{}).booksT7Deps("").Store.CanMergeDeleteAuthors(), "no store")
	})
}

// Cell: the rows of the four gated methods are pinned by literal set, and the kind
// declares exactly their union. HEAD declared books, authors and operations:
// indexes and metadata_cache are under-declarations (every book write stages the
// ident: rows and stamps the metadata cache row: the credits move, the primary
// repoint).
// Mutants, each killed by the named FAIL: restore HEAD's Effects in
// aiMergeApplyNative (TestBooksT7A6_EffectsAreTheRows: "the kind declares the
// row"); map UpdateAuthorName to books in booksT7AIMergeApplyRows (".../the
// writer's row: UpdateAuthorName"); drop the books side of
// ReassignBooksFromAuthor's row by mapping it to MergeDeleteAuthor's minus
// operations ("... the writer's row: ReassignBooksFromAuthor").
func TestBooksT7A6_EffectsAreTheRows(t *testing.T) {
	rows := booksT7WriterRows()
	move := []string{"authors", "books", "indexes", "metadata_cache", "operations"}
	require.Equal(t, []string{"authors"}, a4Pin(rows["UpdateAuthorName"]), "the writer's row: UpdateAuthorName")
	require.Equal(t, []string{"authors"}, a4Pin(rows["CreateAuthorAlias"]), "the writer's row: CreateAuthorAlias")
	require.Equal(t, move, a4Pin(rows["ReassignBooksFromAuthor"]), "the writer's row: ReassignBooksFromAuthor")
	require.Equal(t, move, a4Pin(rows["MergeDeleteAuthor"]), "the writer's row: MergeDeleteAuthor")
	require.Equal(t, move, a4Pin(booksT7AIMergeApplyRow()), "the pinned set: the kind")
	defs := a1Defs(a1Server(&a6Store{}))
	require.ElementsMatch(t, t7Res(booksT7AIMergeApplyRow()...), tasks.CommonOf(defs[a6Kind]).Effects.WriteSet(), "the kind declares the row")
	for _, head := range []ops.Resource{ops.ResBooks, ops.ResAuthors, ops.ResOperations} {
		require.Contains(t, a4Pin(booksT7AIMergeApplyRow()), string(head), "HEAD's %s stays declared", head)
	}
}

// Cell: each gated method is one gated write stamped with its whole row. Inside
// the kind's Effects it reaches HEAD's call; a kind that does not declare the row
// is refused before it; a preview run is refused before it. A refusal of the two
// helpers that have no error result comes back in their result slice, so the caller
// skips the delete.
// Mutants, each killed by the named FAIL: drop the gate from UpdateAuthorName
// (TestBooksT7A6_GatedMethods/UpdateAuthorName/outside_effects: "refused before");
// drop it from ReassignBooksFromAuthor (".../ReassignBooksFromAuthor/preview:
// refused before"); drop it from MergeDeleteAuthor (".../MergeDeleteAuthor/
// outside_effects: refused before"); return nil instead of the refusal from
// ReassignBooksFromAuthor (".../ReassignBooksFromAuthor/outside_effects: the
// refusal is reported").
func TestBooksT7A6_GatedMethods(t *testing.T) {
	for _, tc := range []struct {
		method  string
		call    func(w t7Writer) (reachedMarker string, refusal error)
		reached string
		row     []string
	}{
		{"UpdateAuthorName", func(w t7Writer) (string, error) { return "", w.UpdateAuthorName(5, "Barbara Gordon") }, "UpdateAuthorName", []string{"authors"}},
		{"CreateAuthorAlias", func(w t7Writer) (string, error) {
			_, err := w.CreateAuthorAlias(5, "Batgirl", "pen_name")
			return "", err
		}, "CreateAuthorAlias", []string{"authors"}},
		{"ReassignBooksFromAuthor", func(w t7Writer) (string, error) {
			errs, _, _ := w.ReassignBooksFromAuthor("op-1", 6, 7)
			return strings.Join(errs, "; "), nil
		}, "GetAuthorByID", []string{"authors", "books", "indexes", "metadata_cache", "operations"}},
		{"MergeDeleteAuthor", func(w t7Writer) (string, error) {
			return strings.Join(w.MergeDeleteAuthor("op-1", 6, 7, ""), "; "), nil
		}, "GetBooksByAuthorIDForRelinkCore", []string{"authors", "books", "indexes", "metadata_cache", "operations"}},
	} {
		t.Run(tc.method, func(t *testing.T) {
			run := func(mode tasks.Mode, effects tasks.Kind) (*writertest.Writer, *a6Store, string, error) {
				g := &a6Store{}
				s := a1Server(g)
				fence := writertest.ForSet(a6Kind, tasks.CommonOf(a1Defs(s)[effects]).Effects.WriteSet(), mode)
				marker, err := tc.call(s.booksT7Deps("").NewWriter(fence))
				return fence, g, marker, err
			}
			t.Run("live", func(t *testing.T) {
				fence, g, marker, err := run(tasks.ModeLive, a6Kind)
				require.NoError(t, err)
				require.Contains(t, g.called(), tc.reached, "HEAD's call reached the store")
				require.NotContains(t, marker, "outside", "not refused")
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
				"preview":         {tasks.ModePreview, a6Kind, tasks.ErrPreview},
			} {
				t.Run(name, func(t *testing.T) {
					_, g, marker, err := run(c.mode, c.effects)
					if err != nil {
						require.ErrorIs(t, err, c.want)
					} else {
						require.Contains(t, marker, c.want.Error(), "the refusal is reported")
					}
					require.Empty(t, g.called(), "refused before HEAD's call")
				})
			}
		})
	}
}

// Cell: a method called on a server without its store is refused by name and
// stamps nothing; the two result-slice helpers report it in their result.
// Mutants, each killed by the named FAIL: drop the need() check from
// UpdateAuthorName (TestBooksT7A6_NeedsRefusals: a nil-pointer panic); drop it from
// MergeDeleteAuthor (".../MergeDeleteAuthor: a nil-pointer panic").
func TestBooksT7A6_NeedsRefusals(t *testing.T) {
	fence := writertest.ForSet(a6Kind, nil, tasks.ModeLive)
	w := (&Server{}).booksT7Deps("").NewWriter(fence)
	require.ErrorContains(t, w.UpdateAuthorName(5, "x"), "needs Server.store")
	_, err := w.CreateAuthorAlias(5, "x", "pen_name")
	require.ErrorContains(t, err, "needs Server.store")
	errs, _, failed := w.ReassignBooksFromAuthor("op-1", 6, 7)
	require.Len(t, errs, 1)
	require.Contains(t, errs[0], "needs Server.store")
	require.Zero(t, failed)
	out := w.MergeDeleteAuthor("op-1", 6, 7, " (alias)")
	require.Len(t, out, 1)
	require.Contains(t, out[0], "needs Server.store")
	require.Contains(t, out[0], "NOT deleted")
	require.Empty(t, fence.Writes(), "no write was stamped")
}

// Cell: the kind run end to end over the guard store, live, as the flip runs it: a
// rename, an alias and a merge each reach the store through the gate under the
// kind's own Effects, a merge whose reassign could not start deletes nothing, and
// no M4 family is written.
// Mutants, each killed by the named FAIL: call store.AddOperationLog before
// UpdateAuthorName's gated write (TestBooksT7A6_RunsTheApply: "retired-family
// writes"); let MergeDeleteAuthor's store call run when the reassign failed (the
// core, not this adapter: pinned by ".../nothing deleted when the reassign did not
// start").
func TestBooksT7A6_RunsTheApply(t *testing.T) {
	g := &a6Store{}
	s := a1Server(g)
	def := a1Defs(s)[a6Kind]
	fence := a1Fence(def, tasks.ModeLive)
	require.NoError(t, a1RunKind(t, def, fence, `{"suggestions":[
		{"group_index":0,"action":"rename","keep_id":5,"canonical_name":"Barbara Gordon"},
		{"group_index":1,"action":"merge","keep_id":7,"merge_ids":[6],"canonical_name":"Harvey Dent"}]}`))
	require.Contains(t, g.called(), "UpdateAuthorName", "the rename reached the store")
	require.Contains(t, g.called(), "GetAuthorByID", "the reassign reached HEAD's helper")
	require.NotContains(t, g.called(), "MergeDeleteAuthor", "nothing deleted when the reassign did not start")
	require.NoError(t, fence.RequireClean(), "the kind's Effects admit every stamp")
	require.Empty(t, g.retiredCalls(), "retired-family writes")
}

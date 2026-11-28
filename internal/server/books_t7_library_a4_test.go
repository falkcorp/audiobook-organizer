// file: internal/server/books_t7_library_a4_test.go
// version: 1.0.2
// guid: 9d4f2b81-6a35-4c70-b1e8-3f7a0c5d2e94
// last-edited: 2026-11-28

package server

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const a4Kind tasks.Kind = "books.metadata.batch-save"

// a4Store is the guard store with the one store write the kind's SetLastWrittenAt
// reaches recorded, so a cell can see the call arrive.
type a4Store struct{ a2GuardStore }

func (s *a4Store) SetLastWrittenAt(id string, _ time.Time) error {
	s.rec("SetLastWrittenAt", id)
	return nil
}

func a4Pin(rs []ops.Resource) []string {
	var out []string
	for _, r := range rs {
		out = append(out, string(r))
	}
	slices.Sort(out)
	return out
}

// Cell: the door builds metadata.batch-save once its three writer methods are
// built, enters no stub body for it, and refuses by field name a server missing
// a service a method needs.
// Mutants, each killed by the named FAIL: leave "WriteBackBook" out of
// booksT7Built (TestBooksT7A4_DoorBuildsTheKind: "the door leaves out"); drop
// organizeService from OrganizeAfterWriteBack's Needs entry (".../without the
// organize service: needs Server.organizeService").
func TestBooksT7A4_DoorBuildsTheKind(t *testing.T) {
	s := a1Server(&a4Store{})
	before := booksT7StubEntries.Load()
	res, err := s.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	require.Contains(t, booksT7KindsOf(res.Defs), a4Kind, "the door leaves out %s", a4Kind)
	for field, clear := range map[string]func(*Server){
		"organizeService":      func(s *Server) { s.organizeService = nil },
		"metadataFetchService": func(s *Server) { s.metadataFetchService = nil },
	} {
		t.Run("without the "+field, func(t *testing.T) {
			s := a1Server(&a4Store{})
			clear(s)
			_, err := s.BooksT7Kinds("books.library.scan", nil)
			requireDoorNeeds(t, err, a4Kind, field)
		})
	}
}

// Cell: the rows of the kind's gated methods are pinned by literal set, and the
// kind declares their union plus the activity log. HEAD declared books,
// book_files, files and activity. The trace (books_t7_library_a4.go) adds
// authors, embeddings, field_states, file_provenance, indexes, metadata_cache,
// operations, sync_identity and user_state: the landing's DeleteBook,
// SetBookAuthors, ModifyBook, UpdateBook, the undo rows, the version hand-over's
// user-state carry, and the tag write's hashes and provenance event.
// Mutants, each killed by the named FAIL: restore HEAD's Effects in
// batchSaveNative (TestBooksT7A4_EffectsAreTheRows: "the kind declares the
// row"); drop "UpdateBookFileHashes" from booksT7WriteBackBookWrites (".../the
// traced write-back writes": the resource set is unchanged, as AppendFileEvent
// also carries file_provenance, so only the member pin sees it); drop "DeleteRaw"
// from booksT7OrganizeLandingWrites (".../the traced landing writes", same
// reason); drop "FileTagWrite" from booksT7BatchSaveLocalRows (".../traced writes
// with no row"); remap SetLastWrittenAt to the
// organize row in booksT7LibraryRowsA4 (".../the writer's row: SetLastWrittenAt").
func TestBooksT7A4_EffectsAreTheRows(t *testing.T) {
	// Every traced write has a row somewhere: booksT7RowOf leaves a row-less name
	// out of the union rather than panic.
	for _, writes := range [][]string{booksT7OrganizeLandingWrites, booksT7WriteBackBookWrites} {
		_, missing := booksT7RowOf(writes, booksT7BatchSaveLocalRows())
		require.Empty(t, missing, "traced writes with no row")
	}
	// The traced write lists, pinned member by member: dropping a member whose
	// resources another member also carries (UpdateBookFileHashes, DeleteRaw) leaves
	// the resource set unchanged, so the set pins below cannot see it.
	require.Equal(t, []string{
		"BatchCreateBookFiles", "ClearUserPositions", "CreateBook", "DeleteBook", "DeleteRaw",
		"MarkNeedsRescan", "ModifyBook", "NewUserStateProbe", "RecordOperationChange", "RecordPathChange",
		"Reflink", "RepointSyncFileToBook", "SetBookAuthors", "SetUserBookState", "SetUserPosition",
		"SetUserPositionAt", "SetUserPreferenceForUser", "UpdateBook", "UpdateBookFile",
	}, booksT7OrganizeLandingWrites, "the traced landing writes")
	require.Equal(t, []string{"AppendFileEvent", "FileTagWrite", "RecordMetadataChange", "SetLastWrittenAt", "UpdateBookFileHashes"},
		booksT7WriteBackBookWrites[len(booksT7OrganizeLandingWrites):], "the traced write-back writes")
	landing := []string{"authors", "book_files", "books", "embeddings", "field_states", "files", "indexes", "metadata_cache", "operations", "sync_identity", "user_state"}
	writeBack := append(slices.Clone(landing), "file_provenance")
	slices.Sort(writeBack)
	require.Equal(t, writeBack, a4Pin(booksT7WriteBackBookRow()), "the pinned set: WriteBackBook")
	require.Equal(t, landing, a4Pin(booksT7OrganizeAfterWriteBackRow()), "the pinned set: OrganizeAfterWriteBack")
	require.Equal(t, []string{"books", "indexes", "metadata_cache"}, a4Pin(booksT7SetLastWrittenAtRow()), "the pinned set: SetLastWrittenAt")
	require.Equal(t, writeBack, a4Pin(booksT7BatchSaveRow()), "the pinned set: the kind")

	rows := booksT7WriterRows()
	require.Equal(t, writeBack, a4Pin(rows["WriteBackBook"]), "the writer's row: WriteBackBook")
	require.Equal(t, landing, a4Pin(rows["OrganizeAfterWriteBack"]), "the writer's row: OrganizeAfterWriteBack")
	require.Equal(t, []string{"books", "indexes", "metadata_cache"}, a4Pin(rows["SetLastWrittenAt"]), "the writer's row: SetLastWrittenAt")

	defs := a1Defs(a1Server(&a4Store{}))
	require.ElementsMatch(t, t7Res(append(booksT7BatchSaveRow(), ops.ResActivity)...), tasks.CommonOf(defs[a4Kind]).Effects.WriteSet(), "the kind declares the row")
	// HEAD's four are all still declared.
	declared := a4Pin(append(booksT7BatchSaveRow(), ops.ResActivity))
	for _, head := range []ops.Resource{ops.ResBooks, ops.ResBookFiles, ops.ResFiles, ops.ResActivity} {
		require.Contains(t, declared, string(head), "HEAD's %s stays declared", head)
	}
	// No call of the trace writes series, settings or an M4 family, so none is declared.
	for _, none := range []ops.Resource{ops.ResSeries, ops.ResSettings} {
		require.NotContains(t, declared, string(none), "nothing in the trace writes %s", none)
	}
}

// Cell: each gated method is one gated write stamped with its whole row. Inside
// the kind's Effects it reaches HEAD's call; a kind that does not declare the row
// is refused before the call; a preview run is refused before it. HEAD's call is
// seen arriving through the seam metafetch's write-back goes through
// (writeBackBookFiles), the missing book HEAD's organize reports it vanished for,
// and the store's own SetLastWrittenAt.
// Mutants, each killed by the named FAIL: drop the gate from WriteBackBook
// (TestBooksT7A4_GatedMethods/WriteBackBook/outside_effects: "refused before");
// drop it from OrganizeAfterWriteBack (".../OrganizeAfterWriteBack/preview:
// refused before"); stamp SetLastWrittenAt with ResFiles (".../SetLastWrittenAt/
// live: the kind's Effects refuse the stamp" and "the stamp is the whole row").
func TestBooksT7A4_GatedMethods(t *testing.T) {
	for _, tc := range []struct {
		method string
		call   func(s *Server, w t7Writer, reached *bool) error
		row    []ops.Resource
		// wantErr is the text of HEAD's error a live call returns, empty for nil.
		wantErr string
	}{
		{"WriteBackBook", func(_ *Server, w t7Writer, reached *bool) error {
			old := writeBackBookFiles
			t.Cleanup(func() { writeBackBookFiles = old })
			writeBackBookFiles = func(_ *metafetch.Service, _ context.Context, id string, intent metafetch.FetchIntent) (int, error) {
				*reached = id == "book-killing-joke" && intent == metafetch.Unattended
				return 3, errors.New("write-back reached")
			}
			n, err := w.WriteBackBook(t.Context(), "book-killing-joke")
			if err != nil && err.Error() == "write-back reached" {
				require.Equal(t, 3, n, "the count HEAD returned reaches the caller")
			}
			return err
		}, booksT7WriteBackBookRow(), "write-back reached"},
		{"OrganizeAfterWriteBack", func(_ *Server, w t7Writer, reached *bool) error {
			_, err := w.OrganizeAfterWriteBack("book-killing-joke", "op-1")
			*reached = err != nil && !errors.Is(err, tasks.ErrOutsideEffects) && !errors.Is(err, tasks.ErrPreview)
			return err
		}, booksT7OrganizeAfterWriteBackRow(), "vanished before its files were locked"},
		{"SetLastWrittenAt", func(s *Server, w t7Writer, reached *bool) error {
			err := w.SetLastWrittenAt("book-killing-joke", time.Unix(1_700_000_000, 0))
			*reached = slices.Contains(s.store.(*a4Store).called(), "SetLastWrittenAt")
			return err
		}, booksT7SetLastWrittenAtRow(), ""},
	} {
		t.Run(tc.method, func(t *testing.T) {
			run := func(mode tasks.Mode, effects tasks.Kind) (*writertest.Writer, bool, error) {
				s := a1Server(&a4Store{})
				fence := writertest.ForSet(a4Kind, tasks.CommonOf(a1Defs(s)[effects]).Effects.WriteSet(), mode)
				w := s.booksT7Deps("").NewWriter(fence)
				var reached bool
				err := tc.call(s, w, &reached)
				return fence, reached, err
			}
			t.Run("live", func(t *testing.T) {
				fence, reached, err := run(tasks.ModeLive, a4Kind)
				if tc.wantErr == "" {
					require.NoError(t, err)
				} else {
					require.ErrorContains(t, err, tc.wantErr)
				}
				require.True(t, reached, "HEAD's implementation was reached")
				require.NoError(t, fence.RequireClean(), "the kind's Effects refuse the stamp")
				require.Len(t, fence.Writes(), 1, "one gated write for the call")
				var got []string
				for _, r := range fence.Writes()[0].Resources {
					got = append(got, r.Kind)
				}
				slices.Sort(got)
				require.Equal(t, a4Pin(tc.row), got, "the stamp is the whole row")
			})
			t.Run("outside effects", func(t *testing.T) {
				_, reached, err := run(tasks.ModeLive, "books.diagnostics.ai-analyze")
				require.ErrorIs(t, err, tasks.ErrOutsideEffects)
				require.False(t, reached, "refused before HEAD's implementation")
			})
			t.Run("preview", func(t *testing.T) {
				_, reached, err := run(tasks.ModePreview, a4Kind)
				require.ErrorIs(t, err, tasks.ErrPreview)
				require.False(t, reached, "refused before HEAD's implementation")
			})
		})
	}
}

// Cell: a method called on a server missing the field it needs is refused by name
// and stamps nothing, rather than reaching a nil service.
// Mutants, each killed by the named FAIL: drop the need() check from
// WriteBackBook (TestBooksT7A4_NeedsRefusals/WriteBackBook: a nil-pointer panic);
// drop "store" from SetLastWrittenAt's check (".../SetLastWrittenAt: a nil-pointer
// panic").
func TestBooksT7A4_NeedsRefusals(t *testing.T) {
	fence := writertest.ForSet(a4Kind, nil, tasks.ModeLive)
	w := (&Server{}).booksT7Deps("").NewWriter(fence)
	t.Run("WriteBackBook", func(t *testing.T) {
		_, err := w.WriteBackBook(t.Context(), "book-killing-joke")
		require.ErrorContains(t, err, "needs Server.metadataFetchService")
	})
	t.Run("OrganizeAfterWriteBack", func(t *testing.T) {
		_, err := w.OrganizeAfterWriteBack("book-killing-joke", "op-1")
		require.ErrorContains(t, err, "needs Server.")
	})
	t.Run("SetLastWrittenAt", func(t *testing.T) {
		err := w.SetLastWrittenAt("book-killing-joke", time.Now())
		require.ErrorContains(t, err, "needs Server.store")
	})
	require.Empty(t, fence.Writes(), "no write was stamped")
}

// Cell: under the tasks flip the M4 source families are retired, and a kind's run
// must not write one. The kind runs live over the guard store with three books
// that read as not found, and the three gated methods run live over it; no
// retired-family write is reached.
// Mutant, killed by the named FAIL: have OrganizeAfterWriteBack call
// store.AddOperationLog before its gated write
// (TestBooksT7A4_FlipOn_NoRetiredFamilyWrite: "retired-family writes").
func TestBooksT7A4_FlipOn_NoRetiredFamilyWrite(t *testing.T) {
	g := &a4Store{}
	s := a1Server(g)
	def := a1Defs(s)[a4Kind]
	require.NotNil(t, def)
	require.NoError(t, a1RunKind(t, def, a1Fence(def, tasks.ModeLive), `{"book_ids":["book-year-one","book-killing-joke","book-the-long-halloween"],"organize":true}`))
	fence := a1Fence(def, tasks.ModeLive)
	w := s.booksT7Deps("").NewWriter(fence)
	old := writeBackBookFiles
	t.Cleanup(func() { writeBackBookFiles = old })
	writeBackBookFiles = func(*metafetch.Service, context.Context, string, metafetch.FetchIntent) (int, error) { return 0, nil }
	_, err := w.WriteBackBook(t.Context(), "book-year-one")
	require.NoError(t, err)
	_, err = w.OrganizeAfterWriteBack("book-year-one", "op-1")
	require.ErrorContains(t, err, "vanished before its files were locked")
	require.NoError(t, w.SetLastWrittenAt("book-year-one", time.Now()))
	require.Empty(t, g.retiredCalls(), "retired-family writes")
	require.Contains(t, g.called(), "SetLastWrittenAt")
}

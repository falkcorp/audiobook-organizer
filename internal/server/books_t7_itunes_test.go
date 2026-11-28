// file: internal/server/books_t7_itunes_test.go
// version: 1.0.1
// guid: 2f6b8d41-9c37-4e05-b8a2-d1c47e0a5f36
// last-edited: 2026-11-28

package server

import (
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	itunesservice "github.com/falkcorp/audiobook-organizer/internal/itunes/service"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const a3Kind tasks.Kind = "books.itunes.import"

// a3Server is a Server over the guard store whose iTunes service has a real
// importer over the same store. The importer is given a library path that does
// not exist, so a run that reaches it fails at the parse, before any store call:
// the error is the proof that HEAD's importer was reached.
func a3Server(t *testing.T, g *a2GuardStore) *Server {
	t.Helper()
	s := a2Server(t, g)
	svc, err := itunesservice.New(itunesservice.Deps{Store: g, Config: itunesservice.Config{Enabled: true}})
	require.NoError(t, err)
	s.itunesSvc = svc
	return s
}

const a3Params = `{"request":{"library_path":"/nonexistent/batman-library.xml","import_mode":"import"}}`

// Cell: the door builds books.itunes.import once ImportITunesLibrary is built, and
// enters no stub body for it. A server with no iTunes service still gets the kind
// (HEAD registered the op whatever the service was and refused at run).
// Mutant, killed by the named FAIL: leave "ImportITunesLibrary" out of
// booksT7Built (TestBooksT7A3_DoorBuildsTheKind: "the door leaves out").
func TestBooksT7A3_DoorBuildsTheKind(t *testing.T) {
	for _, s := range []*Server{a3Server(t, &a2GuardStore{}), a2Server(t, &a2GuardStore{})} {
		before := booksT7StubEntries.Load()
		res, err := s.BooksT7Kinds("books.library.scan", nil)
		require.NoError(t, err)
		require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
		require.Contains(t, booksT7KindsOf(res.Defs), a3Kind, "the door leaves out %s", a3Kind)
	}
}

// Cell: the import's gated row is pinned by literal set, the kind declares that
// row plus the activity log, and the fingerprint resource is in both. HEAD
// declared books, book_files, authors, series, external_ids, user_state,
// settings and activity: indexes, metadata_cache, files, field_states,
// file_provenance and itunes_fingerprint are under-declarations (the importer's
// ModifyBook and fingerprint save, the organize copy, the enrichment's apply and
// file step), and settings and user_state are over-declarations (nothing in the
// trace writes either).
// Mutants, each killed by the named FAIL: drop ResITunesFingerprint by removing
// "SaveLibraryFingerprint" from booksT7ITunesImportWrites
// (TestBooksT7A3_EffectsAreTheRow: "the pinned set"; the pinned set has the
// fingerprint resource); restore HEAD's Effects in itunesImportNative
// (".../the kind declares the row"); drop "FileTagWrite" from
// booksT7ITunesLocalRows (".../traced writes with no row").
func TestBooksT7A3_EffectsAreTheRow(t *testing.T) {
	pin := func(rs []ops.Resource) []string {
		var out []string
		for _, r := range rs {
			out = append(out, string(r))
		}
		slices.Sort(out)
		return out
	}
	want := []string{"authors", "book_files", "books", "external_ids", "field_states", "file_provenance", "files", "indexes", "itunes_fingerprint", "metadata_cache", "series"}
	_, missing := booksT7RowOf(booksT7ITunesImportWrites, booksT7ITunesLocalRows())
	require.Empty(t, missing, "traced writes with no row")
	require.Equal(t, want, pin(booksT7ITunesImportRow()), "the pinned set")
	require.Contains(t, pin(booksT7ITunesImportRow()), string(ops.ResITunesFingerprint), "the importer's fingerprint save has a resource")
	require.Equal(t, want, pin(booksT7WriterRows()["ImportITunesLibrary"]), "the writer's row")
	defs := a1Defs(a3Server(t, &a2GuardStore{}))
	require.ElementsMatch(t, t7Res(append(booksT7ITunesImportRow(), ops.ResActivity)...), tasks.CommonOf(defs[a3Kind]).Effects.WriteSet(), "the kind declares the row")
	for _, dropped := range []ops.Resource{ops.ResSettings, ops.ResUserState} {
		require.NotContains(t, pin(booksT7ITunesImportRow()), string(dropped), "nothing in the trace writes %s", dropped)
	}
}

// Cell: ImportITunesLibrary is one gated write of its row. Inside the kind's
// Effects it reaches HEAD's importer (the parse of the missing library fails and
// no store method is called); a kind that does not declare the row is refused
// before the importer; a preview run is refused before it.
// Mutants, each killed by the named FAIL: drop the gate from ImportITunesLibrary
// (TestBooksT7A3_GatedMethod/outside_effects: "refused before"); stamp it
// with ResFiles alone (".../live: the kind's Effects refuse the stamp" is not
// raised, so the cell pins the row instead: "TestBooksT7A3_EffectsAreTheRow").
func TestBooksT7A3_GatedMethod(t *testing.T) {
	run := func(mode tasks.Mode, effects tasks.Kind) (*writertest.Writer, *a2GuardStore, error) {
		g := &a2GuardStore{}
		s := a3Server(t, g)
		fence := writertest.ForSet(a3Kind, tasks.CommonOf(a1Defs(s)[effects]).Effects.WriteSet(), mode)
		w := s.booksT7Deps("").NewWriter(fence)
		err := w.ImportITunesLibrary(t.Context(), "op-1", itunesservice.ImportRequest{LibraryPath: "/nonexistent/batman-library.xml", ImportMode: "import"}, logger.New("test"))
		return fence, g, err
	}
	t.Run("live", func(t *testing.T) {
		fence, g, err := run(tasks.ModeLive, a3Kind)
		require.ErrorContains(t, err, "failed to parse library", "HEAD's importer was reached")
		require.NoError(t, fence.RequireClean(), "the kind's Effects refuse the stamp")
		require.Len(t, fence.Writes(), 1, "one gated write for the call")
		require.Empty(t, g.called(), "the parse failed before any store call")
	})
	t.Run("outside effects", func(t *testing.T) {
		_, _, err := run(tasks.ModeLive, "books.diagnostics.ai-analyze")
		require.ErrorIs(t, err, tasks.ErrOutsideEffects)
		require.NotContains(t, err.Error(), "failed to parse library", "refused before HEAD's importer")
	})
	t.Run("preview", func(t *testing.T) {
		_, _, err := run(tasks.ModePreview, a3Kind)
		require.ErrorIs(t, err, tasks.ErrPreview)
		require.NotContains(t, err.Error(), "failed to parse library", "refused before HEAD's importer")
	})
}

// Cell: a server with no importer is refused by name, with HEAD's message,
// whether the service is absent or disabled (HEAD called Execute on the disabled
// service's nil importer and panicked).
// Mutant, killed by the named FAIL: drop the svc.Importer == nil check
// (TestBooksT7A3_NoImporter/disabled: a nil-pointer panic).
func TestBooksT7A3_NoImporter(t *testing.T) {
	for name, svc := range map[string]*itunesservice.Service{"absent": nil, "disabled": itunesservice.NewDisabled()} {
		t.Run(name, func(t *testing.T) {
			s := a2Server(t, &a2GuardStore{})
			s.itunesSvc = svc
			fence := writertest.ForSet(a3Kind, tasks.CommonOf(a1Defs(s)[a3Kind]).Effects.WriteSet(), tasks.ModeLive)
			err := s.booksT7Deps("").NewWriter(fence).ImportITunesLibrary(t.Context(), "op-1", itunesservice.ImportRequest{}, logger.New("test"))
			require.ErrorContains(t, err, "iTunes importer not initialized")
			require.Empty(t, fence.Writes(), "no write was stamped")
		})
	}
}

// Cell: under the tasks flip the M4 source families are retired, and a kind's run
// must not write one. The kind runs live over the guard store and no retired
// family is written. The run is a watch: the missing library fails at the parse,
// before any store call, so the guard that carries the proof is the importer's
// own tests (internal/itunes/service), whose strict store mocks fail on any
// GetOperationState, SaveOperationState or DeleteOperationState call.
// Mutant, killed by the named FAIL: have ImportITunesLibrary call
// store.AddOperationLog before its gated write
// (TestBooksT7A3_FlipOn_NoRetiredFamilyWrite: "retired-family writes").
func TestBooksT7A3_FlipOn_NoRetiredFamilyWrite(t *testing.T) {
	g := &a2GuardStore{}
	def := a1Defs(a3Server(t, g))[a3Kind]
	require.NotNil(t, def)
	var err error
	reached, _ := a2Reached(func() error {
		err = a1RunKind(t, def, a1Fence(def, tasks.ModeLive), a3Params)
		return err
	})
	t.Logf("%s ended with: %v (reached=%v)", a3Kind, err, reached)
	require.ErrorContains(t, err, "failed to parse library", "the run reached the importer")
	require.Empty(t, g.retiredCalls(), "retired-family writes")
}

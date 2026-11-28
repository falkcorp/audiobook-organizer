// file: internal/server/books_t7_library_a10_test.go
// version: 1.0.0
// guid: 9b4e7a12-3c58-4f01-a6d9-2e8c0b5f7d34
// last-edited: 2026-11-28

package server

import (
	"slices"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const a10Kind tasks.Kind = "books.library.organize"

// a10Log is the logger the organize service writes to, with the lines it was given,
// so a cell can see HEAD's PerformOrganize arrive (its first line is "Starting file
// organization").
type a10Log struct {
	*logger.StandardLogger
	mu    sync.Mutex
	lines []string
}

func newA10Log() *a10Log { return &a10Log{StandardLogger: logger.New("t7-a10")} }

func (l *a10Log) Info(msg string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, msg)
	l.mu.Unlock()
}

func (l *a10Log) reached() bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.lines, "Starting file organization")
}

// a10NoBackup keeps the run's database backup off: PerformOrganizeStats archives
// the database before it touches a book, unless no database path is configured.
func a10NoBackup(t *testing.T) {
	t.Helper()
	old := config.AppConfig.DatabasePath
	config.AppConfig.DatabasePath = ""
	t.Cleanup(func() { config.AppConfig.DatabasePath = old })
}

// Cell: the door builds library.organize once PerformOrganize is built, enters no
// stub body for it, and refuses it by name on a server with no organize service.
// Mutants, each killed by the named FAIL: leave "PerformOrganize" out of
// booksT7Built (TestBooksT7A10_DoorBuildsTheKind: "the door leaves out"); drop
// organizeService from PerformOrganize's Needs entry (".../a server with no
// organize service").
func TestBooksT7A10_DoorBuildsTheKind(t *testing.T) {
	f := newA8Fixture(t)
	before := booksT7StubEntries.Load()
	res, err := f.srv.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	require.Contains(t, booksT7KindsOf(res.Defs), a10Kind, "the door leaves out %s", a10Kind)
	t.Run("a server with no organize service", func(t *testing.T) {
		svc := f.srv.organizeService
		f.srv.organizeService = nil
		defer func() { f.srv.organizeService = svc }()
		_, err := f.srv.BooksT7Kinds("books.library.scan", nil)
		requireDoorNeeds(t, err, a10Kind, "organizeService")
	})
}

// Cell: the traced writes are pinned member by member, each has a row, the row is
// pinned by literal set, and the kind declares it plus the activity log. HEAD
// declared books, book_files, authors, series, files, metadata_cache and activity;
// all seven stay. The trace (books_t7_library_a10.go) adds embeddings,
// field_states, file_provenance, indexes, operations, sync_identity and user_state:
// the landing's DeleteBook, the metadata fetch's field states and tag write, the
// stamped identity rows, the undo rows and the version hand-over's user-state
// carry.
// Mutants, each killed by the named FAIL: restore HEAD's Effects in
// libraryOrganizeNative (TestBooksT7A10_EffectsAreTheRow: "the kind declares the
// row"); drop "DatabaseBackup" from the enrichment list (".../the traced writes":
// files stays in the set through Reflink, so only the member pin sees it); drop
// "UpsertMetadataFieldState" (same, ".../the traced writes"); drop the backup's
// local row (".../traced writes with no row"); map PerformOrganize to the landing
// row alone in booksT7LibraryRowsA10 (".../the writer's row").
func TestBooksT7A10_EffectsAreTheRow(t *testing.T) {
	_, missing := booksT7RowOf(booksT7LibraryOrganizeWrites(), booksT7LibraryOrganizeLocalRows())
	require.Empty(t, missing, "traced writes with no row")
	require.Equal(t, []string{
		"AppendFileEvent", "CreateAuthor", "CreateSeries", "DatabaseBackup", "DeleteMetadataFieldState",
		"DownloadCover", "FileTagWrite", "ModifyBookAuthors", "RecordMetadataChange", "SetBookNarrators",
		"SetLastWrittenAt", "SetRaw/metadata_fetch_cache", "SetRaw/pcache", "UpdateBookFileHashes",
		"UpsertMetadataFieldState",
	}, booksT7LibraryOrganizeEnrichmentWrites, "the traced writes")
	require.Equal(t, booksT7OrganizeLandingWrites, booksT7LibraryOrganizeWrites()[:len(booksT7OrganizeLandingWrites)], "the landing writes lead")
	want := []string{"authors", "book_files", "books", "embeddings", "field_states", "file_provenance", "files", "indexes",
		"metadata_cache", "operations", "series", "sync_identity", "user_state"}
	require.Equal(t, want, a4Pin(booksT7LibraryOrganizeRow()), "the pinned set")
	require.Equal(t, want, a4Pin(booksT7WriterRows()["PerformOrganize"]), "the writer's row")
	defs := a1Defs(newA8Fixture(t).srv)
	declared := append(booksT7LibraryOrganizeRow(), ops.ResActivity)
	require.ElementsMatch(t, t7Res(declared...), tasks.CommonOf(defs[a10Kind]).Effects.WriteSet(), "the kind declares the row")
	for _, head := range []ops.Resource{ops.ResBooks, ops.ResBookFiles, ops.ResAuthors, ops.ResSeries, ops.ResFiles, ops.ResMetadataCache, ops.ResActivity} {
		require.Contains(t, a4Pin(declared), string(head), "HEAD's %s stays declared", head)
	}
}

// Cell: the run is one gated write stamped with the whole row and reaches HEAD's
// PerformOrganize, whose own error comes back unchanged (an invalid folder scope
// keeps organizer.ErrInvalidFolderScope); outside the kind's Effects and in a
// preview it is refused before the service.
// Mutants, each killed by the named FAIL: drop the gate
// (TestBooksT7A10_GatedRun/outside_effects: "refused before the service"); map
// PerformOrganize to the landing row alone (".../live: the stamp is the whole row");
// wrap the run's error with fmt.Errorf("%v") (".../a refused scope: HEAD's error
// passes through"); drop the need() check (TestBooksT7A10_NeedsRefusal: a nil-pointer
// panic).
func TestBooksT7A10_GatedRun(t *testing.T) {
	a10NoBackup(t)
	run := func(t *testing.T, mode tasks.Mode, effects tasks.Kind, req *OrganizeRequest) (*a10Log, error, interface{ Writes() []tasks.Write }) {
		f := newA8Fixture(t)
		w, fence := f.writer(mode, effects)
		log := newA10Log()
		return log, w.PerformOrganize(t.Context(), req, log), fence
	}
	t.Run("live", func(t *testing.T) {
		log, err, fence := run(t, tasks.ModeLive, a10Kind, &OrganizeRequest{BookIDs: []string{}})
		require.NoError(t, err)
		require.True(t, log.reached(), "HEAD's PerformOrganize was reached")
		require.Len(t, fence.Writes(), 1, "one gated write for the call")
		var got []string
		for _, r := range fence.Writes()[0].Resources {
			got = append(got, r.Kind)
		}
		slices.Sort(got)
		require.Equal(t, a4Pin(booksT7LibraryOrganizeRow()), got, "the stamp is the whole row")
	})
	t.Run("a refused scope", func(t *testing.T) {
		rel := "not/absolute"
		log, err, _ := run(t, tasks.ModeLive, a10Kind, &OrganizeRequest{FolderPath: &rel})
		require.ErrorIs(t, err, organizer.ErrInvalidFolderScope, "HEAD's error passes through")
		require.True(t, log.reached(), "HEAD's PerformOrganize was reached")
	})
	t.Run("outside effects", func(t *testing.T) {
		log, err, fence := run(t, tasks.ModeLive, "books.diagnostics.ai-analyze", &OrganizeRequest{BookIDs: []string{}})
		require.ErrorIs(t, err, tasks.ErrOutsideEffects)
		require.False(t, log.reached(), "refused before the service")
		require.Empty(t, fence.Writes(), "no write was stamped")
	})
	t.Run("preview", func(t *testing.T) {
		log, err, _ := run(t, tasks.ModePreview, a10Kind, &OrganizeRequest{BookIDs: []string{}})
		require.ErrorIs(t, err, tasks.ErrPreview)
		require.False(t, log.reached(), "refused before the service")
	})
}

// Cell: a server with no organize service is refused by name and stamps nothing,
// rather than reaching a nil service.
func TestBooksT7A10_NeedsRefusal(t *testing.T) {
	f := newA8Fixture(t)
	f.srv.organizeService = nil
	w, fence := f.writer(tasks.ModeLive, a10Kind)
	require.ErrorContains(t, w.PerformOrganize(t.Context(), &OrganizeRequest{}, newA10Log()), "needs Server.organizeService")
	require.Empty(t, fence.Writes(), "no write was stamped")
}

// Cell: the kind run end to end, live, as the flip runs it: an empty library is
// organized and returns, every stamp is inside the kind's Effects, a scope that is
// not absolute is refused with HEAD's error, and no retired-family row is written.
// Mutants, each killed by the named FAIL: write through store.AddOperationLog from
// the adapter's PerformOrganize before its gate (TestBooksT7A10_RunsTheKind:
// "retired-family rows"); map PerformOrganize to the landing row alone (".../the
// stamp is the whole row").
func TestBooksT7A10_RunsTheKind(t *testing.T) {
	a10NoBackup(t)
	f := newA8Fixture(t)
	def := a1Defs(f.srv)[a10Kind]
	fence := a1Fence(def, tasks.ModeLive)
	require.NoError(t, a1RunKind(t, def, fence, `{}`))
	require.NoError(t, fence.RequireClean(), "the kind's Effects admit every stamp")
	require.Equal(t, a4Pin(booksT7LibraryOrganizeRow()), stampKinds(fence), "the stamp is the whole row")
	for _, prefix := range []string{"operation:", "op_result:", "operationlog:", "opsummary:", "opstate:", "opv2:"} {
		rows, err := f.st.ScanPrefix(prefix)
		require.NoError(t, err)
		require.Empty(t, rows, "retired-family rows: %s", prefix)
	}
	err := a1RunKind(t, def, a1Fence(def, tasks.ModeLive), `{"folder_path":"relative/dir"}`)
	require.ErrorIs(t, err, organizer.ErrInvalidFolderScope)
}

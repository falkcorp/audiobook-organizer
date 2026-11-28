// file: internal/server/books_t7_library_a11_test.go
// version: 1.0.1
// guid: 3e8a5c17-9d42-4b60-8f1e-7a2d0c6b9e53
// last-edited: 2026-11-28

package server

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const (
	a11Scan   tasks.Kind = "books.library.scan"
	a11Full   tasks.Kind = "books.library.scan-full"
	a11Import tasks.Kind = "books.library.import"
)

var a11Kinds = []tasks.Kind{a11Scan, a11Full, a11Import}

// a11Log is the logger the scan writes to, with the lines it was given, so a cell
// can see HEAD's PerformScan arrive (its first line for a named folder is
// "Starting scan of folder: <path>").
type a11Log struct {
	*logger.StandardLogger
	mu    sync.Mutex
	lines []string
}

func newA11Log() *a11Log { return &a11Log{StandardLogger: logger.New("t7-a11")} }

func (l *a11Log) record(msg string, args ...any) {
	l.mu.Lock()
	l.lines = append(l.lines, fmt.Sprintf(msg, args...))
	l.mu.Unlock()
}

func (l *a11Log) Info(msg string, args ...any)  { l.record(msg, args...) }
func (l *a11Log) Warn(msg string, args ...any)  { l.record(msg, args...) }
func (l *a11Log) Error(msg string, args ...any) { l.record(msg, args...) }

// has reports whether a line equal to want was logged.
func (l *a11Log) has(want string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.Contains(l.lines, want)
}

// hasPrefix reports whether a line starting with prefix was logged.
func (l *a11Log) hasPrefix(prefix string) bool {
	l.mu.Lock()
	defer l.mu.Unlock()
	return slices.ContainsFunc(l.lines, func(line string) bool { return strings.HasPrefix(line, prefix) })
}

func (l *a11Log) reached(folder string) bool { return l.has("Starting scan of folder: " + folder) }

// a11Fixture is the a8 fixture (a real store, and a1Server's scan service over it)
// with the scanner's package store and a root directory of its own, so a scan walks
// nothing but what the cell puts there.
func a11Fixture(t *testing.T) (*a8Fixture, string) {
	t.Helper()
	f := newA8Fixture(t)
	scanner.SetStore(f.st)
	root := t.TempDir()
	saved := config.Snapshot()
	config.SetForTest(func(c *config.Config) {
		c.RootDir, c.AutoOrganize = root, false
		c.SupportedExtensions = []string{".mp3", ".m4b"}
	})
	t.Cleanup(func() {
		scanner.SetStore(nil)
		config.ReplaceForTest(saved)
	})
	return f, root
}

// a11Folder is a folder with one file the scanner will pick up.
func a11Folder(t *testing.T) string {
	t.Helper()
	dir := filepath.Join(t.TempDir(), "The Dark Knight Returns")
	require.NoError(t, os.MkdirAll(dir, 0o755))
	require.NoError(t, os.WriteFile(filepath.Join(dir, "part1.mp3"), []byte("not audio"), 0o644))
	return dir
}

// Cell: the door builds the three kinds once PerformScan and ValidateImportPath are
// built, enters no stub body for them, and refuses each by name when the server has
// no scan service.
// Mutants, each killed by the named FAIL: leave "PerformScan" out of booksT7Built
// (TestBooksT7A11_DoorBuildsTheKinds: "the door leaves out"); drop scanService from
// PerformScan's Needs entry (".../a server with no scan service").
func TestBooksT7A11_DoorBuildsTheKinds(t *testing.T) {
	f, _ := a11Fixture(t)
	before := booksT7StubEntries.Load()
	res, err := f.srv.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	for _, k := range a11Kinds {
		require.Contains(t, booksT7KindsOf(res.Defs), k, "the door leaves out %s", k)
	}
	t.Run("a server with no scan service", func(t *testing.T) {
		f.srv.scanService = nil
		_, err := f.srv.BooksT7Kinds("books.library.scan", nil)
		for _, k := range a11Kinds {
			requireDoorNeeds(t, err, k, "scanService")
		}
	})
}

// Cell: the traced writes are pinned member by member, each has a row, the row is
// pinned by literal set, and each of the three kinds declares it plus the activity
// log. HEAD declared books, book_files, authors, series, files, activity and
// embeddings; all seven stay. The trace (books_t7_library_a11.go) adds ai_journal,
// external_ids, field_states, file_provenance, indexes, metadata_cache, operations,
// settings, sync_identity and user_state: the AI parse journal, the dedup
// auto-merge's identity carry, the organize hook's metadata fetch and undo rows,
// the stamped identity rows and the import path's book count.
// Mutants, each killed by the named FAIL: restore HEAD's Effects in
// libraryScanEffects (TestBooksT7A11_EffectsAreTheRow: "the kind declares the row");
// drop "UpdateImportPath" from the scan's own writes (".../the traced writes":
// settings is in no other row); drop "SetRaw/aijournal" (same); drop the journal's
// local row (".../traced writes with no row"); drop "MergeBooks" from the hook
// writes (".../the traced writes"); map PerformScan to the scan's own writes alone
// in booksT7LibraryRowsA11 (".../the writer's row").
func TestBooksT7A11_EffectsAreTheRow(t *testing.T) {
	_, missing := booksT7RowOf(booksT7LibraryScanWrites(), booksT7LibraryScanLocalRows())
	require.Empty(t, missing, "traced writes with no row")
	require.Equal(t, []string{
		"BatchUpsertScannedBookFiles", "CreateAuthor", "CreateBook", "CreateSeries", "CreateWork",
		"DeleteRaw/scan_identity_proposal", "IncrScanFailCount", "MarkIdentDirty", "MarkNeedsRescan",
		"ModifyBook", "ModifyBookAuthors", "RecordMetadataChange", "ResetScanFailCount",
		"SaveChaptersForBook", "SetRaw/aijournal", "SetRaw/scan_identity_proposal",
		"SetRaw/scanner:ai_parse_single_fail", "DeleteRawBatch/aijournal", "UpdateImportPath", "UpdateScanCache",
		"UpsertCandidate",
	}, booksT7LibraryScanOwnWrites, "the traced writes")
	require.Equal(t, []string{
		"CreateBookFile", "EmbedBook", "MergeBooks", "QuarantineFileMove", "RecordPathChange", "UpdateBookFile",
	}, booksT7LibraryScanHookWrites, "the traced hook writes")
	for _, w := range booksT7LibraryOrganizeWrites() {
		require.Contains(t, booksT7LibraryScanWrites(), w, "the organize hook's %s", w)
	}
	want := []string{"ai_journal", "authors", "book_files", "books", "embeddings", "external_ids", "field_states",
		"file_provenance", "files", "indexes", "metadata_cache", "operations", "series", "settings", "sync_identity", "user_state"}
	require.Equal(t, want, a4Pin(booksT7LibraryScanRow()), "the pinned set")
	require.Equal(t, want, a4Pin(booksT7WriterRows()["PerformScan"]), "the writer's row")
	f, _ := a11Fixture(t)
	defs := a1Defs(f.srv)
	declared := append(booksT7LibraryScanRow(), ops.ResActivity)
	for _, k := range a11Kinds {
		require.ElementsMatch(t, t7Res(declared...), tasks.CommonOf(defs[k]).Effects.WriteSet(), "the kind declares the row: %s", k)
	}
	for _, head := range []ops.Resource{ops.ResBooks, ops.ResBookFiles, ops.ResAuthors, ops.ResSeries, ops.ResFiles, ops.ResActivity, ops.ResEmbeddings} {
		require.Contains(t, a4Pin(declared), string(head), "HEAD's %s stays declared", head)
	}
}

// Cell: the run is one gated write stamped with the whole row and reaches HEAD's
// PerformScan, whose own error comes back unchanged (a cancelled context keeps
// context.Canceled); outside the kind's Effects and in a preview
// it is refused before the service.
// Mutants, each killed by the named FAIL: drop the gate
// (TestBooksT7A11_GatedRun/outside_effects: "refused before the service"); map
// PerformScan to the scan's own writes alone (".../live: the stamp is the whole
// row"); replace the run's error with context.DeadlineExceeded (".../a cancelled run: HEAD's
// error passes through"); drop the need() check (TestBooksT7A11_NeedsRefusal: a nil-pointer panic).
func TestBooksT7A11_GatedRun(t *testing.T) {
	run := func(t *testing.T, mode tasks.Mode, effects tasks.Kind) (*a11Log, string, error, interface{ Writes() []tasks.Write }) {
		f, _ := a11Fixture(t)
		w, fence := f.writer(mode, effects)
		dir := a11Folder(t)
		log := newA11Log()
		return log, dir, w.PerformScan(t.Context(), &scanner.ScanRequest{FolderPath: &dir}, log), fence
	}
	t.Run("live", func(t *testing.T) {
		for _, k := range a11Kinds {
			log, dir, err, fence := run(t, tasks.ModeLive, k)
			require.NoError(t, err, k)
			require.True(t, log.reached(dir), "HEAD's PerformScan was reached: %s", k)
			require.Len(t, fence.Writes(), 1, "one gated write for the call: %s", k)
			var got []string
			for _, r := range fence.Writes()[0].Resources {
				got = append(got, r.Kind)
			}
			slices.Sort(got)
			require.Equal(t, a4Pin(booksT7LibraryScanRow()), got, "the stamp is the whole row: %s", k)
		}
	})
	t.Run("a cancelled run", func(t *testing.T) {
		f, _ := a11Fixture(t)
		w, _ := f.writer(tasks.ModeLive, a11Scan)
		dir := a11Folder(t)
		log := newA11Log()
		ctx, cancel := context.WithCancel(t.Context())
		cancel()
		err := w.PerformScan(ctx, &scanner.ScanRequest{FolderPath: &dir}, log)
		require.ErrorIs(t, err, context.Canceled, "HEAD's error passes through")
		require.True(t, log.reached(dir), "HEAD's PerformScan was reached")
	})
	t.Run("outside effects", func(t *testing.T) {
		log, dir, err, fence := run(t, tasks.ModeLive, "books.diagnostics.ai-analyze")
		require.ErrorIs(t, err, tasks.ErrOutsideEffects)
		require.False(t, log.reached(dir), "refused before the service")
		require.Empty(t, fence.Writes(), "no write was stamped")
	})
	t.Run("preview", func(t *testing.T) {
		log, dir, err, _ := run(t, tasks.ModePreview, a11Scan)
		require.ErrorIs(t, err, tasks.ErrPreview)
		require.False(t, log.reached(dir), "refused before the service")
	})
}

// Cell: a server with no scan service is refused by name and stamps nothing, rather
// than reaching a nil service.
func TestBooksT7A11_NeedsRefusal(t *testing.T) {
	f, _ := a11Fixture(t)
	f.srv.scanService = nil
	w, fence := f.writer(tasks.ModeLive, a11Scan)
	dir := a11Folder(t)
	require.ErrorContains(t, w.PerformScan(t.Context(), &scanner.ScanRequest{FolderPath: &dir}, newA11Log()), "needs Server.scanService")
	require.Empty(t, fence.Writes(), "no write was stamped")
}

// Cell: ValidateImportPath is HEAD's read: a path under a configured import path
// comes back absolute, one outside is refused with fileops.ErrPathNotAllowed, and
// a server with no store is refused by name.
// Mutants, each killed by the named FAIL: return the path unchecked
// (TestBooksT7A11_ValidateImportPath/outside: ErrPathNotAllowed); drop the need()
// check (".../no store": a nil-pointer panic).
func TestBooksT7A11_ValidateImportPath(t *testing.T) {
	f, _ := a11Fixture(t)
	dir := a11Folder(t)
	_, err := f.st.CreateImportPath(filepath.Dir(dir), "Batman imports")
	require.NoError(t, err)
	store := f.srv.booksT7Deps("").Store
	t.Run("inside", func(t *testing.T) {
		got, err := store.ValidateImportPath(dir)
		require.NoError(t, err)
		require.Equal(t, dir, got)
	})
	t.Run("outside", func(t *testing.T) {
		_, err := store.ValidateImportPath(t.TempDir())
		require.ErrorIs(t, err, fileops.ErrPathNotAllowed)
	})
	t.Run("no store", func(t *testing.T) {
		f.srv.store = nil
		_, err := f.srv.booksT7Deps("").Store.ValidateImportPath(dir)
		require.ErrorContains(t, err, "needs Server.store")
	})
}

// Cell: the three kinds run end to end, live, as the flip runs them: a scan of a
// folder, the full sweep of the library root, and a manual import of a path under
// an import path. Every stamp is inside the kind's Effects and is the whole row,
// and no retired-family row is written. An import of a path outside the import
// paths is refused before the scan.
// Mutants, each killed by the named FAIL: write through store.AddOperationLog from
// the adapter's PerformScan before its gate (TestBooksT7A11_RunsTheKinds: "retired-family
// rows"); map PerformScan to the scan's own writes alone (".../the stamp is the
// whole row").
func TestBooksT7A11_RunsTheKinds(t *testing.T) {
	f, root := a11Fixture(t)
	dir := a11Folder(t)
	_, err := f.st.CreateImportPath(filepath.Dir(dir), "Batman imports")
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(filepath.Join(root, "Year One.mp3"), []byte("not audio"), 0o644))
	defs := a1Defs(f.srv)
	for _, c := range []struct {
		kind   tasks.Kind
		params string
	}{
		{a11Scan, fmt.Sprintf(`{"folder_path":%q}`, dir)},
		{a11Full, `{}`},
		{a11Import, fmt.Sprintf(`{"path":%q}`, dir)},
	} {
		fence := a1Fence(defs[c.kind], tasks.ModeLive)
		require.NoError(t, a1RunKind(t, defs[c.kind], fence, c.params), c.kind)
		require.NoError(t, fence.RequireClean(), "the kind's Effects admit every stamp: %s", c.kind)
		require.Equal(t, a4Pin(booksT7LibraryScanRow()), stampKinds(fence), "the stamp is the whole row: %s", c.kind)
	}
	for _, prefix := range []string{"operation:", "op_result:", "operationlog:", "opsummary:", "opstate:", "opv2:"} {
		rows, err := f.st.ScanPrefix(prefix)
		require.NoError(t, err)
		require.Empty(t, rows, "retired-family rows: %s", prefix)
	}
	outside := t.TempDir()
	fence := a1Fence(defs[a11Import], tasks.ModeLive)
	err = a1RunKind(t, defs[a11Import], fence, fmt.Sprintf(`{"path":%q}`, outside))
	require.ErrorContains(t, err, "import path rejected")
	require.Empty(t, fence.Writes(), "a refused path stamps nothing")
	require.False(t, strings.Contains(fmt.Sprint(err), "needs Server"), "the refusal is the path's, not a missing field")
}

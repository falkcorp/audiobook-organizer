// file: internal/server/books_t7_library_a12_test.go
// version: 1.0.0
// guid: 8c2f7a41-e693-4d58-b0a7-3f1d9e5c6b02
// last-edited: 2026-11-28

package server

import (
	"fmt"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/mediacore/tasks"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/writer/writertest"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
)

const a12Kind tasks.Kind = "books.library.folder-auto-scan"

// a12Outside is a kind whose Effects hold none of the folder auto-scan's rows.
const a12Outside tasks.Kind = "books.diagnostics.ai-analyze"

// Cell: the door builds the kind once its eight methods are built, enters no stub
// body for it, builds it on a server with no dedup engine (HEAD runs the scan
// without the dedup pass there), and refuses it by name when the server has no
// organize service.
// Mutants, each killed by the named FAIL: leave "ProcessScanned" out of booksT7Built
// (TestBooksT7A12_DoorBuildsTheKind: "the door leaves out"); list dedupEngine in
// DedupAvailable's Needs entry (".../the door leaves out ... with no dedup engine");
// drop organizeService from AutoOrganizeScanned's Needs entry (".../a server with
// no organize service").
func TestBooksT7A12_DoorBuildsTheKind(t *testing.T) {
	f, _ := a11Fixture(t)
	require.Nil(t, f.srv.dedupEngine, "the fixture has no dedup engine")
	before := booksT7StubEntries.Load()
	res, err := f.srv.BooksT7Kinds("books.library.scan", nil)
	require.NoError(t, err)
	require.Equal(t, before, booksT7StubEntries.Load(), "the door enters no stub body")
	require.Contains(t, booksT7KindsOf(res.Defs), a12Kind, "the door leaves out the kind on a server with no dedup engine")
	t.Run("a server with no organize service", func(t *testing.T) {
		f.srv.organizeService = nil
		_, err := f.srv.BooksT7Kinds("books.library.scan", nil)
		requireDoorNeeds(t, err, a12Kind, "organizeService")
	})
}

// Cell: the traced writes are pinned member by member, each has a row, each of the
// four gated methods has its row pinned by literal set, and the kind declares their
// union plus the activity log. HEAD declared books, book_files, authors, series,
// files, settings, activity and embeddings; all stay, and the trace adds ai_journal,
// external_ids, field_states, file_provenance, indexes, metadata_cache, operations,
// sync_identity and user_state.
// Mutants, each killed by the named FAIL: restore HEAD's Effects in folderAutoScanNative
// (TestBooksT7A12_EffectsAreTheRow: "the kind declares the row"); drop CreateBookFile
// from the organize writes (".../the organize writes"); drop "MergeBooks" from the
// dedup writes (".../the dedup writes"); map UpdateImportPath to books
// (".../UpdateImportPath is settings"); drop the dedup rows from the writer table
// (".../the writer's rows").
func TestBooksT7A12_EffectsAreTheRow(t *testing.T) {
	locals := booksT7LibraryScanLocalRows()
	for name, methods := range map[string][]string{
		"process": booksT7LibraryFolderProcessWrites(), "organize": booksT7LibraryFolderOrganizeWrites(), "dedup": booksT7LibraryFolderDedupWrites,
	} {
		_, missing := booksT7RowOf(methods, locals)
		require.Empty(t, missing, "%s writes with no row", name)
	}
	require.Equal(t, []string{"EmbedBook", "MergeBooks", "UpsertCandidate"}, booksT7LibraryFolderDedupWrites, "the dedup writes")
	require.Equal(t, []string{
		"BatchUpsertScannedBookFiles", "CreateAuthor", "CreateBook", "CreateSeries", "CreateWork",
		"DeleteRaw/scan_identity_proposal", "DeleteRawBatch/aijournal", "EmbedBook", "IncrScanFailCount",
		"MarkIdentDirty", "MarkNeedsRescan", "MergeBooks", "ModifyBook", "ModifyBookAuthors", "RecordMetadataChange",
		"ResetScanFailCount", "SaveChaptersForBook", "SetRaw/aijournal", "SetRaw/scan_identity_proposal",
		"SetRaw/scanner:ai_parse_single_fail", "UpdateScanCache", "UpsertCandidate",
	}, booksT7LibraryFolderProcessWrites(), "the process writes")
	require.NotContains(t, booksT7LibraryFolderProcessWrites(), "UpdateImportPath", "the pass leaves the book count to the service")
	require.Contains(t, booksT7LibraryFolderOrganizeWrites(), "CreateBookFile", "the organize writes")
	for _, w := range booksT7LibraryOrganizeWrites() {
		require.Contains(t, booksT7LibraryFolderOrganizeWrites(), w, "the organize pipeline's %s", w)
	}

	rows := booksT7LibraryFolderRows()
	require.Equal(t, []string{"ai_journal", "authors", "book_files", "books", "embeddings", "external_ids", "indexes",
		"metadata_cache", "operations", "series", "sync_identity", "user_state"}, a4Pin(rows["ProcessScanned"]), "ProcessScanned")
	require.Equal(t, []string{"authors", "book_files", "books", "embeddings", "field_states", "file_provenance", "files",
		"indexes", "metadata_cache", "operations", "series", "sync_identity", "user_state"}, a4Pin(rows["AutoOrganizeScanned"]), "AutoOrganizeScanned")
	require.Equal(t, []string{"books", "embeddings", "external_ids", "indexes", "metadata_cache", "operations",
		"sync_identity", "user_state"}, a4Pin(rows["CheckBookDuplicates"]), "CheckBookDuplicates")
	require.Equal(t, []string{"settings"}, a4Pin(rows["UpdateImportPath"]), "UpdateImportPath is settings")
	want := []string{"ai_journal", "authors", "book_files", "books", "embeddings", "external_ids", "field_states",
		"file_provenance", "files", "indexes", "metadata_cache", "operations", "series", "settings", "sync_identity", "user_state"}
	require.Equal(t, want, a4Pin(booksT7LibraryFolderRow()), "the union")
	for m, r := range rows {
		require.Equal(t, a4Pin(r), a4Pin(booksT7WriterRows()[m]), "the writer's rows: %s", m)
	}

	f, _ := a11Fixture(t)
	declared := append(booksT7LibraryFolderRow(), ops.ResActivity)
	require.ElementsMatch(t, t7Res(declared...), tasks.CommonOf(a1Defs(f.srv)[a12Kind]).Effects.WriteSet(), "the kind declares the row")
	for _, head := range []ops.Resource{ops.ResBooks, ops.ResBookFiles, ops.ResAuthors, ops.ResSeries, ops.ResFiles,
		ops.ResSettings, ops.ResActivity, ops.ResEmbeddings} {
		require.Contains(t, a4Pin(declared), string(head), "HEAD's %s stays declared", head)
	}
}

// a12Stamp is the resources of the one write fence holds, sorted.
func a12Stamp(t *testing.T, writes []tasks.Write) []string {
	t.Helper()
	require.Len(t, writes, 1, "one gated write for the call")
	var got []string
	for _, r := range writes[0].Resources {
		got = append(got, r.Kind)
	}
	slices.Sort(got)
	return got
}

// Cell: each gated method is one write stamped with its whole row and reaches HEAD's
// implementation; outside the kind's Effects and in a preview it is refused before
// HEAD's code runs (a refused hook is logged, as it has no error result).
// Mutants, each killed by the named FAIL: drop a method's gate
// (TestBooksT7A12_GatedMethods/<method>/outside_effects: "refused before HEAD");
// stamp ProcessScanned with the scan's own row less the dedup writes (".../live: the
// stamp is the whole row"); return nil from a refused AutoOrganizeScanned without
// logging (".../AutoOrganizeScanned/preview: the refusal is logged").
func TestBooksT7A12_GatedMethods(t *testing.T) {
	type call func(t *testing.T, f *a8Fixture, w t7Writer, log *a11Log) (reached bool, err error)
	cases := []struct {
		name   string
		row    []string
		call   call
		prefix string // the line HEAD's code logs first
	}{
		{"ProcessScanned", a4Pin(booksT7LibraryFolderRows()["ProcessScanned"]),
			func(t *testing.T, f *a8Fixture, w t7Writer, log *a11Log) (bool, error) {
				err := w.ProcessScanned(t.Context(), nil, 1, log, nil)
				return log.has("Processing audiobook metadata (using 1 workers)..."), err
			}, ""},
		{"AutoOrganizeScanned", a4Pin(booksT7LibraryFolderRows()["AutoOrganizeScanned"]),
			func(t *testing.T, f *a8Fixture, w t7Writer, log *a11Log) (bool, error) {
				// Auto-organize on with no root: HEAD's hook warns and stops, which is
				// how a cell sees it was entered without organizing anything.
				config.SetForTest(func(c *config.Config) { c.AutoOrganize, c.RootDir = true, "" })
				w.AutoOrganizeScanned(t.Context(), []scanner.Book{{FilePath: "/gotham/batman.mp3"}}, log)
				return log.has("Auto-organize enabled but root_dir not set"), nil
			}, ""},
		{"CheckBookDuplicates", a4Pin(booksT7LibraryFolderRows()["CheckBookDuplicates"]),
			func(t *testing.T, f *a8Fixture, w t7Writer, log *a11Log) (bool, error) {
				engine, checked := dedupProbeEngine(t)
				f.srv.dedupEngine = engine
				_, err := w.CheckBookDuplicates(t.Context(), "bruce-wayne")
				select {
				case id := <-checked:
					require.Equal(t, "bruce-wayne", id)
					return true, err
				default:
					return false, err
				}
			}, ""},
		{"UpdateImportPath", a4Pin(booksT7LibraryFolderRows()["UpdateImportPath"]),
			func(t *testing.T, f *a8Fixture, w t7Writer, log *a11Log) (bool, error) {
				ip, err := f.st.CreateImportPath(filepath.Join(t.TempDir(), "Gotham"), "Gotham imports")
				require.NoError(t, err)
				ip.BookCount = 7
				err = w.UpdateImportPath(ip.ID, ip)
				got, gerr := f.st.GetImportPathByID(ip.ID)
				require.NoError(t, gerr)
				return got.BookCount == 7, err
			}, ""},
	}
	for _, c := range cases {
		t.Run(c.name, func(t *testing.T) {
			t.Run("live", func(t *testing.T) {
				f, _ := a11Fixture(t)
				w, fence := f.writer(tasks.ModeLive, a12Kind)
				reached, err := c.call(t, f, w, newA11Log())
				if c.name == "CheckBookDuplicates" {
					require.ErrorContains(t, err, "probe: stop here", "HEAD's error comes back unchanged")
				} else {
					require.NoError(t, err)
				}
				require.True(t, reached, "HEAD's code was reached")
				require.Equal(t, c.row, a12Stamp(t, fence.Writes()), "the stamp is the whole row")
			})
			t.Run("outside effects", func(t *testing.T) {
				f, _ := a11Fixture(t)
				w, fence := f.writer(tasks.ModeLive, a12Outside)
				log := newA11Log()
				reached, err := c.call(t, f, w, log)
				require.False(t, reached, "refused before HEAD's code")
				require.Empty(t, fence.Writes(), "no write was stamped")
				if c.name == "AutoOrganizeScanned" {
					require.True(t, log.hasPrefix("Auto-organize refused"), "the refusal is logged")
				} else {
					require.ErrorIs(t, err, tasks.ErrOutsideEffects)
				}
			})
			t.Run("preview", func(t *testing.T) {
				f, _ := a11Fixture(t)
				w, _ := f.writer(tasks.ModePreview, a12Kind)
				log := newA11Log()
				reached, err := c.call(t, f, w, log)
				require.False(t, reached, "refused before HEAD's code")
				if c.name == "AutoOrganizeScanned" {
					require.True(t, log.hasPrefix("Auto-organize refused"), "the refusal is logged")
				} else {
					require.ErrorIs(t, err, tasks.ErrPreview)
				}
			})
		})
	}
}

// Cell: the reads are HEAD's and refuse by name without the field they read.
// ScanFolder lists the folder's books, GetBookByFilePath and GetImportPathByID read
// the rows, DedupAvailable follows the engine.
// Mutants, each killed by the named FAIL: DedupAvailable returns true
// (TestBooksT7A12_StoreReads/DedupAvailable: "no engine"); GetBookByFilePath without
// its need() check (".../no store": a nil-pointer panic); ScanFolder returns no books
// (".../ScanFolder: finds the file").
func TestBooksT7A12_StoreReads(t *testing.T) {
	f, _ := a11Fixture(t)
	store := f.srv.booksT7Deps("").Store
	dir := a11Folder(t)
	t.Run("ScanFolder", func(t *testing.T) {
		books, err := store.ScanFolder(t.Context(), dir, 1, newA11Log())
		require.NoError(t, err)
		require.Len(t, books, 1, "finds the file")
		require.Equal(t, filepath.Join(dir, "part1.mp3"), books[0].FilePath)
	})
	t.Run("GetBookByFilePath", func(t *testing.T) {
		b, err := f.st.CreateBook(&database.Book{Title: "Year One", FilePath: filepath.Join(dir, "part1.mp3")})
		require.NoError(t, err)
		got, err := store.GetBookByFilePath(b.FilePath)
		require.NoError(t, err)
		require.Equal(t, b.ID, got.ID)
	})
	t.Run("GetImportPathByID", func(t *testing.T) {
		ip, err := f.st.CreateImportPath(filepath.Dir(dir), "Gotham imports")
		require.NoError(t, err)
		got, err := store.GetImportPathByID(ip.ID)
		require.NoError(t, err)
		require.Equal(t, ip.Path, got.Path)
	})
	t.Run("DedupAvailable", func(t *testing.T) {
		require.False(t, store.DedupAvailable(), "no engine")
		engine, _ := dedupProbeEngine(t)
		f.srv.dedupEngine = engine
		require.True(t, store.DedupAvailable(), "an engine")
	})
	t.Run("no store", func(t *testing.T) {
		f.srv.store = nil
		s := f.srv.booksT7Deps("").Store
		_, err := s.GetBookByFilePath("/gotham/batman.mp3")
		require.ErrorContains(t, err, "needs Server.store")
		_, err = s.GetImportPathByID(1)
		require.ErrorContains(t, err, "needs Server.store")
		w, _ := f.writer(tasks.ModeLive, a12Kind)
		require.ErrorContains(t, w.UpdateImportPath(1, &database.ImportPath{}), "needs Server.store")
	})
	t.Run("no dedup engine", func(t *testing.T) {
		f.srv.dedupEngine = nil
		w, fence := f.writer(tasks.ModeLive, a12Kind)
		_, err := w.CheckBookDuplicates(t.Context(), "bruce-wayne")
		require.ErrorContains(t, err, "needs Server.dedupEngine")
		require.Empty(t, fence.Writes(), "no write was stamped")
	})
}

// Cell: the kind runs end to end, live, as the flip runs it: a folder with one file
// is walked, processed and (with auto-organize off) left in place, the import path's
// book count is stored, every stamp is inside the kind's Effects, and nothing is
// written to a retired family. With a dedup engine wired, the check runs inside the
// run: its gated write is stamped and not refused after the run ended.
// Mutants, each killed by the named FAIL: restore the detached goroutine in
// folderAutoScanCore (TestBooksT7A12_RunsTheKind/with_a_dedup_engine: "the dedup
// check ran in the run"); drop the import path update's stamp (".../the import path's
// book count"); write through AddOperationLog before the scan (".../retired-family rows").
func TestBooksT7A12_RunsTheKind(t *testing.T) {
	run := func(t *testing.T, f *a8Fixture, params string) *writertest.Writer {
		defs := a1Defs(f.srv)
		fence := a1Fence(defs[a12Kind], tasks.ModeLive)
		require.NoError(t, a1RunKind(t, defs[a12Kind], fence, params))
		require.NoError(t, fence.RequireClean(), "the kind's Effects admit every stamp")
		return fence
	}
	noRetired := func(t *testing.T, f *a8Fixture) {
		for _, prefix := range []string{"operation:", "op_result:", "operationlog:", "opsummary:", "opstate:", "opv2:"} {
			rows, err := f.st.ScanPrefix(prefix)
			require.NoError(t, err)
			require.Empty(t, rows, "retired-family rows: %s", prefix)
		}
	}
	t.Run("a folder with an import path", func(t *testing.T) {
		f, _ := a11Fixture(t)
		dir := a11Folder(t)
		ip, err := f.st.CreateImportPath(dir, "Gotham imports")
		require.NoError(t, err)
		fence := run(t, f, fmt.Sprintf(`{"folder_path":%q,"folder_id":%d}`, dir, ip.ID))
		got, err := f.st.GetImportPathByID(ip.ID)
		require.NoError(t, err)
		require.Equal(t, 1, got.BookCount, "the import path's book count")
		require.NotNil(t, got.LastScan, "the import path's last scan")
		require.Contains(t, stampKinds(fence), "settings")
		require.Contains(t, stampKinds(fence), "books")
		noRetired(t, f)
	})
	t.Run("a folder that is not there", func(t *testing.T) {
		f, _ := a11Fixture(t)
		defs := a1Defs(f.srv)
		fence := a1Fence(defs[a12Kind], tasks.ModeLive)
		err := a1RunKind(t, defs[a12Kind], fence, fmt.Sprintf(`{"folder_path":%q}`, filepath.Join(t.TempDir(), "Arkham")))
		require.ErrorContains(t, err, "folder does not exist")
		require.Empty(t, fence.Writes(), "a missing folder stamps nothing")
	})
	t.Run("with a dedup engine", func(t *testing.T) {
		f, _ := a11Fixture(t)
		dir := a11Folder(t)
		engine, checked := dedupProbeEngine(t)
		f.srv.dedupEngine = engine
		_, err := f.st.CreateBook(&database.Book{Title: "Year One", FilePath: filepath.Join(dir, "part1.mp3")})
		require.NoError(t, err)
		fence := run(t, f, fmt.Sprintf(`{"folder_path":%q}`, dir))
		select {
		case <-checked:
		default:
			require.Fail(t, "the dedup check ran in the run", "the engine saw no book before the run returned")
		}
		require.Contains(t, stampKinds(fence), "embeddings", "the dedup check's write was stamped inside the run")
		noRetired(t, f)
	})
}

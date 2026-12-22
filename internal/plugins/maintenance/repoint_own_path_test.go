// file: internal/plugins/maintenance/repoint_own_path_test.go
// guid: 3b7e5d92-0c4f-4e18-a6d3-95f80b21c7ae

package maintenance

import (
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/testutil/durtest"
	"github.com/stretchr/testify/require"
)

// seedOwnPath is the shape the pre-2026-09-05 organizer left: the file and
// book.file_path moved, the one row did not and is flagged missing. The book is
// not one ABS lists.
func seedOwnPath(t *testing.T, root string, rowSize int64) (*rfFakeStore, string) {
	t.Helper()
	target := filepath.Join(root, "Author", "Book", "Book.m4b")
	writeFile(t, target, 1000)
	imported := "imported"
	return &rfFakeStore{
		books: []database.BookCore{{ID: "b1", Title: "Book", FilePath: target, LibraryState: &imported}},
		rows: map[string][]database.BookFile{"b1": {{ID: "r1", BookID: "b1", FilePath: filepath.Join(root, "in", "raw.m4b"),
			Missing: true, FileSize: rowSize, FileHash: "h", OriginalFilename: "raw.m4b", OriginalFileHash: "oh",
			AcoustIDFingerprint: []byte("fp")}}},
	}, target
}

func TestRepointOwnPath_RepointsAndClearsMissing(t *testing.T) {
	root := t.TempDir()
	rfStubProbe(t, 3600)
	store, target := seedOwnPath(t, root, 1000)

	report := rfRun(t, store, root, false)
	got := rfOnly(t, report)
	require.Equal(t, rfDecisionOwnPath, got.Decision, got.Reason+" "+got.Detail)
	require.Equal(t, rfOutcomeApplied, got.Outcome, got.Error)
	require.Equal(t, 1, report.OwnPathBooks)
	row := store.rows["b1"][0]
	require.Equal(t, target, row.FilePath)
	require.False(t, row.Missing)
	require.Equal(t, "h", row.FileHash, "same size: nothing about the bytes is dropped")
	require.Equal(t, 3600, durtest.Sec(row.Duration))

	require.Empty(t, rfRun(t, store, root, false).Books, "a second run finds nothing")
}

func TestRepointOwnPath_RetaggedFileKeepsItsOrigin(t *testing.T) {
	root := t.TempDir()
	rfStubProbe(t, 3600)
	store, target := seedOwnPath(t, root, 995)

	require.Equal(t, rfOutcomeApplied, rfOnly(t, rfRun(t, store, root, false)).Outcome)
	row := store.rows["b1"][0]
	require.Equal(t, target, row.FilePath)
	require.Equal(t, int64(1000), row.FileSize)
	require.Empty(t, row.FileHash)
	require.Equal(t, "raw.m4b", row.OriginalFilename)
	require.Equal(t, "oh", row.OriginalFileHash)
}

func TestRepointOwnPath_DryRunWritesNothing(t *testing.T) {
	root := t.TempDir()
	rfStubProbe(t, 3600)
	store, _ := seedOwnPath(t, root, 0) // no recorded size is accepted
	store.failOnWrite = t
	require.Equal(t, rfDecisionOwnPath, rfOnly(t, rfRun(t, store, root, true)).Decision)
}

func TestRepointOwnPath_Refusals(t *testing.T) {
	for name, tc := range map[string]struct {
		edit   func(t *testing.T, s *rfFakeStore, target string)
		reason string
	}{
		// The holder is in no book list: a trashed or vanished book's row counts.
		"row of a book that is not live": {func(_ *testing.T, s *rfFakeStore, target string) {
			s.rows["gone"] = []database.BookFile{{ID: "x", BookID: "gone", FilePath: target}}
		}, "own-path-held-by-other-book"},
		"row of a live book": {func(_ *testing.T, s *rfFakeStore, target string) {
			s.books = append(s.books, database.BookCore{ID: "b2", FilePath: filepath.Dir(target)})
			s.rows["b2"] = []database.BookFile{{ID: "x", BookID: "b2", FilePath: target}}
		}, "own-path-held-by-other-book"},
		"another live book at the same path": {func(_ *testing.T, s *rfFakeStore, target string) {
			s.liveAtPath = map[string][]string{target: {"b1", "b2"}}
		}, "own-path-held-by-other-book"},
		"a different file by size": {func(_ *testing.T, s *rfFakeStore, _ string) {
			s.rows["b1"][0].FileSize = 900
		}, "own-path-size-differs"},
	} {
		t.Run(name, func(t *testing.T) {
			root := t.TempDir()
			rfStubProbe(t, 3600)
			store, target := seedOwnPath(t, root, 1000)
			tc.edit(t, store, target)
			got := rfOnly(t, rfRun(t, store, root, false))
			require.Equal(t, rfDecisionAmbiguous, got.Decision)
			require.Equal(t, tc.reason, got.Reason)
			require.Empty(t, store.updates)
		})
	}
}

// Two dead rows: clearing one would leave the other's length on the book. A
// row whose own file exists is not dead. Neither is decided.
func TestRepointOwnPath_NotCandidates(t *testing.T) {
	root := t.TempDir()
	rfStubProbe(t, 3600)
	store, _ := seedOwnPath(t, root, 1000)
	store.rows["b1"] = append(store.rows["b1"], database.BookFile{ID: "r2", BookID: "b1", FilePath: "/gone/2.m4b", Missing: true})
	require.Empty(t, rfRun(t, store, root, false).Books)

	store, _ = seedOwnPath(t, root, 1000)
	require.NoError(t, os.MkdirAll(filepath.Join(root, "in"), 0o755))
	writeFile(t, store.rows["b1"][0].FilePath, 10)
	require.Empty(t, rfRun(t, store, root, false).Books)
	require.Empty(t, store.updates)
}

func TestRepointOwnPath_RowAddedSincePlanIsSkipped(t *testing.T) {
	root := t.TempDir()
	rfStubProbe(t, 3600)
	store, _ := seedOwnPath(t, root, 1000)
	store.onApplyLoad = func(rows []database.BookFile) { rows[0].FilePath = "/elsewhere.m4b" }
	require.Equal(t, rfOutcomeChanged, rfOnly(t, rfRun(t, store, root, false)).Outcome)
	require.Empty(t, store.updates)
}

// A record whose dead path is in the iTunes tree is repointed to a library
// file; a book whose own file is in that tree is not.
func TestRepointOwnPath_ITunes(t *testing.T) {
	root, itunes := t.TempDir(), t.TempDir()
	rfStubProbe(t, 3600)
	store, target := seedOwnPath(t, root, 1000)
	row := &store.rows["b1"][0]
	row.FilePath, row.ITunesPath, row.ITunesPersistentID = filepath.Join(itunes, "gone.m4b"), "file://localhost/gone.m4b", "PID1"
	run := func(roots ...string) rfBookResult {
		return rfOnly(t, rfRunEnv(t, rfEnv{store: store, rootDir: root, itunesRoots: roots, queue: fsQueue{}}, false))
	}

	require.Equal(t, "itunes-path", run(itunes, root).Reason)
	require.Empty(t, store.updates)

	require.Equal(t, rfOutcomeApplied, run(itunes).Outcome)
	got := store.rows["b1"][0]
	require.Equal(t, target, got.FilePath)
	require.Empty(t, got.ITunesPath)
	require.Equal(t, "PID1", got.ITunesPersistentID)
}

// file: internal/server/server_library_clone_test.go
// guid: 8d2e4b17-6a3c-4f59-b0e8-5c1a9d7f2e64

package server

import (
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/libroot"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
)

// requireReflink skips when dir's filesystem cannot clone: the cloner is
// reflink-only by design, so on such a filesystem the only correct outcome
// is a failure, which is not what these tests exercise.
func requireReflink(t *testing.T, dir string) {
	t.Helper()
	src := filepath.Join(dir, ".reflink-probe")
	require.NoError(t, os.WriteFile(src, []byte("probe"), 0o644))
	err := fileops.Reflink(src, src+".clone")
	if errors.Is(err, fileops.ErrReflinkUnsupported) {
		t.Skip("filesystem cannot reflink; the cloner never falls back to a copy")
	}
	require.NoError(t, err)
	_ = os.Remove(src)
	_ = os.Remove(src + ".clone")
}

// cloneFixture is an "iTunes" book outside the library root whose files carry
// iTunes PIDs, and a server wired with the real organize service. The config
// strategy is "copy" on purpose: the cloner must force reflink regardless of
// the configured strategy, and must not leak that override into AppConfig.
func cloneFixture(t *testing.T, nFiles int) (*Server, *database.PebbleStore, *database.Book, []database.BookFile, string) {
	t.Helper()
	base := t.TempDir()
	requireReflink(t, base)
	root := filepath.Join(base, "library")
	srcDir := filepath.Join(base, "itunes", "Audiobooks", "Clone Title")
	require.NoError(t, os.MkdirAll(root, 0o755))
	require.NoError(t, os.MkdirAll(srcDir, 0o755))

	old := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(old) })
	config.SetForTest(func(c *config.Config) {
		libroot.SetForTest(t, root)
		c.OrganizationStrategy = "copy"
	})

	store := rowWritersStore(t)
	author, err := store.CreateAuthor("Clone Author")
	require.NoError(t, err)
	st := "organized"
	book, err := store.CreateBook(&database.Book{FilePath: srcDir, Title: "Clone Title",
		AuthorID: &author.ID, LibraryState: &st})
	require.NoError(t, err)
	for i := range nFiles {
		p := filepath.Join(srcDir, fmt.Sprintf("%02d - part.m4b", i+1))
		require.NoError(t, os.WriteFile(p, []byte(fmt.Sprintf("audio-%d", i)), 0o644))
		require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: book.ID, FilePath: p,
			TrackNumber: i + 1, TrackCount: nFiles, ITunesPersistentID: fmt.Sprintf("PID-CLONE-%d", i)}))
	}
	files, err := store.GetBookFiles(book.ID)
	require.NoError(t, err)
	return &Server{store: store, organizeService: newOrganizeServiceForTest(t, store)}, store, book, files, root
}

func TestCloneBookIntoLibrary(t *testing.T) {
	if testing.Short() {
		t.Skip("touches the filesystem and the full organize pipeline")
	}
	for _, n := range []int{1, 2} {
		t.Run(fmt.Sprintf("%d_files", n), func(t *testing.T) {
			srv, store, book, files, root := cloneFixture(t, n)
			before := map[string][]byte{}
			for _, f := range files {
				b, err := os.ReadFile(f.FilePath)
				require.NoError(t, err)
				before[f.FilePath] = b
			}

			planned, err := srv.PlanLibraryClone(book, files)
			require.NoError(t, err)
			require.Len(t, planned, n)
			for _, p := range planned {
				require.True(t, strings.HasPrefix(p, root+string(filepath.Separator)), "planned %s outside root", p)
				_, statErr := os.Stat(p)
				require.True(t, os.IsNotExist(statErr), "planning wrote %s", p)
			}

			plan, err := organizer.PlanCloneFiles(files, planned, root)
			require.NoError(t, err)
			cloneID, err := srv.CloneBookIntoLibrary(book, plan, "op-clone-test")
			require.NoError(t, err)
			require.NotEqual(t, book.ID, cloneID)
			require.Equal(t, "copy", config.Get().OrganizationStrategy, "the reflink override leaked into AppConfig")

			// The clone landed exactly where the plan said, one row per file.
			rows, err := store.GetBookFiles(cloneID)
			require.NoError(t, err)
			got := make([]string, 0, len(rows))
			for _, r := range rows {
				got = append(got, r.FilePath)
			}
			require.ElementsMatch(t, planned, got)

			// The library copy owns every PID; the iTunes files are untouched.
			for i, f := range files {
				owner, err := store.GetBookFileByPID(fmt.Sprintf("PID-CLONE-%d", i))
				require.NoError(t, err)
				require.NotNil(t, owner)
				require.Equal(t, cloneID, owner.BookID)
				after, err := os.ReadFile(f.FilePath)
				require.NoError(t, err)
				require.Equal(t, before[f.FilePath], after)
			}
			clone, err := store.GetBookByID(cloneID)
			require.NoError(t, err)
			require.Equal(t, "organized", *clone.LibraryState)
			src, err := store.GetBookByID(book.ID)
			require.NoError(t, err)
			require.Equal(t, "organized_source", *src.LibraryState)

			// Replaying a stale plan refuses before overwriting anything: no _copyN
			// sibling, no book adopting the first clone's files.
			nBefore, err := store.GetAllBooksCore(0, 0)
			require.NoError(t, err)
			_, err = srv.CloneBookIntoLibrary(book, plan, "op-clone-test-2")
			require.ErrorIs(t, err, fs.ErrExist)
			nAfter, err := store.GetAllBooksCore(0, 0)
			require.NoError(t, err)
			require.Len(t, nAfter, len(nBefore), "a refused clone made a book row")
			matches, err := filepath.Glob(filepath.Join(root, "*_copy*"))
			require.NoError(t, err)
			require.Empty(t, matches)
		})
	}
}

// A changed occupant must abort without adopting, replacing, or cleaning
// it up. Only the exclusive reflink before it belongs to this attempt.
func TestCloneBookIntoLibrary_ChangedAdoption(t *testing.T) {
	srv, store, book, files, root := cloneFixture(t, 2)
	paths, err := srv.PlanLibraryClone(book, files)
	require.NoError(t, err)
	require.NoError(t, os.MkdirAll(filepath.Dir(paths[1]), 0o755))
	data, err := os.ReadFile(files[1].FilePath)
	require.NoError(t, err)
	require.NoError(t, os.WriteFile(paths[1], data, 0o644))
	plan, err := organizer.PlanCloneFiles(files, paths, root)
	require.NoError(t, err)
	require.True(t, plan[1].Adopted)
	require.NoError(t, os.WriteFile(paths[1], []byte("changed occupant"), 0o644))
	_, err = srv.CloneBookIntoLibrary(book, plan, "op-stale")
	require.ErrorContains(t, err, "clone plan changed")
	require.NoFileExists(t, paths[0])
	got, err := os.ReadFile(paths[1])
	require.NoError(t, err)
	require.Equal(t, "changed occupant", string(got))
	owner, err := store.GetBookFileByPID(files[1].ITunesPersistentID)
	require.NoError(t, err)
	require.Equal(t, book.ID, owner.BookID)
}

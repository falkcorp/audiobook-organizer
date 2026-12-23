// file: internal/scanner/frozen_itunes_import_test.go
// guid: fce489d7-de3a-417d-ae7a-ab863a7a1445

package scanner

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/stretchr/testify/require"
)

type frozenITunesFixture struct {
	store *database.PebbleStore
	base  string
	file  string // an audio file under books/itunes/** that no book lists
}

func newFrozenITunesFixture(t *testing.T) frozenITunesFixture {
	t.Helper()
	store, cleanup := setupPebbleStore(t)
	t.Cleanup(cleanup)
	useScannerStore(t, store)
	base := t.TempDir()
	return frozenITunesFixture{store: store, base: base,
		file: writeAudio(t, "the wrong audio", base, "books", "itunes", "Author", "Raze.mp3")}
}

func writeAudio(t *testing.T, content string, parts ...string) string {
	t.Helper()
	p := filepath.Join(parts...)
	require.NoError(t, os.MkdirAll(filepath.Dir(p), 0o755))
	require.NoError(t, os.WriteFile(p, []byte(content), 0o644))
	return p
}

func (f frozenITunesFixture) save(t *testing.T, path string) error {
	t.Helper()
	skip, err := saveBookToDatabase(context.Background(),
		&Book{FilePath: path, Title: "Raze", Author: "Some Author", Format: ".mp3"})
	if isSaveSkip(err) {
		require.NotNil(t, skip, "a skip carries its record")
		require.Equal(t, path, skip.Path)
		require.NotEmpty(t, skip.Reason)
	}
	return err
}

func (f frozenITunesFixture) bookAt(t *testing.T, path string) *database.Book {
	t.Helper()
	b, err := f.store.GetBookByFilePath(path)
	require.NoError(t, err)
	return b
}

// A repair removed the record that listed the file; the rescan of its folder
// must not bring it back as a book, nor leave an author behind.
func TestSaveBook_RemovedITunesFileIsNotImportedAgain(t *testing.T) {
	f := newFrozenITunesFixture(t)
	library := writeAudio(t, "the right audio", f.base, "library", "Raze.mp3")
	b, err := f.store.CreateBook(&database.Book{Title: "Raze", FilePath: library})
	require.NoError(t, err)
	require.NoError(t, f.store.CreateBookFile(&database.BookFile{ID: "right", BookID: b.ID, FilePath: library}))
	require.NoError(t, f.store.CreateBookFile(&database.BookFile{ID: "wrong", BookID: b.ID, FilePath: f.file}))
	require.NoError(t, f.store.DeleteBookFile("wrong"))

	require.ErrorIs(t, f.save(t, f.file), errFrozenITunesNew)
	require.Nil(t, f.bookAt(t, f.file))
	author, err := f.store.GetAuthorByName("Some Author")
	require.NoError(t, err)
	require.Nil(t, author)
}

// The file holds the bytes of a book in the library: no version is linked.
func TestSaveBook_ITunesCopyOfLibraryBookLinksNoVersion(t *testing.T) {
	f := newFrozenITunesFixture(t)
	library := writeAudio(t, "the wrong audio", f.base, "library", "Other Book.mp3")
	hash, err := ComputeFileHash(library)
	require.NoError(t, err)
	b, err := f.store.CreateBook(&database.Book{Title: "Other Book", FilePath: library, FileHash: &hash})
	require.NoError(t, err)

	require.ErrorIs(t, f.save(t, f.file), errFrozenITunesNew)
	require.Nil(t, f.bookAt(t, f.file))
	got, err := f.store.GetBookByID(b.ID)
	require.NoError(t, err)
	require.Nil(t, got.VersionGroupID)
}

func TestSaveBook_KnownITunesBookIsStillRescanned(t *testing.T) {
	f := newFrozenITunesFixture(t)
	b, err := f.store.CreateBook(&database.Book{Title: "Raze", FilePath: f.file})
	require.NoError(t, err)

	require.NoError(t, f.save(t, f.file))
	require.Equal(t, b.ID, f.bookAt(t, f.file).ID)
}

func TestSaveBook_ITunesImportPath(t *testing.T) {
	for _, enabled := range []bool{true, false} {
		f := newFrozenITunesFixture(t)
		roots.SeedForTest(t, roots.ImportRoot{ID: 1, Path: filepath.Join(f.base, "books", "itunes"), Enabled: enabled})
		err := f.save(t, f.file)
		if enabled {
			require.NoError(t, err)
			require.NotNil(t, f.bookAt(t, f.file))
			continue
		}
		require.ErrorIs(t, err, errFrozenITunesNew)
	}
}

func TestSaveBook_NewFileOutsideITunesIsImported(t *testing.T) {
	f := newFrozenITunesFixture(t)
	p := writeAudio(t, "new", f.base, "downloads", "Raze.mp3")
	require.NoError(t, f.save(t, p))
	require.NotNil(t, f.bookAt(t, p))
}

// A book without rows whose path is a folder must not take the files there when
// another book owns one of them, nor renumber that book's rows, and never takes any
// from a folder of the iTunes tree that is not an import path.
func TestRescan_FolderBookWithoutRows(t *testing.T) {
	itunes, library := []string{"books", "itunes", "Author"}, []string{"library", "Author"}
	for name, tc := range map[string]struct {
		tree     []string
		imported bool // an enabled import path covers the folder
		shared   bool // another book owns a second file in the folder
		want     int
	}{
		"iTunes folder":                      {itunes, false, false, 0},
		"iTunes folder, import path":         {itunes, true, false, 1},
		"iTunes folder, import path, shared": {itunes, true, true, 0},
		"library folder":                     {library, false, false, 1},
		"library folder, shared":             {library, false, true, 0},
	} {
		t.Run(name, func(t *testing.T) {
			f := newFrozenITunesFixture(t)
			require.NoError(t, os.Remove(f.file))
			f.store.WaitForWarmup()
			prev := config.Snapshot()
			t.Cleanup(func() { config.ReplaceForTest(prev) })
			config.SetForTest(func(c *config.Config) { c.SupportedExtensions = []string{".mp3"} })
			dir := filepath.Join(append([]string{f.base}, tc.tree...)...)
			roots.SeedForTest(t, roots.ImportRoot{ID: 1, Path: dir, Enabled: tc.imported})
			loose := writeAudio(t, "loose", dir, "Loose.mp3")
			owner, err := f.store.CreateBook(&database.Book{Title: "Owner", FilePath: filepath.Join(dir, "Owned.mp3")})
			require.NoError(t, err)
			if tc.shared {
				owned := writeAudio(t, "owned", dir, "Owned.mp3")
				require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: owner.ID, FilePath: owned, TrackNumber: 7}))
			}
			shelf, err := f.store.CreateBook(&database.Book{Title: "Shelf", FilePath: dir})
			require.NoError(t, err)

			createBookFilesForBookWithAudio(dir, nil, logger.New("test"), keepFilePath, nil, nil, maxDirectoryBookFiles, nil)

			rows, err := f.store.GetBookFiles(shelf.ID)
			require.NoError(t, err)
			require.Len(t, rows, tc.want)
			if tc.want == 1 {
				require.Equal(t, loose, rows[0].FilePath)
			}
			if tc.shared {
				rows, err = f.store.GetBookFiles(owner.ID)
				require.NoError(t, err)
				require.Len(t, rows, 1)
				require.Equal(t, 7, rows[0].TrackNumber)
			}
		})
	}
}

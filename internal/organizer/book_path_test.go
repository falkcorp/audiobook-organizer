// file: internal/organizer/book_path_test.go
// guid: d9868bc8-5b3d-46cc-9150-a0be9cb747e1

package organizer

import (
	"errors"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

func TestBookPathForFiles(t *testing.T) {
	for _, c := range []struct {
		name   string
		own    []string          // files that just landed, relative to the root
		stay   []string          // own rows the move did not touch
		rows   map[string]string // other books' rows: path -> book id
		paths  map[string]string // other live books' FilePath: path -> book id
		loose  []string          // files nothing records
		broken bool
		want   string
	}{
		{name: "one file alone in its folder", own: []string{"A/T/1.mp3"}, want: "A/T/1.mp3"},
		{name: "one file in a shared folder", own: []string{"A/T/1.mp3"}, rows: map[string]string{"A/T/x.mp3": "o"}, want: "A/T/1.mp3"},
		{name: "several files, own folder", own: []string{"A/T/1.mp3", "A/T/2.mp3"}, want: "A/T"},
		{name: "one of several files moved", own: []string{"A/T/2.mp3"}, stay: []string{"A/T/1.mp3"}, want: "A/T"},
		{name: "several files beside an unscanned one", own: []string{"A/T/1.mp3", "A/T/2.mp3"}, loose: []string{"A/T/3.mp3"}, want: "A/T"},
		{name: "several files beside another book's row", own: []string{"A/T/1.mp3", "A/T/2.mp3"}, rows: map[string]string{"A/T/x.mp3": "o"}, want: "A/T/1.mp3"},
		{name: "several files above another book's row", own: []string{"A/T/1.mp3", "A/T/2.mp3"}, rows: map[string]string{"A/T/Sub/x.mp3": "o"}, want: "A/T/1.mp3"},
		{name: "several files beside a row-less book", own: []string{"A/T/1.mp3", "A/T/2.mp3"}, loose: []string{"A/T/x.mp3"}, paths: map[string]string{"A/T/x.mp3": "o"}, want: "A/T/1.mp3"},
		{name: "folder is another book's path", own: []string{"A/T/1.mp3", "A/T/2.mp3"}, paths: map[string]string{"A/T": "o"}, want: "A/T/1.mp3"},
		{name: "disc folders", own: []string{"A/T/CD1/1.mp3", "A/T/CD2/1.mp3"}, want: "A/T"},
		{name: "disc folders in a shared folder", own: []string{"A/CD1/1.mp3", "A/CD2/1.mp3"}, rows: map[string]string{"A/x.mp3": "o"}, want: "A/CD1"},
		{name: "loose in the library root", own: []string{"1.mp3", "2.mp3"}, want: "1.mp3"},
		{name: "ownership unknown", own: []string{"A/T/1.mp3", "A/T/2.mp3"}, loose: []string{"A/T/x.mp3"}, broken: true, want: "A/T/1.mp3"},
	} {
		t.Run(c.name, func(t *testing.T) {
			root := t.TempDir()
			libroot.SetForTest(t, root)
			abs := func(p string) string { return filepath.Join(root, p) }
			put := func(p string) {
				require.NoError(t, os.MkdirAll(filepath.Dir(abs(p)), 0o755))
				require.NoError(t, os.WriteFile(abs(p), []byte(p), 0o600))
			}
			held := map[string]string{}
			at := map[string]string{}
			var landed []string
			var rows []database.BookFile
			for _, p := range c.own {
				put(p)
				landed = append(landed, abs(p))
			}
			for _, p := range append(c.stay, c.own...) {
				put(p)
				held[abs(p)] = "b1"
				rows = append(rows, database.BookFile{BookID: "b1", FilePath: abs(p)})
			}
			for p, id := range c.rows {
				put(p)
				held[abs(p)] = id
			}
			for _, p := range c.loose {
				put(p)
			}
			for p, id := range c.paths {
				at[abs(p)] = id
			}
			store := &database.MockStore{
				BookFilesAtPathFunc: func(p string) ([]database.BookFile, error) {
					if c.broken {
						return nil, database.ErrBookFilesAtPathUnavailable
					}
					if id := held[p]; id != "" {
						return []database.BookFile{{BookID: id, FilePath: p}}, nil
					}
					return nil, nil
				},
				LiveBookIDsAtPathFunc: func(p string) ([]string, error) {
					if id := at[p]; id != "" {
						return []string{id}, nil
					}
					return nil, nil
				},
			}
			require.Equal(t, abs(c.want), BookPathForFiles(store, "b1", landed, rows))
		})
	}

	t.Run("live-book lookup fails", func(t *testing.T) {
		root := t.TempDir()
		libroot.SetForTest(t, root)
		store := &database.MockStore{LiveBookIDsAtPathFunc: func(string) ([]string, error) { return nil, errors.New("read failed") }}
		landed := []string{filepath.Join(root, "A/1.mp3"), filepath.Join(root, "A/2.mp3")}
		require.Equal(t, landed[0], BookPathForFiles(store, "b1", landed, nil))
	})
}

// A one-file book whose own path is a folder (an iTunes import) lands as a
// directory. Its library copy must be pointed at the file, not at a target
// folder that may hold other books.
func TestCreateOrganizedVersion_OneFileDirectoryLandingKeepsTheFile(t *testing.T) {
	store := newLandingTestStore(t)
	root := t.TempDir()
	libroot.SetForTest(t, root)
	config.ReplaceForTest(config.Config{})

	src := filepath.Join(t.TempDir(), "book.mp3")
	dst := filepath.Join(root, "Unknown Author", "Prologue", "Prologue.mp3")
	require.NoError(t, os.MkdirAll(filepath.Dir(dst), 0o755))
	require.NoError(t, os.WriteFile(src, []byte("audio"), 0o600))
	require.NoError(t, os.WriteFile(dst, []byte("audio"), 0o600))
	book, err := store.CreateBook(&database.Book{Title: "Prologue", FilePath: filepath.Dir(src)})
	require.NoError(t, err)
	require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: book.ID, FilePath: src}))

	created, err := svcCreateOrganized(t, store, book, &Landing{
		Path: filepath.Dir(dst), Files: map[string]string{src: dst}, Created: []string{dst},
	})
	require.NoError(t, err)
	require.Equal(t, dst, created.FilePath)
}

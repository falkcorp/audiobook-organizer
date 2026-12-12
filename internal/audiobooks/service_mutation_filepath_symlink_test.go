// file: internal/audiobooks/service_mutation_filepath_symlink_test.go
// guid: 1978abc2-3feb-47bb-ba20-6176a8b4246c

package audiobooks

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/fileops"
)

// An edit that moves a book's FilePath is gated by the allow-list, and a path
// that is a link out of it is refused like one that is spelled outside it; a
// link that stays inside is accepted.
func TestUpdateAudiobook_FilePathThroughLinkOutOfAllowListIsRefused(t *testing.T) {
	ps, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)

	lib, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	outsideDir, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	_ := roots.AddImportRootForTest(t, lib, "Gotham Library")

	outside := filepath.Join(outsideDir, "Joker Origin.m4b")
	require.NoError(t, os.WriteFile(outside, []byte("x"), 0o644))
	if fileops.IsAllowedPath(outside, []roots.ImportRoot{{Path: lib}}) {
		t.Skipf("TMPDIR %q is under a default allow-list prefix, so nothing is outside it", outsideDir)
	}
	inside := filepath.Join(lib, "Batman Year One.m4b")
	require.NoError(t, os.WriteFile(inside, []byte("x"), 0o644))
	escaping := filepath.Join(lib, "Escape.m4b")
	require.NoError(t, os.Symlink(outside, escaping))
	staying := filepath.Join(lib, "Alias.m4b")
	require.NoError(t, os.Symlink(inside, staying))

	book, err := ps.CreateBook(&database.Book{Title: "Batman Year One", FilePath: inside})
	require.NoError(t, err)
	svc := NewAudiobookService(ps)
	update := func(p string) error {
		_, err := svc.UpdateAudiobook(context.Background(), book.ID, &UpdateAudiobookRequest{
			Updates: &AudiobookUpdate{Book: &database.Book{FilePath: p}},
		})
		return err
	}

	err = update(escaping)
	require.Error(t, err)
	require.Contains(t, err.Error(), "not in an allowed directory")
	require.NotContains(t, err.Error(), outsideDir)
	got, err := ps.GetBookByID(book.ID)
	require.NoError(t, err)
	require.Equal(t, inside, got.FilePath, "a refused edit must not change the stored path")

	require.NoError(t, update(staying))
	got, err = ps.GetBookByID(book.ID)
	require.NoError(t, err)
	require.Equal(t, staying, got.FilePath)
}

// file: internal/organizer/place_test.go
// guid: a168525a-82b4-44d6-b9f7-0bf67e6c9aa5

package organizer

import (
	"io/fs"
	"os"
	"path/filepath"
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/stretchr/testify/require"
)

// removeDirOnce removes each target directory just before the first attempt
// into it, as a concurrent rollback that found it empty would.
func removeDirOnce(t *testing.T) *int {
	t.Helper()
	removed := 0
	t.Cleanup(func() { beforePlace = nil })
	beforePlace = func(dst string) {
		if removed == 0 && os.Remove(filepath.Dir(dst)) == nil {
			removed++
		}
	}
	return &removed
}

func TestOrganize_SingleFileSurvivesItsTargetDirBeingRemoved(t *testing.T) {
	for _, strategy := range []string{"copy", "hardlink", "symlink", "auto"} {
		t.Run(strategy, func(t *testing.T) {
			tmp := t.TempDir()
			src := filepath.Join(tmp, "source", "book.m4b")
			require.NoError(t, os.MkdirAll(filepath.Dir(src), 0o755))
			require.NoError(t, os.WriteFile(src, []byte("audio"), 0o644))
			libroot.SetForTest(t, filepath.Join(tmp, "library"))
			org := NewOrganizer(&config.Config{
				FolderNamingPattern: "{author}", FileNamingPattern: "{title}",
				OrganizationStrategy: strategy,
			}, nil)
			removed := removeDirOnce(t)

			target, _, err := org.OrganizeBook(&database.Book{Title: "T", FilePath: src, Author: &database.Author{Name: "A"}})
			require.NoError(t, err)
			require.Equal(t, 1, *removed, "the directory must have been removed under the first attempt")
			got, err := os.ReadFile(target)
			require.NoError(t, err)
			require.Equal(t, "audio", string(got))
		})
	}
}

func TestRenameFiles_SurvivesItsTargetDirBeingRemoved(t *testing.T) {
	dir := t.TempDir()
	src := filepath.Join(dir, "old", "book.m4b")
	dst := filepath.Join(dir, "new", "book.m4b")
	require.NoError(t, os.MkdirAll(filepath.Dir(src), 0o755))
	require.NoError(t, os.WriteFile(src, []byte("audio"), 0o644))
	removed := removeDirOnce(t)

	result, err := RenameFiles([]FileRenameEntry{{SegmentID: "s1", SourcePath: src, TargetPath: dst}}, nil)
	require.NoError(t, err)
	require.Len(t, result.Succeeded, 1)
	require.Equal(t, 1, *removed)
}

// A source that is gone is the real error: no retry, and no directory is made.
func TestPlaceRecreatingDir_MissingSourceIsNotRetried(t *testing.T) {
	dir := t.TempDir()
	dst := filepath.Join(dir, "new", "book.m4b")
	calls := 0
	err := placeRecreatingDir(filepath.Join(dir, "gone"), dst, func() error {
		calls++
		return &os.PathError{Op: "open", Path: "gone", Err: fs.ErrNotExist}
	})
	require.ErrorIs(t, err, fs.ErrNotExist)
	require.Equal(t, 1, calls)
	_, serr := os.Stat(filepath.Dir(dst))
	require.ErrorIs(t, serr, fs.ErrNotExist)
}

func TestOrganize_DirectoryBookSurvivesItsTargetDirBeingRemoved(t *testing.T) {
	tmp := t.TempDir()
	srcDir := filepath.Join(tmp, "source", "book")
	require.NoError(t, os.MkdirAll(srcDir, 0o755))
	var files []database.BookFile
	for i, name := range []string{"01.m4b", "02.m4b"} {
		p := filepath.Join(srcDir, name)
		require.NoError(t, os.WriteFile(p, []byte(name), 0o644))
		files = append(files, database.BookFile{ID: name, BookID: "b1", FilePath: p, Format: "m4b", TrackNumber: i + 1})
	}
	libroot.SetForTest(t, filepath.Join(tmp, "library"))
	org := NewOrganizer(&config.Config{
		FolderNamingPattern: "{author}/{title}", FileNamingPattern: "{title}",
		OrganizationStrategy: "copy",
	}, nil)
	removed := removeDirOnce(t)

	landing, err := org.OrganizeBookDirectory(&database.Book{ID: "b1", Title: "T", FilePath: srcDir, Author: &database.Author{Name: "A"}}, files)
	require.NoError(t, err)
	require.Equal(t, 1, *removed)
	require.Len(t, landing.Created, 2)
	for src, dst := range landing.Files {
		got, rerr := os.ReadFile(dst)
		require.NoError(t, rerr)
		require.Equal(t, filepath.Base(src), string(got))
	}
}

// The in-place move makes the target directory too, for one file and for many.
func TestReOrganizeInPlace_SurvivesItsTargetDirBeingRemoved(t *testing.T) {
	t.Run("single file", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		src := filepath.Join(root, "incoming", "one.mp3")
		b := addInPlaceBook(t, store, "solo", "Solo", src, []byte("audio"), nil, 0)
		removed := removeDirOnce(t)

		landing, err := svc.OrganizeOneBook(svc.newOrganizer(), b, &noopLogger{})
		require.NoError(t, err)
		require.Equal(t, 1, *removed)
		got, err := os.ReadFile(landing.Path)
		require.NoError(t, err)
		require.Equal(t, "audio", string(got))
	})
	t.Run("multiple files", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		b, first, second := multiFileBook(t, store, root, "Many")
		removed := removeDirOnce(t)

		landing, err := svc.OrganizeOneBook(svc.newOrganizer(), b, &noopLogger{})
		require.NoError(t, err)
		require.Equal(t, 1, *removed)
		require.Len(t, landing.FileMoves, 2)
		for _, p := range []string{first, second} {
			_, serr := os.Lstat(p)
			require.ErrorIs(t, serr, fs.ErrNotExist)
		}
	})
}

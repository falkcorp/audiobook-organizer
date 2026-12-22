// file: internal/metafetch/apply_other_copy_rename_test.go
// guid: 93e525e8-75ae-4eda-89bf-792f97f78e77

package metafetch

import (
	"context"
	"path/filepath"
	"sync"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
)

// otherCopyFixture is a protected original ("orig", outside root_dir) whose
// version group holds a live library copy ("copy") in a folder the naming
// pattern would rename. The copy is another book row, and nothing its rows say
// proves whose audio its files hold: hash and size are inherited when it is
// made. So file work asked for "orig" must leave those files where they are.
type otherCopyFixture struct {
	svc       *Service
	copyDir   string
	copyPaths []string

	mu     sync.Mutex
	books  map[string]*database.Book
	files  map[string][]database.BookFile
	tagged []string
}

func newOtherCopyFixture(t *testing.T) *otherCopyFixture {
	t.Helper()
	orig := config.Snapshot()
	t.Cleanup(func() { config.ReplaceForTest(orig) })
	root, outside := t.TempDir(), t.TempDir()
	config.SetForTest(func(c *config.Config) {
		libroot.SetForTest(t, root)
		c.AutoRenameOnApply = true
		c.AutoWriteTagsOnApply = true
		c.FolderNamingPattern = "{author}/{title}"
		c.FileNamingPattern = "{title} - {track:02d}"
	})

	rows := func(book, dir string) []database.BookFile {
		var out []database.BookFile
		for i, name := range []string{"01.mp3", "02.mp3"} {
			p := filepath.Join(dir, name)
			writeFile(t, p, book+name)
			out = append(out, database.BookFile{ID: book + name, BookID: book, FilePath: p,
				Format: "mp3", TrackNumber: i + 1, FileSize: int64(len(book + name))})
		}
		return out
	}
	origDir := filepath.Join(outside, "iTunes Media", "Year One") // a protected folder
	f := &otherCopyFixture{copyDir: filepath.Join(root, "Unknown Author", "Prologue")}
	author := &database.Author{ID: 1, Name: "Alfred Pennyworth"}
	vg := "vg-1"
	f.books = map[string]*database.Book{
		"orig": {ID: "orig", Title: "Year One", FilePath: origDir, VersionGroupID: &vg, Author: author},
		"copy": {ID: "copy", Title: "Year One", FilePath: f.copyDir, VersionGroupID: &vg, Author: author},
	}
	f.files = map[string][]database.BookFile{"orig": rows("orig", origDir), "copy": rows("copy", f.copyDir)}
	for _, r := range f.files["copy"] {
		f.copyPaths = append(f.copyPaths, r.FilePath)
	}

	f.svc = NewService(&database.MockStore{
		GetBookByIDFunc: func(id string) (*database.Book, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			b, ok := f.books[id]
			if !ok {
				return nil, nil
			}
			c := *b
			return &c, nil
		},
		GetBooksByVersionGroupFunc: func(string) ([]database.Book, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return []database.Book{*f.books["orig"], *f.books["copy"]}, nil
		},
		UpdateBookFunc: func(id string, b *database.Book) (*database.Book, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			c := *b
			f.books[id] = &c
			return b, nil
		},
		GetBookFilesFunc: func(id string) ([]database.BookFile, error) {
			f.mu.Lock()
			defer f.mu.Unlock()
			return append([]database.BookFile(nil), f.files[id]...), nil
		},
		UpdateBookFileFunc: func(id string, bf *database.BookFile) error {
			f.mu.Lock()
			defer f.mu.Unlock()
			for _, rows := range f.files {
				for i := range rows {
					if rows[i].ID == id {
						rows[i] = *bf
					}
				}
			}
			return nil
		},
	})
	require.True(t, f.svc.isProtectedPath(origDir), "fixture: the original must be protected, or it is its own target")
	f.svc.tagWriter = func(_ context.Context, id string) (int, error) {
		f.mu.Lock()
		defer f.mu.Unlock()
		f.tagged = append(f.tagged, id)
		return 1, nil
	}
	return f
}

func (f *otherCopyFixture) requireCopyNotMoved(t *testing.T) {
	t.Helper()
	f.mu.Lock()
	defer f.mu.Unlock()
	require.Equal(t, f.copyDir, f.books["copy"].FilePath, "the other book's path changed")
	for i, p := range f.copyPaths {
		require.FileExists(t, p, "the other book's file was renamed")
		require.Equal(t, p, f.files["copy"][i].FilePath, "the other book's file row changed")
	}
}

// Applying metadata to a protected original must not rename its library copy's
// files. Until 2026-12-22 the apply ran the whole rename pipeline on the copy.
func TestApplyFileWork_NeverRenamesAnotherBooksFiles(t *testing.T) {
	for _, intent := range []FetchIntent{Interactive, Unattended} {
		f := newOtherCopyFixture(t)
		require.NoError(t, f.svc.FinishApplyFileWork(context.Background(), "orig", "", true, true, intent, nil))
		f.requireCopyNotMoved(t)
		require.Len(t, f.tagged, 1, "the tags are still written, once")
	}
}

// A naming pattern that cannot place the copy's files is no reason to fail an
// apply that will not rename them.
func TestApplyFileWork_UnplannableCopyStillGetsTags(t *testing.T) {
	f := newOtherCopyFixture(t)
	config.SetForTest(func(c *config.Config) { c.FileNamingPattern = "{title} - {track:x}" })
	require.NoError(t, f.svc.FinishApplyFileWork(context.Background(), "orig", "", true, true, Interactive, nil))
	f.requireCopyNotMoved(t)
	require.Len(t, f.tagged, 1)
	require.NoError(t, f.svc.RenameOnlyPreflight("orig"), "nothing would be renamed, so nothing is refused")
}

// The rename asked for by name (Save to Files) says that
// it left the copy alone, so its caller does not report a rename.
func TestRenameOnly_NeverRenamesAnotherBooksFiles(t *testing.T) {
	f := newOtherCopyFixture(t)
	err := f.svc.RunApplyPipelineRenameOnly(context.Background(), "orig", nil, Interactive)
	f.requireCopyNotMoved(t)
	require.ErrorIs(t, err, ErrRenameOtherBook)
	require.ErrorContains(t, err, "copy", "the error names the book to organize instead")
}

// The preview says what the apply does: nothing moves, and why.
func TestApplyPreview_ShowsNoRenameOfAnotherBooksFiles(t *testing.T) {
	f := newOtherCopyFixture(t)
	pv, err := f.svc.PreviewMetadataCandidateWithOptions("orig", MetadataCandidate{Title: "Batman: Year One"}, true, ApplyOptions{})
	require.NoError(t, err)
	require.False(t, pv.Rename.WouldRename)
	require.Empty(t, pv.Rename.Moves)
	require.Empty(t, pv.Rename.Blocking)
	require.Equal(t, "copy", pv.Rename.TargetBookID)
	require.NotEmpty(t, pv.Rename.Reason)
}

// Control: file work asked for the copy itself still renames it.
func TestApplyFileWork_StillRenamesTheBooksOwnFiles(t *testing.T) {
	f := newOtherCopyFixture(t)
	require.NoError(t, f.svc.FinishApplyFileWork(context.Background(), "copy", "", true, true, Interactive, nil))
	for _, p := range f.copyPaths {
		require.NoFileExists(t, p)
	}
	require.Equal(t, filepath.Join(libroot.Dir(), "Alfred Pennyworth", "Year One"), f.books["copy"].FilePath)
}

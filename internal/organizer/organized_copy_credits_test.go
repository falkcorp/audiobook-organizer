// file: internal/organizer/organized_copy_credits_test.go
// guid: 9b1e4d62-8a37-4c05-b7f3-1d6a2e8c5f90

package organizer

import (
	"errors"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
)

// creditReadFails is a store whose read of the source's author credits fails.
type creditReadFails struct{ *database.PebbleStore }

func (creditReadFails) GetBookAuthors(string) ([]database.BookAuthor, error) {
	return nil, errors.New("credits read failed")
}

// organizeOneCreditedBook lands one file and organizes src into a copy, for
// the credit tests below. seed creates the source book.
func organizeOneCreditedBook(t *testing.T, store *database.PebbleStore, wrap func(*database.PebbleStore) Store,
	seed func(srcDir string, authorID int) *database.Book) *database.Book {
	t.Helper()
	rootDir := t.TempDir()
	libroot.SetDirForTest(rootDir)
	config.ReplaceForTest(config.Config{})
	srcDir := t.TempDir()
	src := filepath.Join(srcDir, "ch01.mp3")
	require.NoError(t, os.WriteFile(src, []byte("audio"), 0o644))
	targetDir := filepath.Join(rootDir, "Author", "Title")
	require.NoError(t, os.MkdirAll(targetDir, 0o775))
	dst := filepath.Join(targetDir, "Title - 01.mp3")
	require.NoError(t, os.WriteFile(dst, []byte("audio"), 0o644))

	author, err := store.CreateAuthor("Bruce Wayne")
	require.NoError(t, err)
	book := seed(srcDir, author.ID)
	require.NoError(t, store.CreateBookFile(&database.BookFile{BookID: book.ID, FilePath: src, TrackNumber: 1}))

	created, err := NewService(wrap(store)).CreateOrganizedVersion(book,
		&Landing{Path: targetDir, Files: map[string]string{src: dst}, Created: []string{dst}}, "", &noopLogger{})
	require.NoError(t, err)
	require.NotNil(t, created)
	return created
}

// The organized copy is credited exactly as its source is. A source whose
// credit row is empty although AuthorID names a creditable author is what a
// credit guard (the owner's hands-off books, a person-locked author) leaves; the
// copy must not be credited by CreateBook's own AuthorID fill.
func TestCreateOrganizedVersion_SourceWithNoCreditsGivesTheCopyNone(t *testing.T) {
	store := newLandingTestStore(t)
	created := organizeOneCreditedBook(t, store, func(s *database.PebbleStore) Store { return s },
		func(srcDir string, authorID int) *database.Book {
			b, err := store.SeedLegacyUncreditedBookForTest(&database.Book{Title: "Title", FilePath: srcDir, AuthorID: &authorID})
			require.NoError(t, err)
			rows, err := store.GetBookAuthors(b.ID)
			require.NoError(t, err)
			require.Empty(t, rows, "test setup: the source's credit row is empty")
			return b
		})
	rows, err := store.GetBookAuthors(created.ID)
	require.NoError(t, err)
	require.Empty(t, rows, "the organized copy must not be credited what its source is not")
}

// A read of the source's credits that fails is not "none": the copy is created
// uncredited (and the organize logs it) rather than credited from AuthorID
// without knowing what the source holds.
func TestCreateOrganizedVersion_UnreadableSourceCreditsGiveTheCopyNone(t *testing.T) {
	store := newLandingTestStore(t)
	created := organizeOneCreditedBook(t, store, func(s *database.PebbleStore) Store { return creditReadFails{s} },
		func(srcDir string, authorID int) *database.Book {
			b, err := store.CreateBook(&database.Book{Title: "Title", FilePath: srcDir, AuthorID: &authorID})
			require.NoError(t, err)
			return b
		})
	rows, err := store.GetBookAuthors(created.ID)
	require.NoError(t, err)
	require.Empty(t, rows)
}

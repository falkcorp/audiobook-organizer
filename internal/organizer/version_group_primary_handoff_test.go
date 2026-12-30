// file: internal/organizer/version_group_primary_handoff_test.go
// guid: 1f6d8a43-7b2e-4c95-9d10-e3a4b7c58f26

package organizer

import (
	"context"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary/vptest"
)

// An incumbent primary ABS cannot show (not organized, no files on disk) no
// longer wins by default: the new library copy takes the primary and the
// incumbent is demoted, so the group still has exactly one.
func TestCreateOrganizedVersion_TakesPrimaryFromIneligibleIncumbent(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })
	svc := NewService(f.S)

	incumbent := f.Book(t, vptest.Spec{ID: "inc", Group: "g", Primary: "true", State: "imported", NoFile: true})
	source := f.Book(t, vptest.Spec{ID: "src", Group: "g", Primary: "false", State: "imported", Outside: true})
	src, err := f.S.GetBookByID(source)
	require.NoError(t, err)

	newPath := filepath.Join(f.Root, "Real Author", "Book", "book.m4b")
	require.NoError(t, os.MkdirAll(filepath.Dir(newPath), 0o755))
	require.NoError(t, os.WriteFile(newPath, []byte("m4b"), 0o644))
	created, err := svc.CreateOrganizedVersion(src, &Landing{Path: newPath}, "", &noopLogger{})
	require.NoError(t, err)

	f.RequireSinglePrimary(t, "g", created.ID)
	require.Equal(t, "false", f.Flag(t, incumbent))
}

// An eligible incumbent keeps the primary (the pre-existing rule).
func TestCreateOrganizedVersion_EligibleIncumbentKeepsPrimary(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })
	svc := NewService(f.S)

	incumbent := f.Book(t, vptest.Spec{ID: "inc", Group: "g", Primary: "true"})
	source := f.Book(t, vptest.Spec{ID: "src", Group: "g", Primary: "false", State: "imported", Outside: true})
	src, err := f.S.GetBookByID(source)
	require.NoError(t, err)

	newPath := filepath.Join(f.Root, "Unknown Author", "Book", "book.m4b")
	require.NoError(t, os.MkdirAll(filepath.Dir(newPath), 0o755))
	require.NoError(t, os.WriteFile(newPath, []byte("m4b"), 0o644))
	_, err = svc.CreateOrganizedVersion(src, &Landing{Path: newPath}, "", &noopLogger{})
	require.NoError(t, err)
	f.RequireSinglePrimary(t, "g", incumbent)
}

// groupReadFailStore fails the version-group read.
type groupReadFailStore struct{ *database.PebbleStore }

func (groupReadFailStore) GetBooksByVersionGroup(string) ([]database.Book, error) {
	return nil, os.ErrPermission
}

// A failed version-group read refuses the organize instead of creating a
// possibly second primary, and removes the file it landed.
func TestCreateOrganizedVersion_GroupReadFailureRefuses(t *testing.T) {
	f := vptest.New(t)
	prev := libroot.Dir()
	config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(f.Root) })
	t.Cleanup(func() { config.SetForTest(func(c *config.Config) { libroot.SetDirForTest(prev) }) })
	svc := NewService(groupReadFailStore{f.S})
	source := f.Book(t, vptest.Spec{ID: "src", Group: "g", Primary: "true", State: "imported"})
	src, err := f.S.GetBookByID(source)
	require.NoError(t, err)

	newPath := filepath.Join(f.Root, "Author", "Book", "landed.m4b")
	require.NoError(t, os.MkdirAll(filepath.Dir(newPath), 0o755))
	require.NoError(t, os.WriteFile(newPath, []byte("m4b"), 0o644))
	_, err = svc.CreateOrganizedVersion(src, &Landing{Path: newPath, Created: []string{newPath}}, "", &noopLogger{})
	require.Error(t, err)
	require.Equal(t, "true", f.Flag(t, source), "the source is not demoted")
	_, statErr := os.Stat(newPath)
	require.True(t, os.IsNotExist(statErr), "the landed file is rolled back")
}

// groupBook puts a book on disk at path as a member of group g.
func groupBook(t *testing.T, store *database.PebbleStore, id, path, state string, primary bool) *database.Book {
	t.Helper()
	b := addInPlaceBook(t, store, id, "Title", path, filled(64, byte(len(id))), nil, 0)
	g := "g"
	_, err := store.ModifyBook(b.ID, func(b *database.Book) error {
		b.VersionGroupID, b.LibraryState, b.IsPrimaryVersion = &g, &state, &primary
		return nil
	})
	require.NoError(t, err)
	return b
}

// Issue #6105: a book is listed only through its group's primary. A group held
// without one gets it when organize makes a member "organized", on every path.
func TestOrganizeInPlace_GivesTheGroupItsPrimary(t *testing.T) {
	primaries := func(t *testing.T, store *database.PebbleStore) []string {
		t.Helper()
		return (&vptest.Fixture{S: store}).LivePrimaries(t, "g")
	}
	inPlace := func(root string) string { return filepath.Join(root, "Some Author", "Title", "Title.mp3") }

	t.Run("already in place", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		b := groupBook(t, store, "b", inPlace(root), "imported", false)
		_, err := svc.ReOrganizeInPlace(b, &noopLogger{})
		require.NoError(t, err)
		require.Equal(t, []string{"b"}, primaries(t, store))
	})
	t.Run("moved", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		b := groupBook(t, store, "b", filepath.Join(root, "incoming", "x.mp3"), "imported", false)
		_, err := svc.ReOrganizeInPlace(b, &noopLogger{})
		require.NoError(t, err)
		require.Equal(t, []string{"b"}, primaries(t, store))
	})
	t.Run("several files, moved", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		b, _, _ := multiFileBook(t, store, root, "Title")
		g, state, primary := "g", "imported", false
		_, err := store.ModifyBook(b.ID, func(b *database.Book) error {
			b.VersionGroupID, b.LibraryState, b.IsPrimaryVersion = &g, &state, &primary
			return nil
		})
		require.NoError(t, err)
		_, err = svc.ReOrganizeInPlace(b, &noopLogger{})
		require.NoError(t, err)
		require.Equal(t, []string{b.ID}, primaries(t, store))
	})
	t.Run("bulk stamp, the outside primary is demoted", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		groupBook(t, store, "outside", filepath.Join(t.TempDir(), "x.mp3"), "imported", true)
		b := groupBook(t, store, "b", inPlace(root), "imported", false)
		require.Equal(t, 1, svc.stampAlreadyCorrect(context.Background(), []database.Book{*b}, "op", &noopLogger{}, true))
		require.Equal(t, []string{"b"}, primaries(t, store))
	})
	t.Run("a listed copy stays the primary", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		groupBook(t, store, "listed", filepath.Join(root, "Some Author", "Old", "Old.mp3"), "organized", true)
		b := groupBook(t, store, "b", inPlace(root), "imported", false)
		_, err := svc.ReOrganizeInPlace(b, &noopLogger{})
		require.NoError(t, err)
		require.Equal(t, []string{"listed"}, primaries(t, store))
	})
	t.Run("a book that was organized already changes nothing", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		b := groupBook(t, store, "b", inPlace(root), "organized", false)
		require.Equal(t, 1, svc.stampAlreadyCorrect(context.Background(), []database.Book{*b}, "op", &noopLogger{}, true))
		require.Empty(t, primaries(t, store))
	})
}

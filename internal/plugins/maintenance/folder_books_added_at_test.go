// file: internal/plugins/maintenance/folder_books_added_at_test.go
// guid: 7c2e9a54-1b8d-4f63-a0e7-5d3b9c6f2e18

package maintenance

import (
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// A work the folder-books fixer builds is made of files the user added with
// the row's folder-books: it lists as added when the first of them was, not
// on the day of the repair (AudioBooth's Recently Added).
func TestFolderBooksFixer_CreatedBookKeepsTheFolderBooksDateAdded(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	older := time.Date(2022, 11, 1, 8, 0, 0, 0, time.UTC)
	newer := time.Date(2023, 5, 1, 8, 0, 0, 0, time.UTC)
	for role, at := range map[string]time.Time{"fb": newer, "fb2": older} {
		_, err := f.s.ModifyBook(f.ids[role], func(b *database.Book) error { b.AddedAt = &at; return nil })
		require.NoError(t, err)
	}

	row := f.fbSingleRow(t, "op-plan")
	require.True(t, row.Applicable(), "skipped: %s %s", row.Skipped, row.SkipReason)
	out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)

	created, err := f.s.GetBookByFilePath(f.path(filepath.Join(fbITunes, "Alfred Pennyworth", "Zero Year")))
	require.NoError(t, err)
	require.NotNil(t, created)
	require.NotNil(t, created.AddedAt, "the created book inherits a date added")
	require.True(t, created.AddedAt.Equal(older), "AddedAt = %v, want the earliest folder-book's %v", created.AddedAt, older)
	require.True(t, created.CreatedAt.After(newer), "its own created_at is the repair's")
}

// One of the folder-books was hidden: the work built from them holds its
// audio, so it is hidden too.
func TestFolderBooksFixer_CreatedBookKeepsTheNarrowestVisibility(t *testing.T) {
	f := newGlobalRootFragFixture(t)
	f.seedAlfredShelf(t, fbITunes, "endgame")
	_, err := f.s.ModifyBook(f.ids["fb2"], func(b *database.Book) error {
		b.HiddenFromOthers, b.SharedWith = true, []string{"u1"}
		return nil
	})
	require.NoError(t, err)

	row := f.fbSingleRow(t, "op-plan")
	require.True(t, row.Applicable(), "skipped: %s %s", row.Skipped, row.SkipReason)
	out := f.fbApply(t, "op-plan", "op-apply", []string{row.RowID})
	require.Equal(t, 1, out.Applied, "%+v", out.Rows)

	created, err := f.s.GetBookByFilePath(f.path(filepath.Join(fbITunes, "Alfred Pennyworth", "Zero Year")))
	require.NoError(t, err)
	require.NotNil(t, created)
	require.True(t, created.HiddenFromOthers)
	require.Equal(t, []string{"u1"}, created.SharedWith)
}

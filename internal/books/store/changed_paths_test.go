// file: internal/books/store/changed_paths_test.go
// guid: 0fe15441-c81b-4198-ba90-fafe8a63cf64

package store

import (
	"context"
	"fmt"
	"testing"

	"github.com/stretchr/testify/require"
)

// The comparison against a copy of the store: renames, records that moved to
// another book, deleted and new records, books without file records, and a
// path another record still holds.
func TestPathsChangedSince(t *testing.T) {
	ctx := context.Background()
	rig := newRelocationRig(t, false)
	s := rig.store
	for i := range 40 { // enough books for the range to be cut into shards
		id := fmt.Sprintf("filler-%02d", i)
		_, err := s.CreateBook(&Book{ID: id, Title: id, FilePath: "/g/" + id})
		require.NoError(t, err)
		require.NoError(t, s.CreateBookFile(&BookFile{ID: "f-" + id, BookID: id, FilePath: "/g/" + id + "/1.mp3"}))
	}
	for _, id := range []string{"bruce", "selina", "alfred"} {
		_, err := s.CreateBook(&Book{ID: id, Title: id, FilePath: "/g/" + id})
		require.NoError(t, err)
	}
	for _, f := range []BookFile{
		{ID: "renamed", BookID: "bruce", FilePath: "/g/bruce/1.mp3", FileSize: 11},
		{ID: "retagged", BookID: "bruce", FilePath: "/g/bruce/2.mp3"},
		{ID: "gone", BookID: "bruce", FilePath: "/g/bruce/3.mp3", Missing: true},
		{ID: "rebooked", BookID: "bruce", FilePath: "/g/bruce/4.mp3"},
		{ID: "adopter", BookID: "bruce", FilePath: "/g/bruce/5.mp3"},
	} {
		require.NoError(t, s.CreateBookFile(&f))
	}

	dir := t.TempDir() + "/point"
	require.NoError(t, rig.admin.Checkpoint(ctx, dir))
	ro, err := rig.admin.OpenReadOnly(ctx, dir)
	require.NoError(t, err)
	defer func() { require.NoError(t, ro.Close()) }()
	old, err := ro.Legacy(BooksOwner)
	require.NoError(t, err)

	got, err := s.PathsChangedSince(ctx, old)
	require.NoError(t, err)
	require.Empty(t, got)

	set := func(id string, fn func(*BookFile)) {
		_, err := s.ModifyBookFile("bruce", id, func(f *BookFile) error { fn(f); return nil })
		require.NoError(t, err)
	}
	set("renamed", func(f *BookFile) { f.FilePath = "/new/1.mp3" })
	set("retagged", func(f *BookFile) { f.FileSize = 5 })
	set("adopter", func(f *BookFile) { f.FilePath = "/g/filler-07/1.mp3" })
	require.NoError(t, s.DeleteBookFile("gone"))
	require.NoError(t, s.MoveBookFilesToBook([]string{"rebooked"}, "bruce", "selina"))
	_, err = s.ModifyBookFile("selina", "rebooked", func(f *BookFile) error { f.FilePath = "/new/4.mp3"; return nil })
	require.NoError(t, err)
	require.NoError(t, s.CreateBookFile(&BookFile{ID: "new", BookID: "selina", FilePath: "/g/selina/1.mp3"}))
	for _, id := range []string{"alfred", "bruce"} {
		_, err = s.ModifyBook(id, func(b *Book) error { b.FilePath = "/new/" + id; return nil })
		require.NoError(t, err)
	}

	got, err = s.PathsChangedSince(ctx, old)
	require.NoError(t, err)
	require.ElementsMatch(t, []ChangedPath{
		{BookID: "bruce", FileID: "renamed", Old: "/g/bruce/1.mp3", New: "/new/1.mp3", OldSize: 11},
		{BookID: "bruce", FileID: "gone", Old: "/g/bruce/3.mp3", OldMissing: true},
		{BookID: "bruce", FileID: "rebooked", Old: "/g/bruce/4.mp3", New: "/new/4.mp3"},
		{BookID: "bruce", FileID: "adopter", Old: "/g/bruce/5.mp3", New: "/g/filler-07/1.mp3", NewHeld: true},
		{BookID: "alfred", Old: "/g/alfred", New: "/new/alfred"},
	}, got)
}

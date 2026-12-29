// file: internal/metafetch/write_hold_test.go
// guid: 753a840d-9479-423d-920f-b8e68c562b2d

package metafetch

import (
	"context"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
)

// copyOf creates a one-file book in version group g.
func (f *editedBookFixture) copyOf(t *testing.T, title, g, name string) *database.Book {
	t.Helper()
	p := filepath.Join(f.dir, name)
	b, err := f.store.CreateBook(&database.Book{Title: title, FilePath: p, VersionGroupID: &g})
	require.NoError(t, err)
	require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: b.ID, FilePath: p}))
	return b
}

func (f *editedBookFixture) hold(t *testing.T, b *database.Book) {
	t.Helper()
	require.NoError(t, f.store.AddBookTag(b.ID, policy.TagNoWriteback))
}

func TestWriteBackHeld_IsTheTaggedBookAndWhoeverSharesItsFile(t *testing.T) {
	f := newEditedBookFixture(t, "a.mp3", "b.mp3", "c.mp3")
	held := f.copyOf(t, "Held", "g1", "a.mp3")
	sibling := f.copyOf(t, "Its copy", "g1", "b.mp3")
	other := f.copyOf(t, "Other", "g2", "c.mp3")
	f.hold(t, held)
	check := func(b *database.Book, want bool) {
		t.Helper()
		got, err := f.svc.WriteBackHeld(b.ID)
		require.NoError(t, err)
		require.Equal(t, want, got, b.Title)
	}
	check(held, true)
	check(sibling, false)
	check(other, false)

	require.NoError(t, f.store.CreateBookFile(&database.BookFile{BookID: other.ID, FilePath: filepath.Join(f.dir, "a.mp3")}))
	check(other, true)

	require.NoError(t, f.store.RemoveBookTag(held.ID, policy.TagNoWriteback))
	check(held, false)
	check(other, false)
}

// The write of an untagged copy reaches its own file only: not the held copy's,
// and not the group's other copies, which may be other recordings.
func TestWriteBack_AGroupWithAHeldCopyIsWrittenOneBookAtATime(t *testing.T) {
	f := newEditedBookFixture(t, "a.mp3", "b.mp3", "c.mp3")
	held := f.copyOf(t, "Held", "g1", "a.mp3")
	b := f.copyOf(t, "Written", "g1", "b.mp3")
	f.copyOf(t, "Third", "g1", "c.mp3")
	for _, intent := range []FetchIntent{Unattended, Interactive} {
		f.w.byFile = map[string]map[string]any{}
		_, err := f.svc.WriteBackMetadataForBook(b.ID, intent)
		require.NoError(t, err)
		require.Equal(t, []string{"a.mp3", "b.mp3", "c.mp3"}, f.w.files(), "no hold: every copy, %s", intent)
	}
	f.hold(t, held)
	for _, intent := range []FetchIntent{Unattended, Interactive} {
		f.w.byFile = map[string]map[string]any{}
		_, err := f.svc.WriteBackMetadataForBook(b.ID, intent)
		require.NoError(t, err)
		require.Equal(t, []string{"b.mp3"}, f.w.files(), intent.String())
	}
}

// A person's own write or edit of a held book goes ahead; a job's does not.
func TestWriteBack_HeldBookByIntent(t *testing.T) {
	f := newEditedBookFixture(t, "a.mp3")
	b := f.copyOf(t, "Held", "g1", "a.mp3")
	f.hold(t, b)

	_, err := f.svc.WriteBackMetadataForBook(b.ID, Unattended)
	require.ErrorIs(t, err, ErrWriteBackHeld)
	_, err = f.svc.WriteBackEditedBook(context.Background(), b.ID, Unattended)
	require.ErrorIs(t, err, ErrWriteBackHeld)
	require.Empty(t, f.w.files())
	row, err := f.store.GetBookByID(b.ID)
	require.NoError(t, err)
	require.Nil(t, row.LastWrittenAt, "it stays pending")

	_, err = f.svc.WriteBackEditedBook(context.Background(), b.ID, Interactive)
	require.NoError(t, err)
	require.Equal(t, []string{"a.mp3"}, f.w.files())
}

func TestFileWork_UnattendedLeavesAHeldBooksFilesAlone(t *testing.T) {
	newHeld := func(t *testing.T) *intentFixture {
		f := newIntentFixture(t, nil)
		f.svc.db.(*database.MockStore).GetBooksByTagFunc = func(string) ([]string, error) { return []string{"b1"}, nil }
		return f
	}
	idle := func(t *testing.T, f *intentFixture) {
		t.Helper()
		require.False(t, f.moved(t), "no rename")
		require.Zero(t, f.tags.Load(), "no tags")
	}
	ctx := context.Background()
	t.Run("apply", func(t *testing.T) {
		f := newHeld(t)
		require.NoError(t, f.svc.FinishApplyFileWork(ctx, "b1", "", true, true, Unattended, nil), "the apply itself landed")
		idle(t, f)
	})
	t.Run("auto-fetch", func(t *testing.T) {
		f := newHeld(t)
		require.NoError(t, f.svc.FinishAutoFetchFileWork(ctx, "b1", "", true, Unattended))
		idle(t, f)
	})
	t.Run("file I/O", func(t *testing.T) {
		f := newHeld(t)
		require.ErrorIs(t, f.svc.ApplyMetadataFileIO(ctx, "b1", Unattended), ErrWriteBackHeld)
		idle(t, f)
	})
	t.Run("rename only", func(t *testing.T) {
		f := newHeld(t)
		require.ErrorIs(t, f.svc.RunApplyPipelineRenameOnly(ctx, "b1", nil, Unattended), ErrWriteBackHeld)
		idle(t, f)
	})
	t.Run("a person's apply", func(t *testing.T) {
		f := newHeld(t)
		require.NoError(t, f.svc.FinishApplyFileWork(ctx, "b1", "", true, true, Interactive, nil))
		require.True(t, f.moved(t))
		require.Equal(t, int64(1), f.tags.Load())
	})
}

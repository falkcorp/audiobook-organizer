// file: internal/organizer/merge_redirect_test.go
// guid: 550e5c8d-5524-4241-bc50-ecf2f505db2c

package organizer

import (
	"context"
	"errors"
	"path/filepath"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
)

// redirectTo gives book the shape a restore from the trash leaves when the
// surviving book still exists: "imported", with its Audiobookshelf item
// forwarding to survivor.
func redirectTo(t *testing.T, store *database.PebbleStore, book, survivor string) {
	t.Helper()
	imported := "imported"
	_, err := store.ModifyBook(book, func(b *database.Book) error { b.LibraryState = &imported; return nil })
	require.NoError(t, err)
	_, err = store.MintOrGetSyncID(book)
	require.NoError(t, err)
	require.NoError(t, store.RecordSyncMerge(book, survivor))
	require.True(t, hasRedirect(t, store, book))
}

func hasRedirect(t *testing.T, store *database.PebbleStore, book string) bool {
	t.Helper()
	r, err := merge.ReadSyncRedirect(store, book)
	require.NoError(t, err)
	return r.Exists
}

// Issue #5948: every way this package makes an existing book "organized" also
// removes the merge redirect a restore left on it. With the redirect the book
// stays hidden in Audiobookshelf and its id opens the survivor.
func TestOrganize_RemovesTheMergeRedirectOfARestoredBook(t *testing.T) {
	survivor := func(t *testing.T, store *database.PebbleStore, root string) {
		addInPlaceBook(t, store, "survivor", "Survivor", filepath.Join(root, "Some Author", "Survivor", "Survivor.mp3"), filled(64, 1), nil, 0)
	}
	requireListed := func(t *testing.T, store *database.PebbleStore, id string) {
		t.Helper()
		require.Equal(t, "organized", *getInPlaceBook(t, store, id).LibraryState)
		require.False(t, hasRedirect(t, store, id), "the book still forwards to the survivor")
	}

	t.Run("already in place", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		survivor(t, store, root)
		b := addInPlaceBook(t, store, "back", "Title", filepath.Join(root, "Some Author", "Title", "Title.mp3"), filled(64, 2), nil, 0)
		require.Equal(t, b.FilePath, targetFor(t, svc, b))
		redirectTo(t, store, b.ID, "survivor")
		_, err := svc.ReOrganizeInPlace(b, &noopLogger{})
		require.NoError(t, err)
		requireListed(t, store, b.ID)
	})
	t.Run("already in place, bulk stamp", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		survivor(t, store, root)
		b := addInPlaceBook(t, store, "back", "Title", filepath.Join(root, "Some Author", "Title", "Title.mp3"), filled(64, 2), nil, 0)
		redirectTo(t, store, b.ID, "survivor")
		require.Equal(t, 1, svc.stampAlreadyCorrect(context.Background(), []database.Book{*b}, "op", &noopLogger{}, true))
		requireListed(t, store, b.ID)
	})
	t.Run("moved, with a row whose file had drifted", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		survivor(t, store, root)
		b := addInPlaceBook(t, store, "back", "Title", filepath.Join(root, "incoming", "x.mp3"), filled(64, 2), nil, 0)
		// The record is stale until the move repairs it, so the decision must
		// read it after the move.
		rows, err := store.GetBookFiles(b.ID)
		require.NoError(t, err)
		rows[0].FilePath, rows[0].Missing = filepath.Join(root, "gone", "x.mp3"), true
		require.NoError(t, store.UpdateBookFile(rows[0].ID, &rows[0]))
		redirectTo(t, store, b.ID, "survivor")
		_, err = svc.ReOrganizeInPlace(b, &noopLogger{})
		require.NoError(t, err)
		requireListed(t, store, b.ID)
	})
	t.Run("several files, moved", func(t *testing.T) {
		svc, store, root := setupInPlace(t)
		survivor(t, store, root)
		b, _, _ := multiFileBook(t, store, root, "Title")
		redirectTo(t, store, b.ID, "survivor")
		_, err := svc.ReOrganizeInPlace(b, &noopLogger{})
		require.NoError(t, err)
		requireListed(t, store, b.ID)
	})
}

// A book that is still marked merged is that other book: its redirect stays.
func TestOrganize_KeepsTheRedirectOfAMergedBook(t *testing.T) {
	svc, store, root := setupInPlace(t)
	addInPlaceBook(t, store, "survivor", "Survivor", filepath.Join(root, "s.mp3"), filled(64, 1), nil, 0)
	b := addInPlaceBook(t, store, "merged", "Title", filepath.Join(root, "Some Author", "Title", "Title.mp3"), filled(64, 2), nil, 0)
	redirectTo(t, store, b.ID, "survivor")
	survivor := "survivor"
	_, err := store.ModifyBook(b.ID, func(b *database.Book) error { b.MergedIntoBookID = &survivor; return nil })
	require.NoError(t, err)
	_, err = svc.stampOrganizeMetadata(b.ID, "op", time.Now())
	require.NoError(t, err)
	require.True(t, hasRedirect(t, store, b.ID))
}

// A failed write leaves the redirect as it was.
func TestOrganize_FailedStampKeepsTheRedirect(t *testing.T) {
	svc, store, root := setupInPlace(t)
	addInPlaceBook(t, store, "survivor", "Survivor", filepath.Join(root, "s.mp3"), filled(64, 1), nil, 0)
	b := addInPlaceBook(t, store, "back", "Title", filepath.Join(root, "Some Author", "Title", "Title.mp3"), filled(64, 2), nil, 0)
	redirectTo(t, store, b.ID, "survivor")
	svc.db = modifyFailStore{store}
	_, err := svc.stampOrganizeMetadata(b.ID, "op", time.Now())
	require.ErrorIs(t, err, errModifyFails)
	require.True(t, hasRedirect(t, store, b.ID))
}

var errModifyFails = errors.New("modify fails")

type modifyFailStore struct{ *database.PebbleStore }

func (modifyFailStore) ModifyBook(string, func(*database.Book) error) (*database.Book, error) {
	return nil, errModifyFails
}

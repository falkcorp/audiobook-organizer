// file: internal/books/store/pebble_store_book_path_owner_test.go
// guid: 8f1c3e57-2a94-4d6b-b0e8-4c7a9d2f5e31

package store

import (
	"context"
	"errors"
	"testing"

	"github.com/cockroachdb/pebble/v2"
	"github.com/stretchr/testify/require"
)

func pathOwner(t *testing.T, s *PebbleStore, path string) string {
	t.Helper()
	b, err := s.GetBookByFilePath(path)
	require.NoError(t, err)
	if b == nil {
		return ""
	}
	return b.ID
}

// A second live book created on an occupied path does not take the first
// book's lookup key; both remain in the multi-valued index.
func TestCreateBook_DoesNotTakePathKeyFromLiveOwner(t *testing.T) {
	s := setupTestPebbleStore(t)
	a, err := s.CreateBook(&Book{Title: "A", FilePath: "/lib/Shared"})
	require.NoError(t, err)
	b, err := s.CreateBook(&Book{Title: "B", FilePath: "/lib/Shared"})
	require.NoError(t, err)

	require.Equal(t, a.ID, pathOwner(t, s, "/lib/Shared"))
	ids, err := s.LiveBookIDsAtPath("/lib/Shared")
	require.NoError(t, err)
	require.ElementsMatch(t, []string{a.ID, b.ID}, ids)
}

// A key naming a trashed book is stale: a new book takes it.
func TestCreateBook_TakesPathKeyFromSoftDeletedOwner(t *testing.T) {
	s := setupTestPebbleStore(t)
	a, err := s.CreateBook(&Book{Title: "A", FilePath: "/lib/Shared"})
	require.NoError(t, err)
	yes := true
	a.MarkedForDeletion = &yes
	_, err = s.UpdateBook(a.ID, a)
	require.NoError(t, err)

	b, err := s.CreateBook(&Book{Title: "B", FilePath: "/lib/Shared"})
	require.NoError(t, err)
	require.Equal(t, b.ID, pathOwner(t, s, "/lib/Shared"))
}

// Moving a book off a path whose key another book owns leaves that key
// alone (compare-and-delete), and moving onto an owned path does not take it.
func TestUpdateBook_PathMoveComparesBeforeDeleting(t *testing.T) {
	s := setupTestPebbleStore(t)
	owner, err := s.CreateBook(&Book{Title: "Owner", FilePath: "/lib/New"})
	require.NoError(t, err)
	guest, err := s.CreateBook(&Book{Title: "Guest", FilePath: "/lib/New"})
	require.NoError(t, err)
	require.Equal(t, owner.ID, pathOwner(t, s, "/lib/New"))

	guest.FilePath = "/lib/Elsewhere"
	_, err = s.UpdateBook(guest.ID, guest)
	require.NoError(t, err)
	require.Equal(t, owner.ID, pathOwner(t, s, "/lib/New"), "guest leaving must not delete the owner's key")
	require.Equal(t, guest.ID, pathOwner(t, s, "/lib/Elsewhere"))

	guest.FilePath = "/lib/New"
	_, err = s.UpdateBook(guest.ID, guest)
	require.NoError(t, err)
	require.Equal(t, owner.ID, pathOwner(t, s, "/lib/New"), "guest arriving must not take the owner's key")
	require.Equal(t, "", pathOwner(t, s, "/lib/Elsewhere"), "guest's own old key is removed")

	// The owner moving away still deletes its own key.
	owner.FilePath = "/lib/Moved"
	_, err = s.UpdateBook(owner.ID, owner)
	require.NoError(t, err)
	require.Equal(t, owner.ID, pathOwner(t, s, "/lib/Moved"))
	require.Equal(t, "", pathOwner(t, s, "/lib/New"))
}

// Deleting a book whose path key another book owns leaves the key alone;
// deleting the owner removes it.
func TestDeleteBook_PathKeyCompareAndDelete(t *testing.T) {
	s := setupTestPebbleStore(t)
	owner, err := s.CreateBook(&Book{Title: "Owner", FilePath: "/lib/New"})
	require.NoError(t, err)
	guest, err := s.CreateBook(&Book{Title: "Guest", FilePath: "/lib/New"})
	require.NoError(t, err)

	require.NoError(t, s.DeleteBook(guest.ID))
	require.Equal(t, owner.ID, pathOwner(t, s, "/lib/New"))

	require.NoError(t, s.DeleteBook(owner.ID))
	require.Equal(t, "", pathOwner(t, s, "/lib/New"))
}

// mergeAway marks a stored book as merged into another, still at its path.
func mergeAway(t *testing.T, s *PebbleStore, id, into string) {
	t.Helper()
	_, err := s.ModifyBook(id, func(b *Book) error {
		b.MergedIntoBookID = &into
		return nil
	})
	require.NoError(t, err)
}

func pathKeyValue(t *testing.T, s *PebbleStore, path string) string {
	t.Helper()
	v, closer, err := s.db.Get(bookPathKey(path))
	if errors.Is(err, pebble.ErrNotFound) {
		return ""
	}
	require.NoError(t, err)
	defer closer.Close()
	return string(v)
}

// A key naming a merged-away book is stale: a book created on or moved onto the
// path takes it.
func TestPathKey_TakenFromMergedAwayOwner(t *testing.T) {
	const path = "/lib/Shared.m4b"
	for _, move := range []bool{false, true} {
		s := setupTestPebbleStore(t)
		kept, err := s.CreateBook(&Book{Title: "Kept", FilePath: "/lib/Kept.m4b"})
		require.NoError(t, err)
		merged, err := s.CreateBook(&Book{Title: "Merged", FilePath: path})
		require.NoError(t, err)
		mergeAway(t, s, merged.ID, kept.ID)
		require.Equal(t, merged.ID, pathOwner(t, s, path), "alone at its path, the merged-away book is still found")

		seed := &Book{Title: "Live", FilePath: path}
		if move {
			seed.FilePath = "/lib/Folder"
		}
		live, err := s.CreateBook(seed)
		require.NoError(t, err)
		if move {
			_, err = s.ModifyBook(live.ID, func(b *Book) error { b.FilePath = path; return nil })
			require.NoError(t, err)
		}
		require.Equal(t, live.ID, pathKeyValue(t, s, path), "move=%v", move)
		require.Equal(t, live.ID, pathOwner(t, s, path), "move=%v", move)
	}
}

// Keys written before the owner check knew about merges, and keys whose book was
// retired after it took the path, still name the retired book. The lookup
// answers with the current book beside it, with no rewrite of the key.
func TestGetBookByFilePath_PrefersCurrentBookOverStaleKey(t *testing.T) {
	const path = "/lib/Shared.m4b"
	retire := map[string]func(t *testing.T, s *PebbleStore, owner, other string){
		"merged": func(t *testing.T, s *PebbleStore, owner, other string) { mergeAway(t, s, owner, other) },
		"trashed": func(t *testing.T, s *PebbleStore, owner, _ string) {
			yes := true
			_, err := s.ModifyBook(owner, func(b *Book) error { b.MarkedForDeletion = &yes; return nil })
			require.NoError(t, err)
		},
	}
	for name, fn := range retire {
		t.Run(name, func(t *testing.T) {
			s := setupTestPebbleStore(t)
			_, err := s.BackfillBookAtPathIndex(context.Background(), nil)
			require.NoError(t, err)
			owner, err := s.CreateBook(&Book{Title: "Owner", FilePath: path})
			require.NoError(t, err)
			guest, err := s.CreateBook(&Book{Title: "Guest", FilePath: path})
			require.NoError(t, err)
			require.Equal(t, owner.ID, pathOwner(t, s, path))

			fn(t, s, owner.ID, guest.ID)
			require.Equal(t, owner.ID, pathKeyValue(t, s, path), "the key itself is not rewritten")
			require.Equal(t, guest.ID, pathOwner(t, s, path))

			// With the guest retired too, the key's book is the answer again.
			mergeAway(t, s, guest.ID, owner.ID)
			require.Equal(t, owner.ID, pathOwner(t, s, path))
		})
	}
}

// The owner leaving a shared path deletes the key; the book still there is found.
func TestGetBookByFilePath_FindsBookLeftBehindWithoutAKey(t *testing.T) {
	const path = "/lib/Shared.m4b"
	s := setupTestPebbleStore(t)
	_, err := s.BackfillBookAtPathIndex(context.Background(), nil)
	require.NoError(t, err)
	owner, err := s.CreateBook(&Book{Title: "Owner", FilePath: path})
	require.NoError(t, err)
	guest, err := s.CreateBook(&Book{Title: "Guest", FilePath: path})
	require.NoError(t, err)

	require.NoError(t, s.DeleteBook(owner.ID))
	require.Equal(t, "", pathKeyValue(t, s, path))
	require.Equal(t, guest.ID, pathOwner(t, s, path))
	require.Equal(t, "", pathOwner(t, s, "/lib/Nothing.m4b"))
}

// Two current books at one path: the visible one is the answer, whichever of
// them holds the key. With both hidden, or both visible, the key decides.
func TestGetBookByFilePath_PrefersTheVisibleBook(t *testing.T) {
	const path = "/lib/Shared.m4b"
	s := setupTestPebbleStore(t)
	_, err := s.BackfillBookAtPathIndex(context.Background(), nil)
	require.NoError(t, err)
	show := func(id string, visible bool) {
		_, err := s.ModifyBook(id, func(b *Book) error { b.IsPrimaryVersion = &visible; return nil })
		require.NoError(t, err)
	}
	owner, err := s.CreateBook(&Book{Title: "Owner", FilePath: path})
	require.NoError(t, err)
	guest, err := s.CreateBook(&Book{Title: "Guest", FilePath: path})
	require.NoError(t, err)
	require.Equal(t, owner.ID, pathOwner(t, s, path))

	show(owner.ID, false)
	require.Equal(t, owner.ID, pathKeyValue(t, s, path), "the key itself is not rewritten")
	require.Equal(t, guest.ID, pathOwner(t, s, path))

	show(guest.ID, false)
	require.Equal(t, owner.ID, pathOwner(t, s, path))
	show(owner.ID, true)
	show(guest.ID, true)
	require.Equal(t, owner.ID, pathOwner(t, s, path))
}

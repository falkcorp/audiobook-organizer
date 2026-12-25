// file: internal/merge/combine_override_author_object_test.go
// guid: 3864d926-1b1f-4f96-a34c-2771dadb9288

package merge

import (
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// authorObjectBooks is overrideBooks with a survivor that stores an author
// object, as a scanned book does: linked to and shown under "Old Name".
func authorObjectBooks(t *testing.T, store *database.PebbleStore) (keep, gone string, old *database.Author) {
	t.Helper()
	keep, gone = overrideBooks(t, store)
	old, err := store.CreateAuthor("Old Name")
	require.NoError(t, err)
	_, err = store.ModifyBook(keep, func(b *database.Book) error {
		id := old.ID
		b.AuthorID, b.Author = &id, &database.Author{ID: old.ID, Name: old.Name}
		return nil
	})
	require.NoError(t, err)
	return keep, gone, old
}

func storedAuthor(t *testing.T, store *database.PebbleStore, id string) *database.Author {
	t.Helper()
	b, err := store.GetBookByID(id)
	require.NoError(t, err)
	require.NotNil(t, b)
	return b.Author
}

// The author a combine sets is the one the book shows: the stored author object
// moves with AuthorID, and the undo puts the old one back.
func TestCombineOverride_AuthorObjectFollowsTheLink(t *testing.T) {
	store := setupTestStore(t).(*database.PebbleStore)
	keep, gone, old := authorObjectBooks(t, store)
	// Existing, and spelled in another case than the override.
	want, err := store.CreateAuthor("Clara Oswald")
	require.NoError(t, err)

	ms := NewService(store)
	res, err := ms.CombineBooksWithOptions([]string{keep, gone}, keep, &CombineOverride{Author: "clara oswald"}, CombineOptions{})
	require.NoError(t, err)
	got := storedAuthor(t, store, keep)
	require.NotNil(t, got)
	require.Equal(t, want.ID, got.ID)
	require.Equal(t, want.Name, got.Name, "the author's own spelling, not the override's")

	_, err = ms.UndoCombine(res.JournalID)
	require.NoError(t, err)
	b, err := store.GetBookByID(keep)
	require.NoError(t, err)
	require.Equal(t, old.ID, *b.AuthorID)
	require.NotNil(t, b.Author)
	require.Equal(t, old.Name, b.Author.Name)
}

// A combine from before AuthorBefore never wrote the object: the book still
// stores the old one, and undoing that combine leaves it there.
func TestUndoCombine_OlderJournalKeepsTheOldAuthorObject(t *testing.T) {
	store := setupTestStore(t).(*database.PebbleStore)
	keep, gone, old := authorObjectBooks(t, store)
	ms := NewService(store)
	res, err := ms.CombineBooksWithOptions([]string{keep, gone}, keep, &CombineOverride{Author: "New Name"}, CombineOptions{})
	require.NoError(t, err)

	j, err := ms.GetCombineJournal(res.JournalID)
	require.NoError(t, err)
	require.NotNil(t, j.Override.AuthorBefore, "the journal records the object it replaced")
	j.Override.AuthorBefore = nil
	require.NoError(t, ms.putCombineJournal(j))
	_, err = store.ModifyBook(keep, func(b *database.Book) error {
		b.Author = &database.Author{ID: old.ID, Name: old.Name}
		return nil
	})
	require.NoError(t, err)

	_, err = ms.UndoCombine(res.JournalID)
	require.NoError(t, err)
	got := storedAuthor(t, store, keep)
	require.NotNil(t, got)
	require.Equal(t, old.Name, got.Name)
}

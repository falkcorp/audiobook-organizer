// file: internal/scanner/ai_parse_book_lock_test.go
// guid: 01375769-7602-4ef8-a035-f771271bd43d

package scanner

import (
	"context"
	"testing"
	"time"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
)

// The queued AI parse (books.library.ai-parse) saves a book only under that
// book's lock: a save of a book someone else holds waits for it, and a save
// of another book does not.
func TestSaveAIFieldsLocked_WaitsForItsOwnBookOnly(t *testing.T) {
	inner, cleanup := setupPebbleStore(t)
	t.Cleanup(cleanup)
	held, err := inner.CreateBook(&database.Book{Title: "Held", FilePath: "/library/held/book.m4b"})
	require.NoError(t, err)
	free, err := inner.CreateBook(&database.Book{Title: "Free", FilePath: "/library/free/book.m4b"})
	require.NoError(t, err)
	orig := database.GetGlobalStore()
	database.SetGlobalStore(inner)
	SetStore(inner)
	t.Cleanup(func() { database.SetGlobalStore(orig); SetStore(nil) })

	hold, err := scanlock.Books.LockSet(context.Background(), []string{held.ID})
	require.NoError(t, err)
	released := false
	defer func() {
		if !released {
			hold.Release()
		}
	}()

	_, err = saveAIFieldsLocked(context.Background(), free.ID, &Book{FilePath: free.FilePath, Narrator: "Free Narrator"})
	require.NoError(t, err, "a book nobody holds is saved")

	done := make(chan error, 1)
	go func() {
		_, err := saveAIFieldsLocked(context.Background(), held.ID, &Book{FilePath: held.FilePath, Narrator: "Held Narrator"})
		done <- err
	}()
	select {
	case err := <-done:
		t.Fatalf("saved a book another holder had locked (err %v)", err)
	case <-time.After(150 * time.Millisecond):
	}
	got, err := inner.GetBookByID(held.ID)
	require.NoError(t, err)
	require.Nil(t, got.Narrator, "written while held")

	hold.Release()
	released = true
	select {
	case err := <-done:
		require.NoError(t, err)
	case <-time.After(5 * time.Second):
		t.Fatal("the save did not finish after the book was released")
	}
	got, err = inner.GetBookByID(held.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Narrator)
	require.Equal(t, "Held Narrator", *got.Narrator)
}

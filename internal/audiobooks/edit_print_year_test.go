// file: internal/audiobooks/edit_print_year_test.go
// guid: 13ce14f1-6d15-4e84-9f3b-64a466a4bace

package audiobooks_test

import (
	"context"
	"testing"

	"github.com/stretchr/testify/require"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// PUT /audiobooks/:id used to ignore print_year and answer 200.
func TestUpdateAudiobook_PrintYear(t *testing.T) {
	put := func(t *testing.T, store *database.PebbleStore, id string, body map[string]any) error {
		t.Helper()
		_, err := audiobooks.NewAudiobookUpdateService(store).UpdateAudiobook(context.Background(), id, body)
		return err
	}
	year := func(t *testing.T, store *database.PebbleStore, id string) *int {
		t.Helper()
		b, err := store.GetBookByID(id)
		require.NoError(t, err)
		return b.PrintYear
	}

	t.Run("set, change and clear, each with one history row", func(t *testing.T) {
		store, book := invariantFixture(t)
		require.NoError(t, put(t, store, book.ID, map[string]any{"print_year": float64(2022)}))
		require.Equal(t, 2022, *year(t, store, book.ID))
		rows := historyByField(t, store, book.ID)["print_year"]
		require.Len(t, rows, 1)
		require.Contains(t, *rows[0].NewValue, "2022")
		got, err := store.GetBookByID(book.ID)
		require.NoError(t, err)
		require.Equal(t, 2001, *got.AudiobookReleaseYear, "the recording's year is a different fact")

		require.NoError(t, put(t, store, book.ID, map[string]any{"print_year": float64(2022)}))
		require.Len(t, historyByField(t, store, book.ID)["print_year"], 1, "the same year again is not an edit")

		require.NoError(t, put(t, store, book.ID, map[string]any{"print_year": nil}))
		require.Nil(t, year(t, store, book.ID))
		require.Len(t, historyByField(t, store, book.ID)["print_year"], 2)

		require.NoError(t, put(t, store, book.ID, map[string]any{"print_year": 1999}))
		require.NoError(t, put(t, store, book.ID, map[string]any{"print_year": float64(0)}))
		require.Nil(t, year(t, store, book.ID))
	})

	t.Run("kept when not sent, or sent only as an override", func(t *testing.T) {
		store, book := invariantFixture(t)
		require.NoError(t, put(t, store, book.ID, map[string]any{"print_year": float64(1965)}))
		require.NoError(t, put(t, store, book.ID, map[string]any{"title": "New"}))
		require.Equal(t, 1965, *year(t, store, book.ID))
		require.NoError(t, put(t, store, book.ID, map[string]any{
			"overrides": map[string]any{"print_year": map[string]any{"value": 1970, "locked": true}}}))
		require.Equal(t, 1965, *year(t, store, book.ID))
	})

	t.Run("a value that is no year changes nothing", func(t *testing.T) {
		store, book := invariantFixture(t)
		require.NoError(t, put(t, store, book.ID, map[string]any{"print_year": float64(1965)}))
		for _, bad := range []any{"2022", 2022.5, float64(-1), float64(10000), -1, 10000, true} {
			err := put(t, store, book.ID, map[string]any{"title": "Bad", "print_year": bad})
			require.ErrorIs(t, err, audiobooks.ErrInvalidAudiobookUpdate, "%v", bad)
		}
		got, err := store.GetBookByID(book.ID)
		require.NoError(t, err)
		require.Equal(t, 1965, *got.PrintYear)
		require.Equal(t, "T", got.Title)
	})
}

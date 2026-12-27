// file: internal/merge/stale_redirect_test.go
// guid: ee9376e5-4a6c-4c32-9fd4-6aafedc649cd

package merge

import (
	"errors"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// setState writes a book's library state, as an importer or a repair would.
func setState(t *testing.T, s *database.PebbleStore, id, state string) {
	t.Helper()
	_, err := s.ModifyBook(id, func(b *database.Book) error {
		b.LibraryState = &state
		return nil
	})
	require.NoError(t, err)
}

func redirectOf(t *testing.T, s *database.PebbleStore, id string) SyncRedirect {
	t.Helper()
	r, err := ReadSyncRedirect(s, id)
	require.NoError(t, err)
	return r
}

// Issue #5727, first half: a book restored as "imported" keeps the redirect to a
// survivor that exists, and loses one that leads nowhere.
func TestRestoreFromTrash_ImportedRowDropsOnlyADanglingRedirect(t *testing.T) {
	for name, gone := range map[string]bool{"survivor exists": false, "survivor deleted": true} {
		t.Run(name, func(t *testing.T) {
			f := combineUndoFixture(t)
			loser, winner, pendingKey := trashedLoser(t, f, "nil")
			setState(t, f.S, loser, "imported")
			if gone {
				require.NoError(t, f.S.DeleteBookFilesForBook(winner))
				require.NoError(t, f.S.DeleteBook(winner))
			}
			require.Equal(t, SyncRedirect{Exists: true, Dangling: gone}, redirectOf(t, f.S, loser))

			res, err := restoreFromTrash(f.S, loser, nil, nil, nil)
			require.NoError(t, err)
			require.True(t, res.Restored)
			require.Equal(t, "imported", *res.Book.LibraryState)

			require.Equal(t, !gone, redirectOf(t, f.S, loser).Exists)
			pending, err := f.S.GetRaw(pendingKey)
			require.NoError(t, err)
			require.Equal(t, !gone, pending != nil, "a move onto a deleted survivor is not owed")
		})
	}
}

// Issue #5727, second half: the restored row becomes "organized" later.
func TestMakeListed(t *testing.T) {
	organized := func(b *database.Book) { s := "organized"; b.LibraryState = &s }
	setup := func(t *testing.T) (s *database.PebbleStore, loser, winner string) {
		f := combineUndoFixture(t)
		loser, winner, _ = trashedLoser(t, f, "nil")
		setState(t, f.S, loser, "imported")
		_, err := restoreFromTrash(f.S, loser, nil, nil, nil)
		require.NoError(t, err)
		require.True(t, redirectOf(t, f.S, loser).Exists)
		return f.S, loser, winner
	}
	write := func(t *testing.T, s *database.PebbleStore, id string) func() (bool, error) {
		return func() (bool, error) { setState(t, s, id, "organized"); return true, nil }
	}

	t.Run("a listed book is its own item", func(t *testing.T) {
		s, loser, _ := setup(t)
		require.NoError(t, MakeListed(s, loser, organized, write(t, s, loser)))
		require.False(t, redirectOf(t, s, loser).Exists)
		require.Equal(t, loser, resolvesTo(t, s, loser))
	})
	t.Run("a book still marked merged keeps forwarding", func(t *testing.T) {
		s, loser, winner := setup(t)
		_, err := s.ModifyBook(loser, func(b *database.Book) error { b.MergedIntoBookID = &winner; return nil })
		require.NoError(t, err)
		require.NoError(t, MakeListed(s, loser, organized, write(t, s, loser)))
		require.Equal(t, winner, resolvesTo(t, s, loser))
	})
	t.Run("a book with no file here keeps forwarding", func(t *testing.T) {
		s, loser, winner := setup(t)
		require.NoError(t, s.DeleteBookFilesForBook(loser))
		require.NoError(t, MakeListed(s, loser, organized, write(t, s, loser)))
		require.Equal(t, winner, resolvesTo(t, s, loser))
	})
	t.Run("nothing written puts it back", func(t *testing.T) {
		s, loser, winner := setup(t)
		require.NoError(t, MakeListed(s, loser, organized, func() (bool, error) { return false, nil }))
		require.Equal(t, winner, resolvesTo(t, s, loser))
	})
	t.Run("a failed write puts it back", func(t *testing.T) {
		s, loser, winner := setup(t)
		boom := errors.New("boom")
		require.ErrorIs(t, MakeListed(s, loser, organized, func() (bool, error) { return false, boom }), boom)
		require.Equal(t, winner, resolvesTo(t, s, loser))
	})
}

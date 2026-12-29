// file: internal/books/store/modify_live_book_test.go
// guid: 8721ebda-38ab-47c6-8387-2c54cc3a9ad1

package store

import (
	"testing"

	"github.com/stretchr/testify/require"
)

// retire puts a book away one of the two ways a book is retired.
var retireWays = map[string]func(*Book){
	"trashed": func(b *Book) { yes := true; b.MarkedForDeletion = &yes },
	"merged":  func(b *Book) { into := "survivor"; b.MergedIntoBookID = &into },
}

func liveBookFixture(t *testing.T, retire func(*Book)) (*PebbleStore, *Book, int, int) {
	t.Helper()
	s := newIdentStore(t)
	a1, err := s.CreateAuthor("First Author")
	require.NoError(t, err)
	a2, err := s.CreateAuthor("Second Author")
	require.NoError(t, err)
	b, err := s.CreateBook(&Book{Title: "Before", FilePath: "/lib/before.m4b", AuthorID: &a1.ID})
	require.NoError(t, err)
	require.NoError(t, s.SetBookAuthors(b.ID, []BookAuthor{{BookID: b.ID, AuthorID: a1.ID, Role: "author"}}))
	if retire != nil {
		_, err = s.ModifyBook(b.ID, func(cur *Book) error { retire(cur); return nil })
		require.NoError(t, err)
	}
	return s, b, a1.ID, a2.ID
}

func setTitle(b *Book) error { b.Title = "After"; return nil }

func TestModifyLiveBook_LeavesRetiredBooksAlone(t *testing.T) {
	for name, retire := range retireWays {
		t.Run(name, func(t *testing.T) {
			s, b, a1, a2 := liveBookFixture(t, retire)
			before, err := s.GetBookByID(b.ID)
			require.NoError(t, err)

			row, retired, err := ModifyLiveBook(s, b.ID, func(*Book) error {
				t.Error("fn ran on a retired book")
				return nil
			})
			require.NoError(t, err)
			require.True(t, retired)
			require.NotNil(t, row)

			// The same through the lock-respecting helper.
			live := &LiveBooks{BookModifier: s}
			_, _, err = ModifyBookRespectingLocks(live, s, b.ID, setTitle)
			require.NoError(t, err)
			require.True(t, live.Retired)

			retired, missing, err := ModifyLiveBookAuthors(s, s, b.ID, func([]BookAuthor) ([]BookAuthor, error) {
				t.Error("credit fn ran on a retired book")
				return []BookAuthor{{BookID: b.ID, AuthorID: a2, Role: "author"}}, nil
			})
			require.NoError(t, err)
			require.True(t, retired)
			require.False(t, missing)

			after, err := s.GetBookByID(b.ID)
			require.NoError(t, err)
			require.Equal(t, "Before", after.Title)
			require.Equal(t, before.UpdatedAt, after.UpdatedAt)
			credits, err := s.GetBookAuthors(b.ID)
			require.NoError(t, err)
			require.Len(t, credits, 1)
			require.Equal(t, a1, credits[0].AuthorID)
		})
	}
}

func TestModifyLiveBook_WritesLiveBooks(t *testing.T) {
	// An empty merged_into is how an un-merge clears the field: still live.
	s, b, a1, a2 := liveBookFixture(t, func(b *Book) { none := ""; b.MergedIntoBookID = &none })

	row, retired, err := ModifyLiveBook(s, b.ID, setTitle)
	require.NoError(t, err)
	require.False(t, retired)
	require.Equal(t, "After", row.Title)

	retired, missing, err := ModifyLiveBookAuthors(s, s, b.ID, func(cur []BookAuthor) ([]BookAuthor, error) {
		return append(cur, BookAuthor{BookID: b.ID, AuthorID: a2, Role: "author", Position: 1}), nil
	})
	require.NoError(t, err)
	require.False(t, retired || missing)
	credits, err := s.GetBookAuthors(b.ID)
	require.NoError(t, err)
	require.Len(t, credits, 2)
	require.Equal(t, a1, credits[0].AuthorID)
}

func TestModifyLiveBook_MissingBook(t *testing.T) {
	s := newIdentStore(t)
	row, retired, err := ModifyLiveBook(s, "nope", setTitle)
	require.NoError(t, err)
	require.False(t, retired)
	require.Nil(t, row)

	retired, missing, err := ModifyLiveBookAuthors(s, s, "nope", func([]BookAuthor) ([]BookAuthor, error) {
		t.Error("credit fn ran for a book with no row")
		return nil, nil
	})
	require.NoError(t, err)
	require.False(t, retired)
	require.True(t, missing)
}

// One LiveBooks reused for a second book must not carry the first one's answer.
func TestLiveBooks_RetiredIsPerCall(t *testing.T) {
	s, b, _, _ := liveBookFixture(t, retireWays["trashed"])
	other, err := s.CreateBook(&Book{Title: "Live", FilePath: "/lib/live.m4b"})
	require.NoError(t, err)
	live := &LiveBooks{BookModifier: s}
	_, err = live.ModifyBook(b.ID, setTitle)
	require.NoError(t, err)
	require.True(t, live.Retired)
	_, err = live.ModifyBook(other.ID, setTitle)
	require.NoError(t, err)
	require.False(t, live.Retired)
}

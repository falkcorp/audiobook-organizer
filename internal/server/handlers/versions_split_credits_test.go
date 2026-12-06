// file: internal/server/handlers/versions_split_credits_test.go
// version: 1.0.0
// guid: 4a9d1e73-5b2c-4f86-9d0a-7c3e8b1f2a65
// last-edited: 2026-12-04

package handlers_test

import (
	"net/http"
	"testing"

	"github.com/stretchr/testify/require"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
)

// splitCreditsSource seeds a source book with three files in two folders and
// the credit state the case needs. withCredits gives it two ordered credits,
// the second a co-author; otherwise it is the state a credit guard leaves a
// held book in: AuthorID set to a creditable author and an empty credit row.
// It returns the source, the authors in credit order and the file ids.
func splitCreditsSource(t *testing.T, store *database.PebbleStore, withCredits bool) (*database.Book, []*database.Author, []string) {
	t.Helper()
	bruce, err := store.CreateAuthor("Bruce Wayne")
	require.NoError(t, err)
	dick, err := store.CreateAuthor("Dick Grayson")
	require.NoError(t, err)

	book := &database.Book{Title: "Batman: The Long Halloween", FilePath: "/lib/Gotham", Format: "mp3", AuthorID: &bruce.ID}
	var src *database.Book
	if withCredits {
		book.Authors = []database.BookAuthor{
			{AuthorID: bruce.ID, Role: "author", Position: 0},
			{AuthorID: dick.ID, Role: "co-author", Position: 1},
		}
		src, err = store.CreateBook(book)
	} else {
		src, err = store.SeedLegacyUncreditedBookForTest(book)
	}
	require.NoError(t, err)

	var ids []string
	for _, p := range []string{"/lib/Gotham/a/01.mp3", "/lib/Gotham/a/02.mp3", "/lib/Gotham/b/03.mp3"} {
		f := &database.BookFile{BookID: src.ID, FilePath: p, Format: "mp3", Duration: database.Secs(100), FileSize: 10}
		require.NoError(t, store.CreateBookFile(f))
		ids = append(ids, f.ID)
	}
	return src, []*database.Author{bruce, dick}, ids
}

// creditsOf is a book's stored credit rows as (author id, role, position).
func creditsOf(t *testing.T, store *database.PebbleStore, bookID string) []database.BookAuthor {
	t.Helper()
	rows, err := store.GetBookAuthors(bookID)
	require.NoError(t, err)
	out := make([]database.BookAuthor, len(rows))
	for i, r := range rows {
		out[i] = database.BookAuthor{AuthorID: r.AuthorID, Role: r.Role, Position: r.Position}
	}
	return out
}

// A book split off another is credited exactly as its source is. CreateBook
// credits AuthorID by itself when it is given no list, so each split must say
// what the source holds: a source with ordered co-authors gives the new book
// the same list (split version used to drop every co-author), and a source
// with no credits gives it none (the new book must not be credited what the
// source's guards held back).
func TestSplits_NewBookIsCreditedExactlyAsTheSourceIs(t *testing.T) {
	splits := []struct {
		name string
		// run splits ids[0] (or ids[0] and ids[1]) off src and answers 200.
		run func(t *testing.T, store *database.PebbleStore, srcID string, ids []string)
		// moved is a path the new book holds afterwards.
		moved string
	}{
		{"split version", func(t *testing.T, store *database.PebbleStore, srcID string, ids []string) {
			c, _, res := versionsCall(srcID, `{"segment_ids":["`+ids[0]+`"]}`)
			handlers.NewVersionsHandler(store).SplitVersion(c)
			code, body := res()
			require.Equal(t, http.StatusOK, code, body)
		}, "/lib/Gotham/a/01.mp3"},
		{"split to books", func(t *testing.T, store *database.PebbleStore, srcID string, ids []string) {
			c, _, res := versionsCall(srcID, `{"segment_ids":["`+ids[0]+`"]}`)
			handlers.NewVersionsHandler(store).SplitSegmentsToBooks(c)
			code, body := res()
			require.Equal(t, http.StatusOK, code, body)
		}, "/lib/Gotham/a/01.mp3"},
		{"split to one book", func(t *testing.T, store *database.PebbleStore, srcID string, ids []string) {
			w := runSplit(t, store, srcID, ids[0], ids[1])
			require.Equal(t, http.StatusOK, w.Code, w.Body.String())
		}, "/lib/Gotham/a/01.mp3"},
	}

	for _, sp := range splits {
		t.Run(sp.name+"/ordered co-authors are carried", func(t *testing.T) {
			store := openSplitStore(t)
			src, authors, ids := splitCreditsSource(t, store, true)
			sp.run(t, store, src.ID, ids)

			row, err := store.GetBookFileByPath(sp.moved)
			require.NoError(t, err)
			require.NotNil(t, row)
			require.NotEqual(t, src.ID, row.BookID, "the file moved to a new book")
			require.Equal(t, []database.BookAuthor{
				{AuthorID: authors[0].ID, Role: "author", Position: 0},
				{AuthorID: authors[1].ID, Role: "co-author", Position: 1},
			}, creditsOf(t, store, row.BookID))
			require.Equal(t, creditsOf(t, store, src.ID), creditsOf(t, store, row.BookID), "the source keeps its own list")
		})
		t.Run(sp.name+"/a source with no credits gives none", func(t *testing.T) {
			store := openSplitStore(t)
			src, _, ids := splitCreditsSource(t, store, false)
			require.Empty(t, creditsOf(t, store, src.ID), "test setup: the source's credit row is empty")
			sp.run(t, store, src.ID, ids)

			row, err := store.GetBookFileByPath(sp.moved)
			require.NoError(t, err)
			require.NotNil(t, row)
			require.NotEqual(t, src.ID, row.BookID, "the file moved to a new book")
			require.Empty(t, creditsOf(t, store, row.BookID),
				"the new book must not be credited its AuthorID when its source holds no credit")
		})
	}
}

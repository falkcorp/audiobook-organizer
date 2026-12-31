// file: internal/metafetch/apply_authors_junk_test.go
// guid: 44e27ad8-6117-4594-9bb5-e0d000cc4685

package metafetch

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

// junkAuthoredBook creates a book credited to names, in order, the first as
// its primary, and returns it with the author ids.
func junkAuthoredBook(t *testing.T, store *database.PebbleStore, book database.Book, names ...string) (*database.Book, []int) {
	t.Helper()
	var ids []int
	var join []database.BookAuthor
	for i, n := range names {
		a, err := store.GetAuthorByName(n)
		if err != nil || a == nil {
			a, err = store.CreateAuthor(n)
			require.NoError(t, err)
		}
		ids = append(ids, a.ID)
		join = append(join, database.BookAuthor{AuthorID: a.ID, Role: "author", Position: i})
	}
	book.AuthorID = &ids[0]
	if book.Format == "" {
		book.Format = "m4b"
	}
	created, err := store.CreateBook(&book)
	require.NoError(t, err)
	for i := range join {
		join[i].BookID = created.ID
	}
	require.NoError(t, store.SetBookAuthors(created.ID, join))
	return created, ids
}

func creditNames(t *testing.T, store *database.PebbleStore, bookID string) []string {
	t.Helper()
	got, err := store.GetBookAuthors(bookID)
	require.NoError(t, err)
	var out []string
	for _, ba := range got {
		a, err := store.GetAuthorByID(ba.AuthorID)
		require.NoError(t, err)
		out = append(out, a.Name)
	}
	return out
}

func primaryName(t *testing.T, store *database.PebbleStore, bookID string) string {
	t.Helper()
	b, err := store.GetBookByID(bookID)
	require.NoError(t, err)
	require.NotNil(t, b.AuthorID)
	a, err := store.GetAuthorByID(*b.AuthorID)
	require.NoError(t, err)
	return a.Name
}

// TASK-05 (owner decision 2026-12-16): an owner-picked apply replaces a junk
// main author with the match's author and drops the junk; an unattended
// (fill-only) apply of the same match stays add-only.
func TestApplyAuthorCredit_OwnerPickReplacesJunkMainAuthor(t *testing.T) {
	cases := []struct {
		name    string
		book    database.Book
		credits []string
		cand    MetadataCandidate
		want    []string
	}{
		{"narrator", database.Book{Title: "A Game of Thrones", FilePath: "/library/agot.m4b"},
			[]string{"Roy Dotrice", "George R. R. Martin"},
			MetadataCandidate{Title: "A Game of Thrones", Author: "George R. R. Martin", Narrator: "Roy Dotrice", Source: "audible"},
			[]string{"George R. R. Martin"}},
		{"url pieces", database.Book{Title: "Homeland", FilePath: "/library/homeland.m4b"},
			[]string{"https:", "kickass.to", "user", "Morrogoth", "R. A. Salvatore"},
			MetadataCandidate{Title: "Homeland", Author: "R. A. Salvatore", Source: "audible"},
			[]string{"R. A. Salvatore"}},
		{"folder name", database.Book{Title: "The Edge of Worlds", FilePath: "/library/TheEdgeofWorlds/part1.mp3"},
			[]string{"TheEdgeofWorlds", "Martha Wells"},
			MetadataCandidate{Title: "The Edge of Worlds", Author: "Martha Wells", Source: "audible"},
			[]string{"Martha Wells"}},
		{"bracketed label", database.Book{Title: "Wolf in the Ruins", FilePath: "/library/wolf.m4b"},
			[]string{"GraphicAudio [Seth Ring]", "Seth Ring"},
			MetadataCandidate{Title: "Wolf in the Ruins", Author: "Seth Ring", Source: "audible"},
			[]string{"Seth Ring"}},
		{"series name", database.Book{Title: "Starship's Mage", FilePath: "/library/mage1.m4b"},
			[]string{"Starship's Mage", "Glynn Stewart"},
			MetadataCandidate{Title: "Starship's Mage", Author: "Glynn Stewart", Series: "Starship's Mage", Source: "audible"},
			[]string{"Glynn Stewart"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			store, err := database.NewPebbleStore(t.TempDir())
			require.NoError(t, err)
			t.Cleanup(func() { _ = store.Close() })
			svc := NewService(store)

			picked, _ := junkAuthoredBook(t, store, tc.book, tc.credits...)
			_, err = svc.ApplyMetadataCandidate(picked.ID, tc.cand, nil)
			require.NoError(t, err)
			require.Equal(t, tc.want, creditNames(t, store, picked.ID), "owner pick: match author first, junk gone")
			require.Equal(t, tc.want[0], primaryName(t, store, picked.ID))

			unattended := tc.book
			unattended.FilePath += ".auto"
			auto, _ := junkAuthoredBook(t, store, unattended, tc.credits...)
			_, err = svc.ApplyMetadataCandidateWithOptions(auto.ID, tc.cand, nil, ApplyOptions{FillOnly: true})
			require.NoError(t, err)
			require.Equal(t, tc.credits, creditNames(t, store, auto.ID), "unattended apply stays add-only")
			require.Equal(t, tc.credits[0], primaryName(t, store, auto.ID))
		})
	}
}

func TestApplyAuthorCredit_OwnerPickNarratorMovesToEmptyNarrator(t *testing.T) {
	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	svc := NewService(store)

	book, _ := junkAuthoredBook(t, store, database.Book{Title: "A Clash of Kings", FilePath: "/library/acok.m4b"}, "Roy Dotrice", "George R. R. Martin")
	// The narrator credited as an author ends up in the narrator field, not
	// lost with the dropped credit.
	_, err = svc.ApplyMetadataCandidate(book.ID, MetadataCandidate{Title: "A Clash of Kings", Author: "George R. R. Martin", Narrator: "Roy Dotrice", Source: "audible"}, nil)
	require.NoError(t, err)
	got, err := store.GetBookByID(book.ID)
	require.NoError(t, err)
	require.NotNil(t, got.Narrator)
	require.Equal(t, "Roy Dotrice", *got.Narrator)
}

// Real co-authors survive an owner pick: [A, B] + match A stays [A, B].
func TestApplyAuthorCredit_OwnerPickKeepsRealCoAuthors(t *testing.T) {
	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	svc := NewService(store)

	book, _ := junkAuthoredBook(t, store, database.Book{Title: "Ghost Fleet", FilePath: "/library/ghost.m4b"}, "J. N. Chaney", "Jonathan P. Brazee")
	_, err = svc.ApplyMetadataCandidate(book.ID, MetadataCandidate{Title: "Ghost Fleet", Author: "J. N. Chaney", Source: "audible"}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"J. N. Chaney", "Jonathan P. Brazee"}, creditNames(t, store, book.ID))
}

// Undo-last-apply after an owner pick restores the junk credits, their order
// and the old primary.
func TestUndoLastApply_OwnerPickRestoresReplacedCredits(t *testing.T) {
	store, err := database.NewPebbleStore(t.TempDir())
	require.NoError(t, err)
	t.Cleanup(func() { _ = store.Close() })
	svc := NewService(store)

	credits := []string{"TheEdgeofWorlds", "Martha Wells"}
	book, _ := junkAuthoredBook(t, store, database.Book{Title: "The Edge of Worlds", FilePath: "/library/TheEdgeofWorlds/part1.mp3"}, credits...)
	_, err = svc.ApplyMetadataCandidate(book.ID, MetadataCandidate{Title: "The Edge of Worlds", Author: "Martha Wells", Source: "audible"}, nil)
	require.NoError(t, err)
	require.Equal(t, []string{"Martha Wells"}, creditNames(t, store, book.ID))

	_, err = svc.UndoLastApply(book.ID, nil)
	require.NoError(t, err)
	require.Equal(t, credits, creditNames(t, store, book.ID))
	require.Equal(t, "TheEdgeofWorlds", primaryName(t, store, book.ID))
}

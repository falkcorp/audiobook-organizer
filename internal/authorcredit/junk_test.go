// file: internal/authorcredit/junk_test.go
// guid: 26dc705c-26b7-43e6-ae54-ed66412b6a3c

package authorcredit

import (
	"testing"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/stretchr/testify/require"
)

// The five shapes owner-picked applies left in front of the right author on
// 2026-12-16 (TASK-05).
func TestJunkCredits_OwnerPickExamples(t *testing.T) {
	cases := []struct {
		name  string
		names []string
		ctx   JunkContext
		want  []bool
	}{
		{"narrator", []string{"Roy Dotrice", "George R. R. Martin"},
			JunkContext{MatchAuthors: []string{"George R. R. Martin"}, Narrators: []string{"Roy Dotrice"}},
			[]bool{true, false}},
		{"url pieces and uploader", []string{"https:", "kickass.to", "user", "Morrogoth", "R. A. Salvatore"},
			JunkContext{MatchAuthors: []string{"R.A. Salvatore"}},
			[]bool{true, true, true, true, false}},
		{"folder name", []string{"TheEdgeofWorlds", "Martha Wells"},
			JunkContext{MatchAuthors: []string{"Martha Wells"}, Names: []string{"The Edge of Worlds"}},
			[]bool{true, false}},
		{"bracketed label", []string{"GraphicAudio [Seth Ring]", "Seth Ring"},
			JunkContext{MatchAuthors: []string{"Seth Ring"}},
			[]bool{true, false}},
		{"series name", []string{"Starship's Mage", "Glynn Stewart"},
			JunkContext{MatchAuthors: []string{"Glynn Stewart"}, Names: []string{"Starships Mage"}},
			[]bool{true, false}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			require.Equal(t, tc.want, JunkCredits(tc.names, tc.ctx))
		})
	}
}

func TestJunkReason_RealPeopleStay(t *testing.T) {
	// An author who narrates their own book is not junk.
	require.Empty(t, junkReason("Neil Gaiman", JunkContext{MatchAuthors: []string{"Neil Gaiman"}, Narrators: []string{"Neil Gaiman"}}))
	// A real co-author the match does not name is not junk.
	require.Empty(t, junkReason("Jonathan P. Brazee", JunkContext{MatchAuthors: []string{"J.N. Chaney"}, Names: []string{"Some Title"}}))
	// A single-word co-author is only junk beside a URL piece.
	require.Equal(t, []bool{false, false}, JunkCredits([]string{"Moebius", "Jodorowsky"}, JunkContext{MatchAuthors: []string{"Jodorowsky"}}))
	// Dotted initials are not a host name.
	require.False(t, IsURLCredit("R.A.Salvatore"))
	require.True(t, IsURLCredit("www.audiobookbay.nl"))
}

func TestReplaceJunkCredits(t *testing.T) {
	const book = "b1"
	ba := func(id, pos int) database.BookAuthor {
		return database.BookAuthor{BookID: book, AuthorID: id, Role: "author", Position: pos}
	}
	match := []database.Author{{ID: 9, Name: "Match"}}

	t.Run("junk primary replaced, real co-author kept after", func(t *testing.T) {
		next, removed, changed := ReplaceJunkCredits([]database.BookAuthor{ba(1, 0), ba(2, 1), ba(9, 2)}, book, nil, match, map[int]bool{1: true})
		require.True(t, changed)
		require.Equal(t, []int{1}, removed)
		require.Equal(t, []database.BookAuthor{ba(9, 0), ba(2, 1)}, next)
	})
	t.Run("no junk is add-only", func(t *testing.T) {
		next, removed, changed := ReplaceJunkCredits([]database.BookAuthor{ba(1, 0), ba(2, 1)}, book, nil, []database.Author{{ID: 1}}, nil)
		require.False(t, changed)
		require.Nil(t, removed)
		require.Equal(t, []database.BookAuthor{ba(1, 0), ba(2, 1)}, next)
	})
	t.Run("primary only in author_id", func(t *testing.T) {
		p := 1
		next, removed, changed := ReplaceJunkCredits(nil, book, &p, match, map[int]bool{1: true})
		require.True(t, changed)
		require.Equal(t, []int{1}, removed)
		require.Equal(t, []database.BookAuthor{ba(9, 0)}, next)
	})
	t.Run("other roles never dropped", func(t *testing.T) {
		tr := database.BookAuthor{BookID: book, AuthorID: 3, Role: "translator", Position: 1}
		next, _, _ := ReplaceJunkCredits([]database.BookAuthor{ba(1, 0), tr}, book, nil, match, map[int]bool{1: true, 3: true})
		tr.Position = 1
		require.Equal(t, []database.BookAuthor{ba(9, 0), tr}, next)
	})
}

func TestJunkReason_CreditsWordedAsAReader(t *testing.T) {
	ctx := JunkContext{MatchAuthors: []string{"Neil Gaiman"}}
	for name, want := range map[string]string{
		"Narrated by: Christina Traister":          JunkNarrator,
		"read by narrator":                         JunkNarrator,
		"Performed by Ray Porter":                  JunkNarrator,
		"Ray Porter (Narrator)":                    JunkNarrator,
		"Read by Neil Gaiman":                      JunkNarrator,
		"Neil Gaiman":                              "",
		"Read by Ray Porter, written by Andy Weir": "",
		"Andy Weir, Ray Porter (narrator)":         "",
		"Reade Byers":                              "",
	} {
		if got := junkReason(name, ctx); got != want {
			t.Errorf("%q: %q, want %q", name, got, want)
		}
	}
}

// "Rose/House (Unabridged)" was split at its slash, and the piece "Rose" stayed
// the main author in front of Arkady Martine after an owner-picked apply.
func TestJunkCredits_PieceOfASlashedName(t *testing.T) {
	ctx := JunkContext{MatchAuthors: []string{"Arkady Martine"}, Names: []string{"Rose House", "Rose/House (Unabridged)"}}
	require.Equal(t, []bool{true, true, false}, JunkCredits([]string{"Rose", "House", "Arkady Martine"}, ctx))
	// One word of a name without a slash proves nothing.
	require.Empty(t, junkReason("Rose", JunkContext{MatchAuthors: []string{"Arkady Martine"}, Names: []string{"Rose House"}}))
	// A full name between slashes can be a real co-author.
	require.Empty(t, junkReason("Peter Straub", JunkContext{MatchAuthors: []string{"Stephen King"}, Names: []string{"The Talisman/Peter Straub"}}))
	// The match's own author stays, also as a piece.
	require.Empty(t, junkReason("Plato", JunkContext{MatchAuthors: []string{"Plato"}, Names: []string{"Plato/Republic"}}))
}

// file: internal/search/title_punctuation_test.go
// guid: cd6211ae-cf45-46d3-b577-c092a6f26e48

package search_test

import (
	"slices"
	"testing"

	"github.com/falkcorp/audiobook-organizer/internal/search"
)

// punctuatedTitles are the shapes real titles take. Each is searched by its own
// text. Left out are the ones that write the query language itself: a word after
// NOT or a glued minus is an exclusion, and an unbalanced quote or parenthesis does
// not parse, which the library search answers with a substring match instead.
var punctuatedTitles = []string{
	"Dune: Messiah",
	"Star Wars: Thrawn: Alliances",
	"Mistborn : The Final Empire",
	"Re:Zero",
	"2001: A Space Odyssey",
	"Critical Role: Vox Machina - Kith & Kin",
	"Batman: /Year One/",
	"Halo: (Unabridged)",
	"Thrawn: [Dramatized]",
	"Ender's Game",
	"Ender’s Shadow",
	"Will Save the Galaxy for Food!",
	"Do Androids Dream of Electric Sheep?",
	"Dungeon Crawler Carl (Book 1)",
	"Dungeon Crawler Carl [Book 2]",
	"Catch-22",
	"Harry Potter - The Wizard",
	"Good Omens & Friends",
	"Rock && Roll",
	"Either || Neither",
	"Face/Off",
	"AC/DC / Loud",
	"M*A*S*H",
	"The \"Quoted\" Tale",
	"#Murder",
	"50% Off",
	"$100 Startup",
	"C++ Primer",
	"Can't Hurt Me",
	"Don’t Panic",
	"~Tilde~ Story",
	"Up ^2 Eleven",
	"S.H.I.E.L.D. Files",
	"Wait... What",
	"One, Two; Three",
	"Time — Dash – Long",
	"TRUE OR FALSE",
	"Sword AND Shield",
	"Title: The Book",
	"Project Hail Mary:",
	": Leading Colon",
	"¿Qué Pasa?",
	"What If...? 2",
	"8:30 Train",
	"<Tagged> Tale",
	"=Equal= Tale",
	"Volume {One}",
	"Back\\Slash",
	"user@home",
	"A|B Testing",
}

func TestSearchingATitleByItsOwnTextFindsIt(t *testing.T) {
	idx := openTestIndex(t)
	for _, title := range punctuatedTitles {
		if err := idx.IndexBook(search.BookDocument{BookID: title, Title: title}); err != nil {
			t.Fatal(err)
		}
	}
	for _, title := range punctuatedTitles {
		t.Run(title, func(t *testing.T) {
			hits, total, err := idx.Search(title, 0, 100)
			if err != nil {
				t.Fatalf("search %q: %v", title, err)
			}
			if !slices.Contains(hitIDs(hits), title) {
				t.Fatalf("search %q did not find it; got %d: %q", title, total, hitIDs(hits))
			}
			if total == uint64(len(punctuatedTitles)) {
				t.Fatalf("search %q matched every book", title)
			}
		})
	}
}

func TestPunctuationTypedDifferentlyStillFindsTheTitle(t *testing.T) {
	idx := openTestIndex(t)
	for _, title := range punctuatedTitles {
		if err := idx.IndexBook(search.BookDocument{BookID: title, Title: title}); err != nil {
			t.Fatal(err)
		}
	}
	for query, want := range map[string]string{
		"dune messiah":             "Dune: Messiah",
		"Dune:Messiah":             "Dune: Messiah",
		"title:dune":               "Dune: Messiah",
		"Title:dune":               "Dune: Messiah",
		"Dune: Mess*":              "Dune: Messiah",
		`Halo:"Unabridged"`:        "Halo: (Unabridged)",
		"can’t hurt me":            "Can't Hurt Me",
		`"can’t hurt"`:             "Can't Hurt Me",
		"don't panic":              "Don’t Panic",
		"can’t*":                   "Can't Hurt Me",
		"catch-22*":                "Catch-22",
		"title:catch-2*":           "Catch-22",
		"ender's*":                 "Ender's Game",
		"s.h.i.e*":                 "S.H.I.E.L.D. Files",
		"re:ze*":                   "Re:Zero",
		"will food!*":              "Will Save the Galaxy for Food!",
		"electric sheep ?*":        "Do Androids Dream of Electric Sheep?",
		"dune: -zero":              "Dune: Messiah",
		"star wars: OR nosuchword": "Star Wars: Thrawn: Alliances",
	} {
		t.Run(query, func(t *testing.T) {
			hits, _, err := idx.Search(query, 0, 100)
			if err != nil {
				t.Fatalf("search %q: %v", query, err)
			}
			if got := hitIDs(hits); !slices.Contains(got, want) || len(got) > 3 {
				t.Fatalf("search %q = %q, want %q", query, got, want)
			}
		})
	}
}

// A colon after a name the grammar knows is still a field term, and a per-user name
// in capitals is still refused by name rather than read as text.
func TestColonAfterAFieldNameStaysAFieldTerm(t *testing.T) {
	for query, want := range map[string]string{
		"title:dune":           "title",
		"Author:herbert":       "author",
		"codec:flac":           "codec",
		"tag:noir":             "tag",
		"READ_STATUS:finished": "READ_STATUS",
	} {
		ast, err := search.ParseQuery(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if got := search.FieldNames(ast); !slices.Equal(got, []string{want}) {
			t.Errorf("fields of %q = %q, want %q", query, got, want)
		}
	}
	for _, query := range []string{"Dune: Messiah", "Series: A Novel", "https://example.com/a", "-dedup:x"} {
		ast, err := search.ParseQuery(query)
		if err != nil {
			t.Fatalf("parse %q: %v", query, err)
		}
		if got := search.FieldNames(ast); len(got) != 0 {
			t.Errorf("%q parsed as fields %q, want text", query, got)
		}
	}
}

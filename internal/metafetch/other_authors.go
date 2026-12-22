// file: internal/metafetch/other_authors.go
// guid: aadc56b4-2b59-4ee3-b4b2-dae80dd9c7ae

package metafetch

import (
	"sort"

	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/authority"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// OtherAuthor is one of a book's current authors that a match does not name,
// and what applying that match from its own review card does with it.
type OtherAuthor struct {
	ID   int    `json:"id"`
	Name string `json:"name"`
	// Drops is why the apply drops the credit on its own (authorcredit.Junk*).
	// Empty: it stays, beside the match's author, unless the reviewer chooses
	// to replace it (CandidatePin.DropAuthorIDs).
	Drops string `json:"drops,omitempty"`
	// Narrator: the name is credited far more often as a narrator than as an
	// author, so it is probably this book's narrator.
	Narrator bool `json:"narrator,omitempty"`
}

// OtherAuthors lists the current authors of book that c does not name. It
// judges them exactly as the apply does (junkContext, authorcredit.JunkReasons)
// and reads only. series is the book's current series name; people may be
// authority.Empty(), which marks no narrators.
func OtherAuthors(store database.BookAuthorReader, book *database.Book, c MetadataCandidate, series string, people authority.Lookup) ([]OtherAuthor, error) {
	meta := CandidateMetadata(c)
	NormalizeMetaSeries(&meta)
	if meta.Author == "" || IsGarbageValue(meta.Author) {
		return nil, nil
	}
	credits, err := readAuthorCredits(store, book)
	if err != nil {
		return nil, err
	}
	ctx := junkContext(book, meta, series)
	named := map[string]bool{}
	for _, m := range ctx.MatchAuthors {
		named[authorcredit.LettersKey(m)] = true
	}
	names := make([]string, len(credits))
	for i, cr := range credits {
		names[i] = cr.Name
	}
	why := authorcredit.JunkReasons(names, ctx)
	var out []OtherAuthor
	for i, cr := range credits {
		if why[i] == "" && named[authorcredit.LettersKey(cr.Name)] {
			continue
		}
		out = append(out, OtherAuthor{ID: cr.ID, Name: cr.Name, Drops: why[i], Narrator: mostlyNarrator(people, cr.Name)})
	}
	return out, nil
}

// mostlyNarrator: the authority lists hold narrator evidence for name, and at
// least three narrator credits for each author credit.
func mostlyNarrator(people authority.Lookup, name string) bool {
	p := people.Person(name)
	if p == nil {
		return false
	}
	n, a := p.Roles[authority.RoleNarrator], p.Roles[authority.RoleAuthor]
	return authority.NarratorEvidenceRule(n) && n.Count >= 3*a.Count
}

type authorName struct {
	ID   int
	Name string
}

// readAuthorCredits is book's author-role credits by their stored ids, the
// primary first when the join does not list it. An author row that is gone is
// left out.
func readAuthorCredits(store database.BookAuthorReader, book *database.Book) ([]authorName, error) {
	cur, err := store.GetBookAuthors(book.ID)
	if err != nil {
		return nil, err
	}
	cur = append([]database.BookAuthor(nil), cur...)
	sort.SliceStable(cur, func(i, j int) bool { return cur[i].Position < cur[j].Position })
	var ids []int
	listed := book.AuthorID == nil || *book.AuthorID <= 0
	for _, ba := range cur {
		listed = listed || ba.AuthorID == *book.AuthorID
		if ba.Role == "" || ba.Role == "author" {
			ids = append(ids, ba.AuthorID)
		}
	}
	if !listed {
		ids = append([]int{*book.AuthorID}, ids...)
	}
	out := make([]authorName, 0, len(ids))
	for _, id := range ids {
		a, err := store.GetAuthorByID(id)
		if err != nil {
			return nil, err
		}
		if a != nil {
			out = append(out, authorName{ID: id, Name: a.Name})
		}
	}
	return out, nil
}

// file: internal/metafetch/book_title.go
// guid: 8541598d-add3-4550-8d6e-b9d762ac062b

package metafetch

import "strings"

// BookTitleParts is the part of parseSearchTitle's reading that a strict
// identity gate may lean on: the book's own name with the credits, rip
// details and release year a file or folder name packs around it removed, and
// the series slot the title named.
type BookTitleParts struct {
	// Title is the book's own name. It is the stored title unchanged when
	// the parse left no name of its own (the title named only a series slot,
	// "Saving Supervillains, Book 5"), so a caller never compares against a
	// series name posing as a title.
	Title string
	// Series and Position are the slot the title named ("Jack Reacher 17: A
	// Wanted Man", "The Witcher - 4 - The Tower of the Swallow"), set only when
	// a usable book name was read out from behind it (NameSplit) and the
	// title is not junk ("Audiobook 2").
	Series   string
	Position string
}

// ParseBookTitle reads raw the way candidate-fetch's search does
// (parseSearchTitle, metadata.ParseBookName underneath), so "Abyssal Arcanist
// - Shami Stovall - read by narrator" is the book "Abyssal Arcanist", and
// "Dune - Frank Herbert" is "Dune". author and narrator are the book's own
// credits; they let the parser recognise them as credits.
func ParseBookTitle(raw, author, narrator string) BookTitleParts {
	raw = strings.TrimSpace(raw)
	out := BookTitleParts{Title: raw}
	if raw == "" {
		return out
	}
	p := parseSearchTitle(raw, author, narrator)
	if p.TitleIsSeries || strings.TrimSpace(p.Title) == "" || !hasLetter.MatchString(p.Title) {
		return out
	}
	out.Title = strings.TrimSpace(p.Title)
	if p.NameSplit && !p.Junk {
		out.Series, out.Position = strings.TrimSpace(p.Series), strings.TrimSpace(p.Position)
	}
	return out
}

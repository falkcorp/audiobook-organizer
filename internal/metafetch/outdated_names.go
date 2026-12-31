// file: internal/metafetch/outdated_names.go
// guid: 7ef0cfae-68ad-4570-a4e4-8da7708152ff

package metafetch

import (
	"fmt"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
)

// PeopleReader reads the names a book is credited to.
type PeopleReader interface {
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
	GetAuthorByID(id int) (*database.Author, error)
	GetBookNarrators(bookID string) ([]database.BookNarrator, error)
	GetNarratorByID(id int) (*database.Narrator, error)
}

// PeopleTags is the author and the narrator a write-back puts into book b's
// files: every credited name, or the book row's own when it has no credits.
func PeopleTags(db PeopleReader, b *database.Book) (artist, narrator string) {
	var authors, narrators []string
	if credits, err := db.GetBookAuthors(b.ID); err == nil && len(credits) > 0 {
		for _, c := range credits {
			if a, err := db.GetAuthorByID(c.AuthorID); err == nil && a != nil {
				authors = append(authors, a.Name)
			}
		}
	} else if b.AuthorID != nil {
		if a, err := db.GetAuthorByID(*b.AuthorID); err == nil && a != nil {
			authors = append(authors, a.Name)
		}
	}
	if credits, err := db.GetBookNarrators(b.ID); err == nil && len(credits) > 0 {
		for _, c := range credits {
			if n, err := db.GetNarratorByID(c.NarratorID); err == nil && n != nil {
				narrators = append(narrators, n.Name)
			}
		}
	} else if b.Narrator != nil && *b.Narrator != "" {
		narrators = append(narrators, *b.Narrator)
	}
	return strings.Join(authors, ", "), strings.Join(narrators, " & ")
}

// OutdatedNames compares names (keys of guessableTags: "artist", "narrator",
// "series") with the tags of the file at path, the way a write-back decides what
// to write. It returns, for each name that differs, the value it was compared
// with: the author is read from ALBUMARTIST before ARTIST, so a file whose
// artist is right can still hold another author. A tag the file lacks is "". A
// value with the same letters in another spelling ("R.A. Mejia" for "R. A. Mejia",
// a comma for "&") is no other name and is left out: it isn't worth a write. An
// empty name is not compared: a write-back writes no empty tag.
func OutdatedNames(path string, names map[string]string) (map[string]string, error) {
	want := make(map[string]any, len(names))
	for k, v := range names {
		if v != "" {
			want[k] = v
		}
	}
	current, err := metadata.ExtractMetadata(path, nil)
	if err != nil {
		return nil, fmt.Errorf("read the tags of %s: %w", path, err)
	}
	outdated := withGuessedTags(path, want, filterTagsAgainst(path, current, want))
	if len(outdated) == 0 {
		return nil, nil
	}
	raw, err := metadata.ReadRawTags(path)
	if err != nil {
		return nil, fmt.Errorf("read the tags of %s: %w", path, err)
	}
	read := currentTagValueMap(current)
	held := make(map[string]string, len(outdated))
	for k := range outdated {
		held[k] = ""
		if holdsAny(raw, guessableTags[k]) { // else the value was guessed
			held[k] = read[k]
		}
		if key := personname.LettersKey(names[k]); key != "" && key == personname.LettersKey(held[k]) {
			delete(held, k)
		}
	}
	if len(held) == 0 {
		return nil, nil
	}
	return held, nil
}

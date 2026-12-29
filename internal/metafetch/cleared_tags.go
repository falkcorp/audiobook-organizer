// file: internal/metafetch/cleared_tags.go
// guid: a452e52a-8fbf-4e92-a9eb-1a349ac6c52a

package metafetch

import (
	"fmt"
	"maps"
	"slices"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metastate"
)

// clearableField is a field whose old tags leave the files when it is emptied.
type clearableField struct {
	// state is the field-state key, "" for a field whose clear stores no blank
	// override (its history decides alone); tag is the write-back tag map key.
	state, tag string
	empty      bool
	// history are the change-history names; any of them emptied by hand is a
	// clear.
	history []string
}

// clearedTagKeys returns the write-back tag map keys of the fields a person
// emptied on the book and that are still empty. An empty column alone is not a
// clear: most books simply never had the value looked up, and their files may
// hold it. narrator is the credit the write-back resolved, joins included.
//
// An empty stored override is not proof either: an earlier build stored one
// for every blank field the web editor sent, whatever the person changed, and
// a later fetch refreshes that row's date. The change history tells the two
// apart (clearedByHand).
//
// Fail closed: with the state or the history unreadable the write-back stops,
// since it would otherwise mark the book as written with the old tags still in
// place.
func (mfs *Service) clearedTagKeys(bookID string, book *database.Book, narrator string) ([]string, error) {
	state, err := LoadStateSnapshot(mfs.db, bookID)
	if err != nil {
		return nil, fmt.Errorf("read the cleared fields: %w", err)
	}
	blank := func(v *string) bool { return v == nil || strings.TrimSpace(*v) == "" }
	noYear := func(v *int) bool { return v == nil || *v <= 0 }
	hist := func(names ...string) []string { return names }
	var maybe []clearableField
	for _, f := range []clearableField{
		{database.FieldKeySeriesName, "series", book.SeriesID == nil, hist(database.HistoryFieldSeries)},
		{"", "series_index", book.SeriesSequence == nil && blank(book.SeriesPositionRaw), hist(database.HistoryFieldSeriesNo)},
		{database.FieldKeyNarrator, "narrator", narrator == "", hist("narrator")},
		{database.FieldKeyPublisher, "publisher", blank(book.Publisher), hist("publisher")},
		{database.FieldKeyLanguage, "language", blank(book.Language), hist("language")},
		{database.FieldKeyDescription, "description", blank(book.Description), hist("description")},
		{database.FieldKeyGenre, "genre", blank(book.Genre), hist("genre")},
		// The files hold one year, the recording's or else the book's.
		{"", "year", noYear(book.AudiobookReleaseYear) && noYear(book.PrintYear), hist("audiobook_release_year", "print_year")},
		{"", "print_year", noYear(book.PrintYear), hist("print_year")},
		{database.FieldKeyISBN10, "isbn10", blank(book.ISBN10), hist("isbn10")},
		{database.FieldKeyISBN13, "isbn13", blank(book.ISBN13), hist("isbn13")},
		{database.FieldKeyASIN, "asin", blank(book.ASIN), hist("asin")},
	} {
		if f.empty && (f.state == "" || state[f.state].OverrideValue == "") {
			maybe = append(maybe, f)
		}
	}
	if len(maybe) == 0 {
		return nil, nil
	}
	history, err := mfs.db.GetBookChangeHistory(bookID, 1<<30)
	if err != nil {
		return nil, fmt.Errorf("read the history of the cleared fields: %w", err)
	}
	var keys []string
	for _, f := range maybe {
		if slices.ContainsFunc(f.history, func(name string) bool { return clearedByHand(history, name) }) {
			keys = append(keys, f.tag)
		}
	}
	return keys, nil
}

// clearedByHand reports whether the last change of field in a book's history
// is a person emptying it: a manual row from a value to nothing. A row from
// nothing to nothing changed nothing and is passed over. A year of 0 is nothing.
func clearedByHand(history []database.MetadataChangeRecord, field string) bool {
	blank := func(raw *string) bool {
		v := metastate.Decode(raw)
		return v == nil || v == "" || ((field == "audiobook_release_year" || field == "print_year") && fmt.Sprint(v) == "0")
	}
	var last *database.MetadataChangeRecord
	for i := range history {
		r := &history[i]
		if r.Field != field || (blank(r.PreviousValue) && blank(r.NewValue)) {
			continue
		}
		if last == nil || r.ChangedAt.After(last.ChangedAt) {
			last = r
		}
	}
	return last != nil && last.ChangeType == database.ChangeTypeManual && blank(last.NewValue)
}

// withClearedTags adds to tagMap, the tags about to be written to path, the
// removal of whatever the file still holds for the cleared keys. The input map
// can be shared by several writers, so it is copied, never changed. The raw
// properties are read because metadata.ExtractMetadata guesses a series from
// the title or album, which would make a cleaned file look dirty forever.
//
// A cleared genre is replaced, not removed: a file with no genre is given
// defaultGenreTag, so removing it would rewrite the file on every write-back.
func withClearedTags(path string, tagMap map[string]any, cleared []string) map[string]any {
	if len(cleared) == 0 {
		return tagMap
	}
	raw, err := metadata.ReadRawTags(path)
	if err != nil {
		// TagLib cannot open the file, so it cannot remove a tag from it either.
		writeBackLog.Warn("write-back: cannot read %s to remove its cleared tags: %s",
			logger.SanitizeLogValue(path), logger.SanitizeLogValue(err.Error()))
		return tagMap
	}
	props := metadata.ClearedProperties(raw, cleared)
	genre := slices.Contains(cleared, "genre") && !slices.Equal(rawTag(raw, "GENRE"), []string{defaultGenreTag})
	if len(props) == 0 && !genre {
		return tagMap
	}
	out := maps.Clone(tagMap)
	if out == nil {
		out = map[string]any{}
	}
	if len(props) > 0 {
		out[metadata.RemovePropertiesKey] = props
	}
	if genre {
		out["genre"] = defaultGenreTag
	}
	return out
}

// rawTag is the value of a raw property, whatever the case of its name.
func rawTag(raw map[string][]string, name string) []string {
	for k, v := range raw {
		if strings.EqualFold(k, name) {
			return v
		}
	}
	return nil
}

// linkedCopyCleared narrows cleared to the fields a write-back also writes to
// version-linked copies; the other tags of a copy are its own.
func linkedCopyCleared(cleared []string) []string {
	var out []string
	for _, k := range cleared {
		if k == "narrator" || k == "genre" || k == "year" {
			out = append(out, k)
		}
	}
	return out
}

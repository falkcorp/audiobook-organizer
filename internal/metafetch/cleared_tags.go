// file: internal/metafetch/cleared_tags.go
// guid: a452e52a-8fbf-4e92-a9eb-1a349ac6c52a

package metafetch

import (
	"fmt"
	"maps"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metastate"
)

// clearableField is a field whose old tags leave the files when it is emptied.
type clearableField struct {
	// state is the field-state key, history the change-history name, tag the
	// write-back tag map key.
	state, history, tag string
	empty               bool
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
	blank := func(v *string) bool { return v == nil || *v == "" }
	var maybe []clearableField
	for _, f := range []clearableField{
		{database.FieldKeySeriesName, database.HistoryFieldSeries, "series", book.SeriesID == nil},
		{database.FieldKeyNarrator, "narrator", "narrator", narrator == ""},
		{database.FieldKeyPublisher, "publisher", "publisher", blank(book.Publisher)},
		{database.FieldKeyLanguage, "language", "language", blank(book.Language)},
		{database.FieldKeyDescription, "description", "description", blank(book.Description)},
		{database.FieldKeyISBN10, "isbn10", "isbn10", blank(book.ISBN10)},
		{database.FieldKeyISBN13, "isbn13", "isbn13", blank(book.ISBN13)},
		{database.FieldKeyASIN, "asin", "asin", blank(book.ASIN)},
	} {
		if f.empty && state[f.state].OverrideValue == "" {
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
		if clearedByHand(history, f.history) {
			keys = append(keys, f.tag)
		}
	}
	return keys, nil
}

// clearedByHand reports whether the last change of field in a book's history
// is a person emptying it: a manual row from a value to nothing. A row from
// nothing to nothing changed nothing and is passed over.
func clearedByHand(history []database.MetadataChangeRecord, field string) bool {
	blank := func(raw *string) bool {
		v := metastate.Decode(raw)
		return v == nil || v == ""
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
	if len(props) == 0 {
		return tagMap
	}
	out := maps.Clone(tagMap)
	if out == nil {
		out = map[string]any{}
	}
	out[metadata.RemovePropertiesKey] = props
	return out
}

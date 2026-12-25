// file: internal/metafetch/cleared_tags.go
// guid: a452e52a-8fbf-4e92-a9eb-1a349ac6c52a

package metafetch

import (
	"fmt"
	"maps"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// clearsTrustedSince is the first moment an empty stored override proves that a
// person emptied the field. The web editor sends blank fields on every save,
// and an earlier build stored those blanks as overrides too: such a row says
// nothing about the file, whose tag may be the only place the value is left.
// Every build deployed since this date skips them (UpdateAudiobook's blankNoop).
var clearsTrustedSince = time.Date(2026, 12, 23, 0, 0, 0, 0, time.UTC)

// clearedTagKeys returns the write-back tag map keys of the fields a person
// emptied on the book and that are still empty. An empty column alone is not a
// clear: most books simply never had the value looked up, and their files may
// hold it. narrator is the credit the write-back resolved, joins included.
//
// Fail closed: with the field state unreadable the write-back stops, since it
// would otherwise mark the book as written with the old tags still in place.
func (mfs *Service) clearedTagKeys(bookID string, book *database.Book, narrator string) ([]string, error) {
	state, err := LoadStateSnapshot(mfs.db, bookID)
	if err != nil {
		return nil, fmt.Errorf("read the cleared fields: %w", err)
	}
	blank := func(v *string) bool { return v == nil || *v == "" }
	var keys []string
	for _, f := range []struct {
		field, tag string
		empty      bool
	}{
		{database.FieldKeySeriesName, "series", book.SeriesID == nil},
		{database.FieldKeyNarrator, "narrator", narrator == ""},
		{database.FieldKeyPublisher, "publisher", blank(book.Publisher)},
		{database.FieldKeyLanguage, "language", blank(book.Language)},
		{database.FieldKeyDescription, "description", blank(book.Description)},
		{database.FieldKeyISBN10, "isbn10", blank(book.ISBN10)},
		{database.FieldKeyISBN13, "isbn13", blank(book.ISBN13)},
		{database.FieldKeyASIN, "asin", blank(book.ASIN)},
	} {
		entry := state[f.field]
		if f.empty && entry.OverrideValue == "" && !entry.UpdatedAt.Before(clearsTrustedSince) {
			keys = append(keys, f.tag)
		}
	}
	return keys, nil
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

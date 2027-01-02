// file: internal/metadata/cleared_tags.go
// guid: e6bb4ebb-8984-4cfa-b4a3-69253d22b6b8

package metadata

import (
	"slices"
	"strings"
)

// RemovePropertiesKey is the entry of a write-back tag map that names the
// TagLib properties to remove from the file ([]string, from
// ClearedProperties). Every other entry sets a tag, and an empty value there
// means "leave it alone" (buildWriteTagMap), so a removal has to be asked for
// by name.
const RemovePropertiesKey = "remove_properties"

// clearedTag is what a file loses when a person empties one book field.
type clearedTag struct {
	// own are the properties that hold nothing but the field: the ones
	// buildWriteTagMap writes for it and the other spellings the reader takes
	// for it, which would otherwise bring the old value straight back.
	own []string
	// mirrors are properties buildWriteTagMap also writes the value to but
	// that can hold something else (an anthology's GROUPING, a file's own
	// COMMENT). One is removed only when it holds the same value as a property
	// in own.
	mirrors []string
}

// clearedTags is keyed like the write-back tag map. A cleared series takes its
// number along: a position means nothing without a series.
var clearedTags = map[string]clearedTag{
	"series": {
		own: []string{"SERIES", "SERIESNAME", "SERIES_NAME", "MOVEMENTNAME",
			"SERIES_INDEX", "SERIESINDEX", TagSeriesPart, "MOVEMENTNUMBER"},
		mirrors: []string{"GROUPING"},
	},
	"series_index": {own: []string{"SERIES_INDEX", "SERIESINDEX", TagSeriesPart, "MOVEMENTNUMBER"}},
	"year": {
		own:     []string{"DATE", "YEAR", "ORIGINALDATE"},
		mirrors: []string{"RELEASEDATE"},
	},
	"print_year":  {own: []string{TagPrintYear, "PRINT_YEAR", "PRINTYEAR"}},
	"narrator":    {own: []string{"NARRATOR", "PERFORMER"}},
	"publisher":   {own: []string{"PUBLISHER", "LABEL"}},
	"language":    {own: []string{"LANGUAGE"}},
	"description": {own: []string{"DESCRIPTION"}, mirrors: []string{"COMMENT"}},
	"isbn10":      {own: []string{"ISBN10", TagISBN10}},
	"isbn13":      {own: []string{"ISBN13", TagISBN13}},
	"asin":        {own: []string{"ASIN", TagASIN}},
}

// ClearedProperties returns, sorted, the properties of a file's raw tags
// (ReadRawTags) that must go because the book fields named by keys (write-back
// tag map keys) were emptied. A file that carries none of them gets nil, so it
// is not rewritten.
func ClearedProperties(raw map[string][]string, keys []string) []string {
	have := make(map[string][]string, len(raw))
	for k, v := range raw {
		have[strings.ToUpper(k)] = v
	}
	var out []string
	for _, key := range keys {
		tag := clearedTags[key]
		var gone []string // the values removed for this field
		for _, prop := range tag.own {
			if vals, ok := have[prop]; ok {
				out = append(out, prop)
				gone = append(gone, vals...)
			}
		}
		for _, prop := range tag.mirrors {
			vals := have[prop]
			if len(vals) > 0 && !slices.ContainsFunc(vals, func(v string) bool { return !slices.Contains(gone, v) }) {
				out = append(out, prop)
			}
		}
	}
	slices.Sort(out)
	return slices.Compact(out) // a series and its number can both be cleared
}

// removedProperties is the RemovePropertiesKey entry of a tag map, or nil.
func removedProperties(metadata map[string]any) []string {
	props, _ := metadata[RemovePropertiesKey].([]string)
	return props
}

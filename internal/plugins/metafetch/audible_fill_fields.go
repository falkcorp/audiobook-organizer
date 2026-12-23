// file: internal/plugins/metafetch/audible_fill_fields.go
// guid: 0b421314-4b79-4c7d-8a7a-3dcc16cfbb59

package metafetch

import (
	"fmt"
	"slices"
	"strconv"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// fillField is one book field audible-fill can fill.
type fillField struct {
	// key names the field in params and results (its Book JSON name).
	key string
	// locks are the owner's field locks that keep it from being written.
	locks []string
	// blank reports that the book has no value.
	blank func(b *database.Book) bool
	// value is Audible's, rendered; "" when Audible has none worth writing.
	value func(id *metadata.AudibleIdentity, seriesName string) string
	set   func(b *database.Book, v string)
}

func blankText(get func(*database.Book) *string) func(*database.Book) bool {
	return func(b *database.Book) bool { return !metafetch.FilledString(get(b)) }
}

// goodText is v, or "" for a placeholder such as "Unknown".
func goodText(v string) string {
	v = strings.TrimSpace(v)
	if metafetch.IsGarbageValue(v) {
		return ""
	}
	return v
}

func setInt(dst **int, v string) {
	if n, err := strconv.Atoi(v); err == nil {
		*dst = &n
	}
}

// fillFields is every field the job fills. A placeholder ("Unknown", "N/A")
// counts as blank, as in the fill-only apply (metafetch.StripFilledFields).
//
// Two things Audible knows are left to others on purpose. The explicit flag
// hides a book from other people and has to reach every copy in its version
// group: explicit-backfill does that. A book in no series is not put in one:
// that would create and pick series rows, which is a judgement, not a blank;
// the result counts those books (NoSeries).
var fillFields = []fillField{
	{
		key: database.FieldKeyCoverURL, locks: []string{database.FieldKeyCoverURL},
		blank: func(b *database.Book) bool { return !bookHasCover(b) },
		value: func(id *metadata.AudibleIdentity, _ string) string { return strings.TrimSpace(id.CoverURL) },
		set:   func(b *database.Book, v string) { b.CoverURL = &v },
	},
	{
		key: database.FieldKeyNarrator, locks: []string{database.FieldKeyNarrator},
		blank: blankText(func(b *database.Book) *string { return b.Narrator }),
		value: func(id *metadata.AudibleIdentity, _ string) string { return goodText(strings.Join(id.Narrators, ", ")) },
		set:   func(b *database.Book, v string) { b.Narrator = &v },
	},
	{
		key: database.FieldKeyPublisher, locks: []string{database.FieldKeyPublisher},
		blank: blankText(func(b *database.Book) *string { return b.Publisher }),
		value: func(id *metadata.AudibleIdentity, _ string) string { return goodText(id.Publisher) },
		set:   func(b *database.Book, v string) { b.Publisher = &v },
	},
	{
		key: database.FieldKeyLanguage, locks: []string{database.FieldKeyLanguage},
		blank: blankText(func(b *database.Book) *string { return b.Language }),
		value: func(id *metadata.AudibleIdentity, _ string) string { return goodText(id.Language) },
		set:   func(b *database.Book, v string) { b.Language = &v },
	},
	{
		key: database.FieldKeyAudiobookReleaseYear, locks: []string{database.FieldKeyAudiobookReleaseYear},
		blank: func(b *database.Book) bool { return !metafetch.FilledInt(b.AudiobookReleaseYear) },
		value: func(id *metadata.AudibleIdentity, _ string) string {
			// Audible dates an unscheduled release far in the future.
			if id.ReleaseYear < 1900 || id.ReleaseYear > time.Now().Year()+1 {
				return ""
			}
			return strconv.Itoa(id.ReleaseYear)
		},
		set: func(b *database.Book, v string) { setInt(&b.AudiobookReleaseYear, v) },
	},
	{
		// A lock on the series holds its number too (StripLockedFields).
		key: database.FieldKeySeriesPosition, locks: []string{database.FieldKeySeriesPosition, database.FieldKeySeriesName},
		blank: func(b *database.Book) bool {
			return b.SeriesID != nil && b.SeriesSequence == nil && !metafetch.FilledString(b.SeriesPositionRaw)
		},
		value: seriesNumber,
		set: func(b *database.Book, v string) {
			b.SeriesPositionRaw = &v
			setInt(&b.SeriesSequence, v)
		},
	},
	{
		key: database.FieldKeyISBN13, locks: []string{database.FieldKeyISBN13},
		blank: bookHasNoISBN,
		value: func(id *metadata.AudibleIdentity, _ string) string { return normISBN13(id.ISBN) },
		set:   func(b *database.Book, v string) { b.ISBN13 = &v },
	},
	{
		key: database.FieldKeyDescription, locks: []string{database.FieldKeyDescription},
		blank: blankText(func(b *database.Book) *string { return b.Description }),
		value: func(id *metadata.AudibleIdentity, _ string) string { return goodText(id.Description) },
		set:   func(b *database.Book, v string) { b.Description = &v },
	},
	{
		key: database.FieldKeyGenre, locks: []string{database.FieldKeyGenre},
		blank: blankText(func(b *database.Book) *string { return b.Genre }),
		value: func(id *metadata.AudibleIdentity, _ string) string { return util.JoinGenres(id.Genres) },
		set:   func(b *database.Book, v string) { b.Genre = &v },
	},
	{
		key:   "subtitle",
		blank: blankText(func(b *database.Book) *string { return b.Subtitle }),
		value: func(id *metadata.AudibleIdentity, _ string) string { return goodText(id.Subtitle) },
		set:   func(b *database.Book, v string) { b.Subtitle = &v },
	},
	{
		key:   "abridged",
		blank: func(b *database.Book) bool { return b.Abridged == nil },
		value: func(id *metadata.AudibleIdentity, _ string) string {
			switch strings.ToLower(strings.TrimSpace(id.FormatType)) {
			case "abridged":
				return "true"
			case "unabridged":
				return "false"
			}
			return ""
		},
		set: func(b *database.Book, v string) { b.Abridged = new(v == "true") },
	},
	{
		key:   "audible_runtime_min",
		blank: func(b *database.Book) bool { return !metafetch.FilledInt(b.AudibleRuntimeMin) },
		value: func(id *metadata.AudibleIdentity, _ string) string {
			if id.RuntimeMin <= 0 {
				return ""
			}
			return strconv.Itoa(id.RuntimeMin)
		},
		set: func(b *database.Book, v string) { setInt(&b.AudibleRuntimeMin, v) },
	},
}

// seriesNumber is the product's number in the book's own series. A product in
// several series has a number in each, so the names must agree; a range is a
// box set's.
func seriesNumber(id *metadata.AudibleIdentity, seriesName string) string {
	want := normSeriesName(seriesName)
	if want == "" {
		return ""
	}
	for _, s := range id.Series {
		seq := strings.TrimSpace(s.Sequence)
		if normSeriesName(s.Title) != want || isSequenceRange(seq) {
			continue
		}
		if n, err := strconv.ParseFloat(seq, 64); err == nil && n >= 0 {
			return seq
		}
	}
	return ""
}

// selectFillFields is the fields param; none named means all.
func selectFillFields(keys []string) ([]fillField, error) {
	if len(keys) == 0 {
		return fillFields, nil
	}
	for _, k := range keys {
		if !slices.ContainsFunc(fillFields, func(f fillField) bool { return f.key == k }) {
			return nil, fmt.Errorf("%s: unknown field %q", audibleFillOpID, k)
		}
	}
	var out []fillField
	for _, f := range fillFields {
		if slices.Contains(keys, f.key) {
			out = append(out, f)
		}
	}
	return out, nil
}

// openFields is the fields blank on b that no lock holds.
func openFields(b *database.Book, locks database.FieldLocks, fields []fillField) []fillField {
	var out []fillField
	for _, f := range fields {
		if f.blank(b) && !slices.ContainsFunc(f.locks, locks.Locked) {
			out = append(out, f)
		}
	}
	return out
}

// plannedFill is one value about to be written.
type plannedFill struct {
	field fillField
	value string
}

// planFill is what the product fills on b as it stands: the preview's rows,
// and, asked again on the fresh row, the live write. cover is the cover value
// to write, "" for none: the product's image in a preview, the stored file in
// a live run.
func planFill(b *database.Book, seriesName string, locks database.FieldLocks, fields []fillField, id *metadata.AudibleIdentity, cover string) []plannedFill {
	var out []plannedFill
	for _, f := range openFields(b, locks, fields) {
		v := cover
		if f.key != database.FieldKeyCoverURL {
			v = f.value(id, seriesName)
		}
		if v != "" {
			out = append(out, plannedFill{field: f, value: v})
		}
	}
	return out
}

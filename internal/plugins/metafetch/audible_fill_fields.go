// file: internal/plugins/metafetch/audible_fill_fields.go
// guid: 0b421314-4b79-4c7d-8a7a-3dcc16cfbb59

package metafetch

import (
	"fmt"
	"math"
	"regexp"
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
	value func(b *database.Book, id *metadata.AudibleIdentity, seriesName string) string
	set   func(b *database.Book, v string)
	// recording marks a field that belongs to one recording of the book, not
	// to the book: it is filled only when the lengths show that the product is
	// that recording (sameRecording).
	recording bool
	// history is the names the field's history rows carry, when they are not
	// just key.
	history []string
	// replace marks the cover field of a run or book whose cover is to be
	// replaced (replacingCover): it counts as blank whatever the book has.
	replace bool
}

// replacingCover is fields with a cover field that replaces the book's cover.
func replacingCover(fields []fillField) []fillField {
	i := slices.IndexFunc(fillFields, func(f fillField) bool { return f.key == database.FieldKeyCoverURL })
	cover := fillFields[i]
	cover.replace, cover.blank = true, func(*database.Book) bool { return true }
	return append(slices.DeleteFunc(slices.Clone(fields), func(f fillField) bool { return f.key == cover.key }), cover)
}

func replacesCover(fields []fillField) bool {
	return slices.ContainsFunc(fields, func(f fillField) bool { return f.replace })
}

// historyNames is the names the field's history rows carry.
func (f fillField) historyNames() []string {
	if f.history != nil {
		return f.history
	}
	return []string{f.key}
}

// fillKeyExplicit is Audible's adult-content flag.
const fillKeyExplicit = "explicit"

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
// What Audible knows and this list leaves out is in identityNotFilled, each
// with its reason; TestFillFields_CoverEverythingAudibleSends fails for a value
// that is in neither.
//
// The explicit flag has no set: it hides a book from other people and has to
// reach every copy in the version group, so explicit-backfill's own write
// (explicitBackfillRun.apply) makes it.
var fillFields = []fillField{
	{
		key: database.FieldKeyCoverURL, locks: []string{database.FieldKeyCoverURL},
		blank: func(b *database.Book) bool { return !bookHasCover(b) },
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string {
			return strings.TrimSpace(id.CoverURL)
		},
		set: func(b *database.Book, v string) { b.CoverURL = &v },
	},
	{
		key: database.FieldKeyNarrator, recording: true, locks: []string{database.FieldKeyNarrator},
		blank: blankText(func(b *database.Book) *string { return b.Narrator }),
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string {
			return goodText(strings.Join(id.Narrators, ", "))
		},
		set: func(b *database.Book, v string) { b.Narrator = &v },
	},
	{
		key: database.FieldKeyPublisher, recording: true, locks: []string{database.FieldKeyPublisher},
		blank: blankText(func(b *database.Book) *string { return b.Publisher }),
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string { return goodText(id.Publisher) },
		set:   func(b *database.Book, v string) { b.Publisher = &v },
	},
	{
		key: database.FieldKeyLanguage, locks: []string{database.FieldKeyLanguage},
		blank: blankText(func(b *database.Book) *string { return b.Language }),
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string { return goodText(id.Language) },
		set:   func(b *database.Book, v string) { b.Language = &v },
	},
	{
		key: database.FieldKeyAudiobookReleaseYear, recording: true, locks: []string{database.FieldKeyAudiobookReleaseYear},
		blank: func(b *database.Book) bool { return !metafetch.FilledInt(b.AudiobookReleaseYear) },
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string {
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
		value:   seriesNumber,
		history: []string{database.FieldKeySeriesPosition, "series_sequence", "series_position_raw"},
		set: func(b *database.Book, v string) {
			b.SeriesPositionRaw = &v
			setInt(&b.SeriesSequence, v)
		},
	},
	{
		key: database.FieldKeyISBN13, recording: true, locks: []string{database.FieldKeyISBN13},
		blank: bookHasNoISBN,
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string { return normISBN13(id.ISBN) },
		set:   func(b *database.Book, v string) { b.ISBN13 = &v },
	},
	{
		key: database.FieldKeyDescription, locks: []string{database.FieldKeyDescription},
		blank: blankText(func(b *database.Book) *string { return b.Description }),
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string { return goodText(id.Description) },
		set:   func(b *database.Book, v string) { b.Description = &v },
	},
	{
		key: database.FieldKeyGenre, locks: []string{database.FieldKeyGenre},
		blank: blankText(func(b *database.Book) *string { return b.Genre }),
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string {
			return util.JoinGenres(id.Genres)
		},
		set: func(b *database.Book, v string) { b.Genre = &v },
	},
	{
		key:   "subtitle",
		blank: blankText(func(b *database.Book) *string { return b.Subtitle }),
		value: func(b *database.Book, id *metadata.AudibleIdentity, _ string) string { return usefulSubtitle(b, id) },
		set:   func(b *database.Book, v string) { b.Subtitle = &v },
	},
	{
		key: "abridged", recording: true,
		blank: func(b *database.Book) bool { return b.Abridged == nil },
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string {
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
		key: "audible_runtime_min", recording: true,
		blank: func(b *database.Book) bool { return !metafetch.FilledInt(b.AudibleRuntimeMin) },
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string {
			if id.RuntimeMin <= 0 {
				return ""
			}
			return strconv.Itoa(id.RuntimeMin)
		},
		set: func(b *database.Book, v string) { setInt(&b.AudibleRuntimeMin, v) },
	},
	{
		key: fillKeyExplicit,
		blank: func(b *database.Book) bool {
			return b.Explicit == nil && b.ExplicitSetBy != database.ExplicitSetByOwner
		},
		value: func(_ *database.Book, id *metadata.AudibleIdentity, _ string) string {
			if id.Explicit == nil {
				return ""
			}
			return strconv.FormatBool(*id.Explicit)
		},
	},
}

// identityNotFilled is the values of metadata.AudibleIdentity the job does not
// write, with why.
var identityNotFilled = map[string]string{
	"ASIN":    "the book already has it: the record is looked up by it",
	"Title":   "what the record is checked against",
	"Authors": "what the record is checked against",
	"Teaser":  "a store blurb; the book gets the full description",
}

// sameRecordingRatio is how close the book's length must be to the product's
// for the product to be the same recording. The product check allows 25%,
// which still names the right book: a 2026-12-23 preview would have given an
// old Discworld recording, 24% shorter, the new recording's narrators.
const sameRecordingRatio = 0.05

// sameRecording reports whether the lengths show the product to be the
// recording the book holds. Audio stored twice counts once, as in
// confirmProduct. An unknown length shows nothing.
func sameRecording(bookSec, productMin int) bool {
	want := float64(productMin) * 60
	if bookSec <= 0 || want <= 0 {
		return false
	}
	return math.Abs(float64(onceThrough(bookSec, want))-want) <= sameRecordingRatio*want
}

// subtitleFiller is what is left of "Series Name, Book 3" without the name.
var subtitleFiller = regexp.MustCompile(`\b(?:the|a|an|of|in|from|series|saga|trilogy|book|volume|vol|part|number|no|\d+|` + numberWords + `)\b`)

// usefulSubtitle is the product's subtitle, or "" when it says nothing the
// book's title or series does not.
func usefulSubtitle(b *database.Book, id *metadata.AudibleIdentity) string {
	sub := goodText(id.Subtitle)
	n := normTitle(sub)
	if n == "" || containsWords(normTitle(b.Title), n) || containsWords(normTitle(id.Title), n) {
		return ""
	}
	rest := " " + n + " "
	for _, s := range id.Series {
		if name := normSeriesName(s.Title); name != "" {
			rest = strings.ReplaceAll(rest, " "+name+" ", " ")
		}
	}
	if strings.TrimSpace(subtitleFiller.ReplaceAllString(rest, "")) == "" {
		return ""
	}
	return sub
}

// containsWords reports whether part is in s as whole words; both normalized.
func containsWords(s, part string) bool {
	return strings.Contains(" "+s+" ", " "+part+" ")
}

// seriesNumber is the product's number in the book's own series. A product in
// several series has a number in each, so the names must agree; a range is a
// box set's.
func seriesNumber(_ *database.Book, id *metadata.AudibleIdentity, seriesName string) string {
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

func anyLocked(f fillField, locks database.FieldLocks) bool {
	return slices.ContainsFunc(f.locks, locks.Locked)
}

// openFields is the fields blank on b that no lock holds.
func openFields(b *database.Book, locks database.FieldLocks, fields []fillField) []fillField {
	var out []fillField
	for _, f := range fields {
		if f.blank(b) && !anyLocked(f, locks) {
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
			v = f.value(b, id, seriesName)
		}
		if v != "" {
			out = append(out, plannedFill{field: f, value: v})
		}
	}
	return out
}

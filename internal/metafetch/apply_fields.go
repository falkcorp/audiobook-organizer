// file: internal/metafetch/apply_fields.go
// guid: e3dc3bd1-0410-4e52-9d69-c900a119c5ea

package metafetch

import (
	"log/slog"
	"sort"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// The apply-selection vocabulary: the names a metadata apply request carries
// in "fields". It is deliberately NOT the lock vocabulary (database.FieldKey*),
// although some spellings coincide: a selection names a checkbox on a candidate
// ("author", "series", "year", "isbn"), a lock names a book field
// ("author_name", "series_name", "audiobook_release_year", "isbn10" and
// "isbn13"). Never pass one where the other is wanted.
const (
	ApplyFieldTitle           = "title"
	ApplyFieldAuthor          = "author"
	ApplyFieldNarrator        = "narrator"
	ApplyFieldSeries          = "series"
	ApplyFieldSeriesPosition  = "series_position"
	ApplyFieldSeriesSecondary = "series_secondary"
	ApplyFieldYear            = "year"
	ApplyFieldPublisher       = "publisher"
	ApplyFieldISBN            = "isbn"
	ApplyFieldASIN            = "asin"
	ApplyFieldCoverURL        = "cover_url"
	ApplyFieldDescription     = "description"
	ApplyFieldLanguage        = "language"
	ApplyFieldGenre           = "genre"
	ApplyFieldSubtitle        = "subtitle"
	ApplyFieldAbridged        = "abridged"
	ApplyFieldExplicit        = "explicit"
	ApplyFieldPageCount       = "page_count"
	ApplyFieldDuration        = "duration_sec"
)

// ApplyField is one user-selectable field of a metadata apply.
//
// ApplyFields is the ONE list three things are derived from:
//
//   - the apply allowlist (FilterApplyFields): a field not selected is zeroed
//     before the apply, so it is never written;
//   - fetched_value provenance (FetchedProvenance): every field the apply can
//     write records what the provider said;
//   - the web apply dialogs, whose shared list
//     (web/src/config/metadataApplyFields.ts) must name exactly these keys --
//     TestApplyFieldsMatchWebList reads that file and fails on any difference.
//
// The allowlist and the provenance list used to be two hand-written lists in
// service_apply.go, and they had drifted from the apply and from each other:
// the UI sent "series_position" and the server had no branch for it, unchecking
// "isbn" still wrote ISBN10/ISBN13, subtitle/abridged/page count/secondary
// series/runtime were written whatever was selected, and provenance was
// recorded for eight fields out of the twenty-odd the apply writes.
type ApplyField struct {
	// Key is the allowlist name the apply request carries in "fields". It is
	// the MetadataCandidate JSON key of the field, which is how the web dialogs
	// look the value up on a candidate.
	Key string
	// clear zeroes every BookMetadata member this field controls.
	clear func(*metadata.BookMetadata)
	// provenance adds this field's fetched_value rows to out, keyed by the
	// field-state vocabulary (database.FieldKey* where the field is lockable:
	// author_name, series_name, isbn10...), NOT by Key. The literal keys
	// (print_year, subtitle, page_count...) have no lock. Only
	// non-empty values are added: saveMetadataState deletes rows missing from
	// the map it is given, so an empty value must mean "no row", not "blank".
	provenance func(metadata.BookMetadata, map[string]any)
}

func putString(out map[string]any, key, v string) {
	if v != "" {
		out[key] = v
	}
}

// ApplyFields is every field a metadata apply can write, in UI display order.
// Category tags are deliberately absent: they are additive book_tags, not a
// Book column, and are applied whatever the selection (see ApplyMetadataCandidateWithOptions).
var ApplyFields = []ApplyField{
	{Key: ApplyFieldTitle,
		clear:      func(m *metadata.BookMetadata) { m.Title = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) { putString(out, database.FieldKeyTitle, m.Title) }},
	{Key: ApplyFieldAuthor,
		clear: func(m *metadata.BookMetadata) { m.Author, m.Authors, m.AuthorASINs = "", nil, nil },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			putString(out, database.FieldKeyAuthorName, m.Author)
		}},
	{Key: ApplyFieldNarrator,
		clear: func(m *metadata.BookMetadata) { m.Narrator = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			putString(out, database.FieldKeyNarrator, m.Narrator)
		}},
	{Key: ApplyFieldSeries,
		clear: func(m *metadata.BookMetadata) { m.Series = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			putString(out, database.FieldKeySeriesName, m.Series)
		}},
	{Key: ApplyFieldSeriesPosition,
		clear: func(m *metadata.BookMetadata) { m.SeriesPosition = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			putString(out, database.FieldKeySeriesPosition, m.SeriesPosition)
		}},
	{Key: ApplyFieldSeriesSecondary,
		clear: func(m *metadata.BookMetadata) {
			m.SeriesSecondary = ""
			m.SeriesSecondaryPosition = ""
		},
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			putString(out, "series_secondary", m.SeriesSecondary)
			putString(out, "series_secondary_position", m.SeriesSecondaryPosition)
		}},
	{Key: ApplyFieldYear,
		clear: func(m *metadata.BookMetadata) { m.PublishYear = 0 },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			if m.PublishYear == 0 {
				return
			}
			// Keyed by the column the year routes to (see applyMetadataUnguarded).
			if m.PublishYearIsAudiobookRelease {
				out[database.FieldKeyAudiobookReleaseYear] = m.PublishYear
			} else {
				out["print_year"] = m.PublishYear
			}
		}},
	{Key: ApplyFieldPublisher,
		clear: func(m *metadata.BookMetadata) { m.Publisher = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			putString(out, database.FieldKeyPublisher, m.Publisher)
		}},
	{Key: ApplyFieldISBN,
		// One UI checkbox for all three ISBN members: unchecking "isbn" used to
		// clear only ISBN and leave ISBN10/ISBN13 to be written.
		clear: func(m *metadata.BookMetadata) {
			m.ISBN = ""
			m.ISBN10 = ""
			m.ISBN13 = ""
		},
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			// Same resolution as applyMetadataUnguarded, so the fetched_value is
			// the value the column could have received.
			putString(out, database.FieldKeyISBN13, firstNonEmpty(m.ISBN13, isbnOfLen(m.ISBN, 13)))
			putString(out, database.FieldKeyISBN10, firstNonEmpty(m.ISBN10, isbnOfLen(m.ISBN, 10)))
		}},
	{Key: ApplyFieldASIN,
		clear:      func(m *metadata.BookMetadata) { m.ASIN = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) { putString(out, database.FieldKeyASIN, m.ASIN) }},
	{Key: ApplyFieldCoverURL,
		clear: func(m *metadata.BookMetadata) { m.CoverURL = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			putString(out, database.FieldKeyCoverURL, m.CoverURL)
		}},
	{Key: ApplyFieldDescription,
		clear: func(m *metadata.BookMetadata) { m.Description = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			putString(out, database.FieldKeyDescription, m.Description)
		}},
	{Key: ApplyFieldLanguage,
		clear: func(m *metadata.BookMetadata) { m.Language = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			putString(out, database.FieldKeyLanguage, m.Language)
		}},
	{Key: ApplyFieldGenre,
		clear:      func(m *metadata.BookMetadata) { m.Genre = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) { putString(out, database.FieldKeyGenre, m.Genre) }},
	{Key: ApplyFieldSubtitle,
		clear:      func(m *metadata.BookMetadata) { m.Subtitle = "" },
		provenance: func(m metadata.BookMetadata, out map[string]any) { putString(out, "subtitle", m.Subtitle) }},
	{Key: ApplyFieldAbridged,
		clear: func(m *metadata.BookMetadata) { m.Abridged = nil },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			if m.Abridged != nil {
				out["abridged"] = *m.Abridged
			}
		}},
	{Key: ApplyFieldExplicit,
		clear: func(m *metadata.BookMetadata) { m.Explicit = nil },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			if m.Explicit != nil {
				out["explicit"] = *m.Explicit
			}
		}},
	{Key: ApplyFieldPageCount,
		clear: func(m *metadata.BookMetadata) { m.PageCount = 0 },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			if m.PageCount > 0 {
				out["page_count"] = m.PageCount
			}
		}},
	{Key: ApplyFieldDuration,
		clear: func(m *metadata.BookMetadata) { m.DurationSec = 0 },
		provenance: func(m metadata.BookMetadata, out map[string]any) {
			// The apply stores the provider runtime as AudibleRuntimeMin.
			if m.DurationSec > 0 {
				out["audible_runtime_min"] = m.DurationSec / 60
			}
		}},
}

// ApplyFieldKeys returns the allowlist names in ApplyFields order.
func ApplyFieldKeys() []string {
	keys := make([]string, 0, len(ApplyFields))
	for _, f := range ApplyFields {
		keys = append(keys, f.Key)
	}
	return keys
}

// FilterApplyFields zeroes every field of meta whose key is not in fields. An
// empty fields list means "apply everything" (the batch paths pass nil). A
// name that is not an ApplyFields key is logged: it means a client and the
// server disagree on the vocabulary, which is how "series_position" went
// unhonored without anyone noticing.
func FilterApplyFields(meta metadata.BookMetadata, fields []string) metadata.BookMetadata {
	if len(fields) == 0 {
		return meta
	}
	allowed := make(map[string]bool, len(fields))
	for _, f := range fields {
		allowed[f] = true
	}
	for _, f := range ApplyFields {
		if allowed[f.Key] {
			delete(allowed, f.Key)
			continue
		}
		f.clear(&meta)
	}
	if len(allowed) > 0 {
		unknown := make([]string, 0, len(allowed))
		for k := range allowed {
			unknown = append(unknown, k)
		}
		sort.Strings(unknown)
		slog.Warn("metadata apply: ignoring unknown field names in the allowlist",
			"unknown", logger.SanitizeLogValue(strings.Join(unknown, ", ")), "known", ApplyFieldKeys())
	}
	return meta
}

// FetchedProvenance returns the fetched_value rows for meta, one entry per
// non-empty field-state key, from ApplyFields.
func FetchedProvenance(meta metadata.BookMetadata) map[string]any {
	out := map[string]any{}
	for _, f := range ApplyFields {
		f.provenance(meta, out)
	}
	return out
}

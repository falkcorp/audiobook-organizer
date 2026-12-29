// file: internal/books/aitypes/parsed.go
// guid: 8abfda0e-c42d-44b0-938b-37f8022b2353

// Package aitypes holds books' AI request and reply types and the reply
// decoders (moved out of HEAD's internal/ai at the F7-09 flip): what the
// scanner, dedup, metafetch, aiscan and the server exchange with books' AI
// layer (internal/books/aicall), with no client or router in it.
package aitypes

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/falkcorp/audiobook-organizer/internal/books/aiprompts"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
)

// ParsedMetadata represents structured metadata extracted from a filename
type ParsedMetadata struct {
	Title      string `json:"title"`
	Author     string `json:"author"`
	Series     string `json:"series,omitempty"`
	SeriesNum  int    `json:"series_number,omitempty"`
	Narrator   string `json:"narrator,omitempty"`
	Publisher  string `json:"publisher,omitempty"`
	Year       int    `json:"year,omitempty"`
	Confidence string `json:"confidence"` // high, medium, low

	// numericCoercions records the numeric fields decodeResultElement had to
	// coerce or drop because the model sent something other than a JSON
	// integer. Nil when nothing was coerced (so a normal result still
	// compares equal to a literal ParsedMetadata). Consumed and cleared by
	// logNumericCoercions, which knows the filename; never serialized.
	numericCoercions *[]numericCoercion
}

// numericCoercion is one numeric field whose model-sent value was not a
// plain JSON integer.
type numericCoercion struct {
	Field   string // JSON key, e.g. "year"
	Raw     string // the raw JSON value as sent, truncated
	Dropped bool   // true: the value was unusable and the field is zero
}

// lenientInt decodes a numeric metadata field from an LLM reply without ever
// failing the decode.
//
// The local model has been seen sending "year": "2015" and
// "year": "not available" for a field the prompt shows as a number. A plain
// int field fails the whole json.Unmarshal on either, and in the batch path
// that failed every book in the batch ("result 0 does not decode as
// metadata: ... ParsedMetadata.year of type int"). So:
//
//   - a JSON number token that is digits, optionally followed by "." and one
//     or more zeros (2015, 3.0), is the value; 3.0 is recorded as coerced;
//   - a JSON string that is optional surrounding whitespace, then an optional
//     "+", then digits, optionally followed by "." and one or more zeros
//     ("2015", " 3 ", "+3", "03", "3.0"), is the value, recorded as coerced;
//   - null is zero, not recorded (the observed "found nothing" placeholder);
//   - anything else is zero for THIS FIELD ONLY, recorded as dropped:
//     non-numeric text, "", a fraction ("3.5", 3.5), any exponent form
//     ("1e3" and bare 1e3 alike -- a year or series position is never
//     written that way, so it is more likely noise than a value), hex, "NaN",
//     "Inf", a sign other than a leading "+" in a string, a number out of int
//     range, a bool, object or array;
//   - a value below 1 (0, or a negative number) is dropped as well. Neither a
//     year nor a series position of 0 or less means anything, and every
//     consumer already requires > 0 (runAIBatchPhase copies SeriesNum only
//     when > 0; the ParseAudiobook handler uses Year and SeriesNum only when
//     > 0); the decoder states that rather than relying on it.
//
// So a decoded value is either >= 1 or 0, and 0 is the "no value" the save
// path skips.
type lenientInt struct {
	value   int
	raw     string
	coerced bool
	dropped bool
}

// maxCoercionRawBytes bounds the raw value kept for the coercion log line.
const maxCoercionRawBytes = 80

func (l *lenientInt) UnmarshalJSON(b []byte) error {
	*l = lenientInt{}
	t := bytes.TrimSpace(b)
	if bytes.Equal(t, []byte("null")) {
		return nil
	}
	l.raw = string(t)
	if len(l.raw) > maxCoercionRawBytes {
		cut := maxCoercionRawBytes
		for cut > 0 && !utf8.RuneStart(l.raw[cut]) {
			cut--
		}
		l.raw = l.raw[:cut] + "..."
	}

	text := string(t)
	isString := len(t) > 0 && t[0] == '"'
	if isString {
		var s string
		if err := json.Unmarshal(t, &s); err != nil {
			l.dropped = true
			return nil
		}
		text = strings.TrimSpace(s)
	}

	v, ok := cleanPositiveInt(text, isString)
	if !ok {
		l.dropped = true
		return nil
	}
	l.value = v
	// A plain JSON integer is the normal case and is not recorded; a string,
	// or a number written as 3.0, is.
	l.coerced = isString || strings.Contains(text, ".")
	return nil
}

// Numeric grammars for lenientInt. Group 1 is the integer part. Anchored, so
// exponents, hex, "NaN", "Inf", signs (other than a quoted leading "+") and
// fractions other than ".0+" never match.
var (
	quotedIntPattern = regexp.MustCompile(`^\+?([0-9]+)(?:\.0+)?$`)
	bareIntPattern   = regexp.MustCompile(`^([0-9]+)(?:\.0+)?$`)
)

// cleanPositiveInt parses text (already unquoted and trimmed when quoted) by
// the grammar documented on lenientInt and returns it when it fits in an int
// and is at least 1.
func cleanPositiveInt(text string, quoted bool) (int, bool) {
	re := bareIntPattern
	if quoted {
		re = quotedIntPattern
	}
	m := re.FindStringSubmatch(text)
	if m == nil {
		return 0, false
	}
	v, err := strconv.Atoi(m[1])
	if err != nil || v < 1 {
		return 0, false
	}
	return v, true
}

// carriesUsableMetadataKey reports whether obj has at least one ParsedMetadata
// key (matched case-insensitively, as encoding/json does) whose value was not
// a dropped numeric value. An element such as {"year": "not available"} is
// still decoded as an empty result for its slot, but it is no evidence that
// an unfamiliar wrapper key holds results: {"data": [{"series_number": {}}]}
// must stay rejected, as it was when that value failed the decode outright.
func carriesUsableMetadataKey(obj map[string]json.RawMessage, notes *[]numericCoercion) bool {
	dropped := map[string]bool{}
	if notes != nil {
		for _, c := range *notes {
			if c.Dropped {
				dropped[c.Field] = true
			}
		}
	}
	for key := range obj {
		for _, k := range parsedMetadataKeys {
			if strings.EqualFold(key, k) && !dropped[k] {
				return true
			}
		}
	}
	return false
}

// plainParsedMetadata has ParsedMetadata's fields and none of its methods,
// so parsedMetadataWire can embed it.
type plainParsedMetadata ParsedMetadata

// parsedMetadataWire is how decodeResultElement reads one result: every
// field decodes into the embedded ParsedMetadata exactly as before, except
// the numeric ones, which the shallower fields below shadow (encoding/json
// prefers the less-nested field for the same key) with lenientInt.
// TestParsedMetadataWire_ShadowsEveryNumericField fails if a numeric field
// is added to ParsedMetadata without a lenient shadow here.
type parsedMetadataWire struct {
	*plainParsedMetadata
	SeriesNum lenientInt `json:"series_number"`
	Year      lenientInt `json:"year"`
}

// decodeParsedMetadataLeniently decodes raw into a ParsedMetadata with the
// lenientInt rules for the numeric fields. It errors only when raw does not
// decode as an object whose string fields are strings -- i.e. exactly the
// failures a plain Unmarshal had, minus the numeric ones.
func decodeParsedMetadataLeniently(raw []byte) (*ParsedMetadata, error) {
	var m ParsedMetadata
	wire := parsedMetadataWire{plainParsedMetadata: (*plainParsedMetadata)(&m)}
	if err := json.Unmarshal(raw, &wire); err != nil {
		return nil, err
	}
	var notes []numericCoercion
	for _, f := range []struct {
		key string
		src lenientInt
		dst *int
	}{
		{"series_number", wire.SeriesNum, &m.SeriesNum},
		{"year", wire.Year, &m.Year},
	} {
		*f.dst = f.src.value
		if f.src.coerced || f.src.dropped {
			notes = append(notes, numericCoercion{Field: f.key, Raw: f.src.raw, Dropped: f.src.dropped})
		}
	}
	if len(notes) > 0 {
		m.numericCoercions = &notes
	}
	m.DropNoAnswers()
	return &m, nil
}

// DropNoAnswers empties every field the model filled with words for "nothing
// found" ("not specified", "n/a", "unknown") instead of leaving it out. A title
// is emptied only for a phrase: a book can be called "Unknown".
func (m *ParsedMetadata) DropNoAnswers() {
	if personname.IsNoAnswerPhrase(m.Title) {
		m.Title = ""
	}
	for _, f := range []*string{&m.Author, &m.Series, &m.Narrator, &m.Publisher} {
		if personname.IsNoAnswer(*f) {
			*f = ""
		}
	}
}

// logNumericCoercions logs, once, each numeric field of m that the decoder
// coerced or dropped, attributed to source (the filename, where known), then
// clears the record so a cached copy does not log again. A dropped value is
// logged at Info so a model regression is visible in the normal log; an
// accepted numeric string at Debug. Only the field's own raw value is
// logged, never the whole reply.
// parsedLog is the AI parse reply log (internal/logger, the log-injection
// barrier; the raw values are sanitized as well).
var parsedLog = logger.New("ai-parse")

func logNumericCoercions(source string, m *ParsedMetadata) {
	if m == nil || m.numericCoercions == nil {
		return
	}
	for _, c := range *m.numericCoercions {
		if c.Dropped {
			parsedLog.Info("AI parse: dropped a non-numeric value for a numeric field; field left empty: file=%q field=%s raw=%q",
				sanitizeReplyText(source), c.Field, sanitizeReplyText(c.Raw))
		} else {
			parsedLog.Debug("AI parse: accepted a numeric field sent as a string or non-integer literal: file=%q field=%s raw=%q",
				sanitizeReplyText(source), c.Field, sanitizeReplyText(c.Raw))
		}
	}
	m.numericCoercions = nil
}

// AudiobookContext provides rich context for AI parsing beyond just a filename.
type AudiobookContext struct {
	FilePath      string `json:"file_path"`                // Full path including folder hierarchy
	Title         string `json:"title,omitempty"`          // Existing title from DB
	AuthorName    string `json:"author_name,omitempty"`    // Existing author from DB
	Narrator      string `json:"narrator,omitempty"`       // Existing narrator from DB
	FileCount     int    `json:"file_count,omitempty"`     // Number of files in the book
	TotalDuration int    `json:"total_duration,omitempty"` // Total duration in seconds
}

// parseMetadataFromJSON parses a single metadata object from an LLM reply.
//
// This used to be a bare json.Unmarshal into ParsedMetadata, which has the
// batch path's fragility in a worse form: encoding/json ignores unknown keys,
// so a reply wrapped the way the batch prompt asks for -- {"results": [{...}]},
// which the local model has been seen to emit even for one item -- decoded to
// an all-empty ParsedMetadata with NO error, a silent empty parse. `null`
// decoded the same way.
//
// Now: a metadata object is decoded as before; `{}` is still an empty result;
// an object with none of ParsedMetadata's keys is accepted only as a wrapper
// with exactly one key holding one result (an object, or an array of at most
// one element, where an empty array is an empty result, matching the batch
// path). A wrapper key of "error" or "errors" with a non-empty value, such as
// {"error": {"message": "..."}} or {"error": {"title": "Solo"}}, is an error
// report whatever it holds. What any other wrapper holds goes through
// decodeResultElement, so a foreign object such as {"data": {"message": "..."}}
// is an error and not an empty parse, and a key other than "results" must hold
// something metadata-shaped to count as a wrapper at all. Anything else is a
// *ReplyParseError that carries a sanitized excerpt of the reply.
func parseMetadataFromJSON(content string) (*ParsedMetadata, error) {
	m, err := extractSingleMetadata([]byte(content))
	if err != nil {
		return nil, newReplyParseError(err, content)
	}
	return m, nil
}

func extractSingleMetadata(raw []byte) (*ParsedMetadata, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 || raw[0] != '{' {
		return nil, errors.New("response is not a JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	if err := rejectRepeatedKeys(raw); err != nil {
		return nil, fmt.Errorf("the reply object %w", err)
	}

	if len(obj) == 0 || hasParsedMetadataKey(obj) {
		// decodeResultElement, not a bare Unmarshal, so a top-level
		// {"title": null, "error": "x"} is an error here too.
		m, _, err := decodeResultElement(raw)
		if err != nil {
			return nil, fmt.Errorf("the reply object %w", err)
		}
		return m, nil
	}
	// The one-key wrapper below never looks at the key's name, so check it
	// here: {"error": {"title": "Solo"}} is an error report, and "Solo"
	// must not be saved as the book's title.
	if key, ok := errorReportKey(obj); ok {
		return nil, fmt.Errorf("object carries an %q key, so it is an error report", sanitizeReplyText(key))
	}
	if len(obj) != 1 {
		return nil, fmt.Errorf("object has %d keys and none of them is a metadata field", len(obj))
	}

	for key, value := range obj {
		m, isMetadata, err := unwrapSingleResult(value)
		if err != nil {
			return nil, fmt.Errorf("%q %w", sanitizeReplyText(key), err)
		}
		if key != resultsKey && !isMetadata {
			return nil, fmt.Errorf("object's only key %q is not a metadata field and holds no metadata object, so it is not a results wrapper",
				sanitizeReplyText(key))
		}
		if m == nil {
			// {"results": []} or {"results": [null]}: the model found nothing.
			m = &ParsedMetadata{}
		}
		return m, nil
	}
	return nil, errors.New("unreachable: one-key object had no key")
}

// unwrapSingleResult decodes what a single-key wrapper holds in a
// single-result reply: one object, or an array of at most one element. The
// returned error is a phrase meant to follow the key in a message.
func unwrapSingleResult(value json.RawMessage) (*ParsedMetadata, bool, error) {
	inner := bytes.TrimSpace(value)
	switch {
	case len(inner) > 0 && inner[0] == '{':
		m, isMetadata, err := decodeResultElement(inner)
		if err != nil {
			return nil, false, fmt.Errorf("holds an object that %w", err)
		}
		return m, isMetadata, nil
	case len(inner) > 0 && inner[0] == '[':
		var elems []json.RawMessage
		if err := json.Unmarshal(inner, &elems); err != nil {
			return nil, false, fmt.Errorf("holds an invalid array: %w", err)
		}
		switch len(elems) {
		case 0:
			return nil, false, nil
		case 1:
			m, isMetadata, err := decodeResultElement(elems[0])
			if err != nil {
				return nil, false, fmt.Errorf("holds an element that %w", err)
			}
			return m, isMetadata, nil
		default:
			return nil, false, fmt.Errorf("holds %d results where one was asked for", len(elems))
		}
	default:
		return nil, false, errors.New("is not a metadata field and holds neither an object nor an array")
	}
}

// decodeResultElement decodes one result the model returned for one input.
//
//   - JSON null is "no result": nil, and not an error. Observed from
//     qwen2.5:7b-instruct as a placeholder for a filename it could not parse.
//   - {} is an empty result.
//   - An object carrying at least one ParsedMetadata key is decoded. Presence
//     is what counts, not value: the observed replies send every key with null
//     or empty values for "found nothing". Keys match case-insensitively, as
//     encoding/json matches field names. Unrelated extra keys next to them,
//     such as "filename", are ignored.
//   - The numeric fields decode leniently (lenientInt): a value that is not a
//     clean positive integer zeroes that field only instead of failing the
//     element. An object whose ONLY metadata keys hold such dropped values,
//     e.g. {"year": "not available"}, is still an empty result for its slot,
//     but isMetadata is false for it (see below).
//   - An object whose "error" or "errors" key (any case) holds a non-empty
//     value is an error report, even when metadata keys are present too:
//     {"title": null, "error": "rate limited"} would otherwise decode to an
//     all-empty result, and {"title": "Solo", "error": "x"} would save a
//     title the backend itself flagged. An empty value (null, [] or {}) is
//     ignored; see errorReportKey.
//   - An object that repeats a key is an error, whatever the values
//     (rejectRepeatedKeys): encoding/json keeps only the last copy.
//   - Anything else is an error. In particular an object whose keys are all
//     foreign -- {"error": "x"}, {"code": 500, "message": "overloaded"} -- is
//     not a result. encoding/json would decode it to an all-empty
//     ParsedMetadata with no error, the scanner would save that as the book's
//     AI parse and stamp it in the scan cache, and the book would never be
//     sent to the model again.
//
// isMetadata reports whether the element carried a metadata key whose value
// was not a dropped numeric value, which is the only evidence that an
// unfamiliar wrapper key really holds results. A dropped value is not
// evidence: before lenient decoding, {"data": [{"series_number": {}}]} failed
// the decode and was rejected, and it must not become an accepted wrapper
// just because the bad value now zeroes instead of failing.
//
// The returned error is a phrase meant to follow "result N" or "holds an
// element that" in a message.
func decodeResultElement(raw json.RawMessage) (m *ParsedMetadata, isMetadata bool, err error) {
	raw = bytes.TrimSpace(raw)
	if bytes.Equal(raw, []byte("null")) {
		return nil, false, nil
	}
	if len(raw) == 0 || raw[0] != '{' {
		return nil, false, errors.New("is not a JSON object")
	}
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, false, fmt.Errorf("is not a valid JSON object: %w", err)
	}
	if err := rejectRepeatedKeys(raw); err != nil {
		return nil, false, err
	}
	if len(obj) > 0 && !hasParsedMetadataKey(obj) {
		return nil, false, fmt.Errorf("has %d key(s) and none of them is a metadata field", len(obj))
	}
	if key, ok := errorReportKey(obj); ok {
		return nil, false, fmt.Errorf("carries an %q key, so it is an error report and not a result", sanitizeReplyText(key))
	}
	// Lenient on the numeric fields only (see lenientInt): one "year":
	// "not available" zeroes that book's year instead of failing the element
	// and, in the batch path, every other book in the batch with it. A string
	// field holding a non-string still fails, as before.
	metadata, err := decodeParsedMetadataLeniently(raw)
	if err != nil {
		return nil, false, fmt.Errorf("does not decode as metadata: %w", err)
	}
	return metadata, carriesUsableMetadataKey(obj, metadata.numericCoercions), nil
}

// SuggestionRole represents a detected role (author, narrator, or publisher) in an AI suggestion.
type SuggestionRole struct {
	Name     string   `json:"name,omitempty"`
	IDs      []int    `json:"ids,omitempty"`
	Variants []string `json:"variants,omitempty"`
	Reason   string   `json:"reason,omitempty"`
}

// SuggestionRoles contains the structured role decomposition for an AI suggestion.
type SuggestionRoles struct {
	Author    *SuggestionRole `json:"author,omitempty"`
	Narrator  *SuggestionRole `json:"narrator,omitempty"`
	Publisher *SuggestionRole `json:"publisher,omitempty"`
}

// AuthorDedupInput represents a group of potential duplicate authors for AI review.
type AuthorDedupInput struct {
	Index         int      `json:"index"`
	CanonicalName string   `json:"canonical_name"`
	VariantNames  []string `json:"variant_names"`
	BookCount     int      `json:"book_count"`
	SampleTitles  []string `json:"sample_titles"`
}

// AuthorDedupSuggestion represents an AI suggestion for handling a duplicate author group.
type AuthorDedupSuggestion struct {
	GroupIndex    int              `json:"group_index"`
	Action        string           `json:"action"`
	CanonicalName string           `json:"canonical_name"`
	Reason        string           `json:"reason"`
	Confidence    string           `json:"confidence"`
	IsNarrator    []int            `json:"is_narrator,omitempty"`  // Deprecated: use Roles
	IsPublisher   []int            `json:"is_publisher,omitempty"` // Deprecated: use Roles
	Roles         *SuggestionRoles `json:"roles,omitempty"`
}

// AuthorDiscoveryInput represents a single author for AI-driven duplicate discovery (Full mode).
type AuthorDiscoveryInput struct {
	ID           int      `json:"id"`
	Name         string   `json:"name"`
	BookCount    int      `json:"book_count"`
	SampleTitles []string `json:"sample_titles"`
}

// AuthorDiscoverySuggestion represents an AI suggestion from full-discovery mode.
type AuthorDiscoverySuggestion struct {
	AuthorIDs     []int            `json:"author_ids"`
	Action        string           `json:"action"`
	CanonicalName string           `json:"canonical_name"`
	Reason        string           `json:"reason"`
	Confidence    string           `json:"confidence"`
	IsNarrator    []int            `json:"is_narrator,omitempty"`  // Deprecated: use Roles
	IsPublisher   []int            `json:"is_publisher,omitempty"` // Deprecated: use Roles
	Roles         *SuggestionRoles `json:"roles,omitempty"`
}

// DiscoverAuthorDuplicates sends the full list of authors to OpenAI in a single request

// parseBatchMetadataFromJSON parses a ParseBatch reply into exactly `expected`
// entries, one per input filename in input order, nil where the model had
// nothing for that filename.
//
// The caller (scanner.runAIBatchPhase) assigns results[i] to the i-th book, so
// the one thing this must never do is return a list whose positions do not
// line up with the inputs. Every accepted shape below either has exactly
// `expected` entries or has none; anything else is an error.
//
// Accepted shapes, and whether each has been seen from a real backend:
//
//   - {"results": [...]}                -- observed; the shape the prompt asks for.
//     Entries may be null or have null fields (both observed from
//     qwen2.5:7b-instruct); they decode to nil / zero values. Accepted only
//     when "results" is the object's ONLY key: {"results": [], "error": "..."}
//     is an error, not zero results.
//   - {"results": []}                   -- observed, and the cause of the
//     2026-09-12 library.ai-parse aborts. See below.
//   - [...]                             -- bare array; accepted since before
//     this change.
//   - {"<any single key>": [...]}       -- unobserved; a wrapper under a key
//     other than "results". Accepted only when it is the object's ONLY key,
//     so an unrelated array can never be mistaken for the results, and only
//     when at least one element is a metadata object, so {"data": []} or
//     {"data": [{"code": 500}]} is never taken for a results list. A key of
//     "error" or "errors" with a non-empty value is never a wrapper: the
//     JSON:API body {"errors": [{"title": "Too Many Requests"}]} is an error
//     report.
//   - {"title": ..., ...}               -- unobserved; a bare metadata object.
//     Accepted only when the batch had exactly one filename, where position
//     cannot be ambiguous.
//
// In every array shape, and for the bare object, each element must be null,
// {}, or an object carrying at least one ParsedMetadata key and no non-empty
// "error" or "errors" value (decodeResultElement). An element whose keys are
// all foreign, e.g. {"error": "x"}, or one like {"title": "Solo", "error": "x"}
// fails the whole reply, and so does any object, the reply's own included,
// that repeats a key (rejectRepeatedKeys). Every failure is a
// *ReplyParseError.
//
// {"results": []} is ZERO RESULTS, not an error. qwen2.5:7b-instruct returns it
// for inputs that carry no metadata at all ("Disc 1".."Disc 8", "Season 2");
// for the identical 8-disc input it has also returned 8 entries whose fields
// are all null, which this function has always accepted. Both mean "found
// nothing", and both must reach the caller the same way -- each book saved
// unchanged and stamped as attempted. Treating the empty rendering as an error
// did not protect anything: it counted toward the phase's 3-failure abort
// threshold, which exists to detect a dead backend, and one op aborted with
// 74 of 106 books unparsed because three batches of folder names like these
// "failed". An empty list also cannot misassign anything, which is the only
// hazard the count check below exists for.
func parseBatchMetadataFromJSON(content string, expected int) ([]*ParsedMetadata, error) {
	items, err := extractBatchItems([]byte(content), expected)
	if err != nil {
		return nil, newReplyParseError(err, content)
	}

	if len(items) == 0 {
		return make([]*ParsedMetadata, expected), nil
	}
	if len(items) != expected {
		// A short list means the model dropped entries somewhere, and nothing
		// says which: results[2] could belong to filename 5. Positional
		// assignment would silently write one book's title onto another, so
		// this is an error and the batch's books are left for the next scan.
		//
		// Typed (*ResultCountError, under the *ReplyParseError) so the scanner's
		// AI phase can recognise exactly this failure and re-ask with smaller
		// batches: the reply was well-formed, only its length was wrong.
		return nil, newReplyParseError(&ResultCountError{Got: len(items), Expected: expected}, content)
	}
	return items, nil
}

// extractBatchItems finds the results array in a batch reply. See
// parseBatchMetadataFromJSON for which shapes are accepted and why.
func extractBatchItems(raw []byte, expected int) ([]*ParsedMetadata, error) {
	raw = bytes.TrimSpace(raw)
	if len(raw) == 0 {
		return nil, errors.New("empty response")
	}

	switch raw[0] {
	case '[':
		items, _, err := decodeMetadataArray(raw)
		return items, err
	case '{':
	default:
		return nil, errors.New("response is neither a JSON object nor a JSON array")
	}

	var obj map[string]json.RawMessage
	if err := json.Unmarshal(raw, &obj); err != nil {
		return nil, err
	}
	// Before any key is read: {"results": [{...}], "results": []} would
	// otherwise decode to "nothing found" and stamp every book as attempted.
	if err := rejectRepeatedKeys(raw); err != nil {
		return nil, fmt.Errorf("the reply object %w", err)
	}

	if results, ok := obj[resultsKey]; ok {
		if len(obj) != 1 {
			// {"results": [], "error": "context length exceeded"}: the
			// sibling says the list is not an answer. Taking the empty list
			// as "found nothing" would save every book in the batch as
			// parsed-and-empty and stamp it in the scan cache, so none of
			// them would ever be sent to the model again.
			return nil, fmt.Errorf(`"results" is present alongside %d other key(s); only a reply whose sole key is "results" is taken as the results`,
				len(obj)-1)
		}
		if !isJSONArray(results) {
			// {"results": null} and {"results": {...}} are not the shape
			// asked for and neither has been seen; fail rather than guess.
			return nil, errors.New(`"results" is not a JSON array`)
		}
		items, _, err := decodeMetadataArray(results)
		return items, err
	}

	if expected == 1 && hasParsedMetadataKey(obj) {
		// Same element rules as every other shape: a bare object that also
		// carries a non-empty "error" or "errors" value is an error report,
		// not the one result. An empty value (null, [] or {}) is ignored.
		m, _, err := decodeResultElement(raw)
		if err != nil {
			return nil, fmt.Errorf("the reply object %w", err)
		}
		return []*ParsedMetadata{m}, nil
	}

	// The one-key wrapper below takes any key holding metadata objects, so
	// the key's name is checked here. JSON:API and RFC 7807 error bodies
	// look like {"errors": [{"status": "429", "title": "Too Many Requests"}]},
	// and that title must not be saved as a book's title.
	if key, ok := errorReportKey(obj); ok {
		return nil, fmt.Errorf("object carries an %q key, so it is an error report", sanitizeReplyText(key))
	}

	if len(obj) == 1 {
		for key, value := range obj {
			if !isJSONArray(value) {
				return nil, fmt.Errorf(`object's only key %q is not a JSON array and there is no "results" key`,
					sanitizeReplyText(key))
			}
			items, anyMetadata, err := decodeMetadataArray(value)
			if err != nil {
				return nil, err
			}
			// Only "results" is trusted to mean "results" when it holds
			// nothing: {"data": []} or {"data": [null]} carries no evidence
			// that it is a results list, and taking it as one would be the
			// same silent empty parse as an error payload. An empty "error"
			// or "errors" array, e.g. {"errors": []}, also ends up here; null
			// or {} fails the array check above.
			if !anyMetadata {
				return nil, fmt.Errorf(`object's only key %q holds no metadata object, so it is not a results wrapper`,
					sanitizeReplyText(key))
			}
			return items, nil
		}
	}
	return nil, fmt.Errorf(`object has %d keys and no "results" array`, len(obj))
}

// resultsKey is the wrapper key the batch prompt asks the model to use.
const resultsKey = "results"

// decodeMetadataArray decodes a JSON array of results, one per input in
// order, validating every element with decodeResultElement. anyMetadata
// reports whether at least one element carried a metadata key.
func decodeMetadataArray(raw []byte) (items []*ParsedMetadata, anyMetadata bool, err error) {
	var elems []json.RawMessage
	if err := json.Unmarshal(raw, &elems); err != nil {
		return nil, false, err
	}
	items = make([]*ParsedMetadata, len(elems))
	for i, elem := range elems {
		m, isMetadata, err := decodeResultElement(elem)
		if err != nil {
			return nil, false, fmt.Errorf("result %d %w", i, err)
		}
		items[i] = m
		anyMetadata = anyMetadata || isMetadata
	}
	return items, anyMetadata, nil
}

func isJSONArray(raw json.RawMessage) bool {
	trimmed := bytes.TrimSpace(raw)
	return len(trimmed) > 0 && trimmed[0] == '['
}

// parsedMetadataKeys are the JSON keys of ParsedMetadata. An object carrying
// any of them is a metadata object; one carrying none of them is something
// else (a wrapper, an error payload) and must not be decoded as metadata,
// because encoding/json ignores unknown keys and would return an all-empty
// ParsedMetadata with no error.
var parsedMetadataKeys = []string{"title", "author", "series", "series_number", "narrator", "publisher", "year", "confidence"}

// hasParsedMetadataKey matches keys case-insensitively because encoding/json
// does: {"Title": "Capital"} decodes into ParsedMetadata.Title, so an exact
// match here would reject a reply the decoder reads correctly.
func hasParsedMetadataKey(obj map[string]json.RawMessage) bool {
	for key := range obj {
		for _, k := range parsedMetadataKeys {
			if strings.EqualFold(key, k) {
				return true
			}
		}
	}
	return false
}

// errorReportKeys mark an object as an error report from the backend or the
// model rather than a result, whatever else it carries, when they hold a
// non-empty value.
var errorReportKeys = []string{"error", "errors"}

// errorReportKey returns the first key of obj that is "error" or "errors" in
// any case and holds a non-empty value. An empty value (null, [] or {}) says
// there is no error, so {"title": "Solo", "error": null} is a result. Any
// other value is an error report, "" included.
//
// Every caller runs rejectRepeatedKeys on the same object first, so obj holds
// at most one "error" and one "errors", each in one spelling, and the value
// read here is the only one the reply sent: {"title": "Solo", "error": "x",
// "error": null} never reaches this function.
//
// An object whose only key is an empty "error" is not accepted either: it has
// no metadata key, so it falls to the wrapper rules, which reject it.
func errorReportKey(obj map[string]json.RawMessage) (string, bool) {
	for key, value := range obj {
		if isErrorReportKeyName(key) && !errorValueIsEmpty(value) {
			return key, true
		}
	}
	return "", false
}

// isErrorReportKeyName reports whether key is "error" or "errors" in any case.
func isErrorReportKeyName(key string) bool {
	for _, k := range errorReportKeys {
		if strings.EqualFold(key, k) {
			return true
		}
	}
	return false
}

// rejectRepeatedKeys fails when the JSON object raw has a key more than once.
// encoding/json keeps only the last copy of a repeated key, so for
// {"results": [{"title": "A"}], "results": []}, {"title": "A", "title": "B"}
// or {"title": "Solo", "error": "x", "error": null}, which copy the parser
// sees would depend on key order. A reply that says two things is not an
// answer, so it is an error whatever the values are.
//
// The keys the parser acts on (results, error, errors and the metadata keys)
// repeat when they match ignoring case: {"title": "A", "Title": "B"} decodes
// either copy into Title. Any other key repeats only when it is spelled the
// same, which also covers a one-key wrapper such as {"books": [...],
// "books": []}; two spellings of an ignored key both survive decoding and do
// no harm.
//
// It walks every key of the object once, and fails closed: an object it
// cannot walk is an error. The returned error is a phrase meant to follow a
// subject such as "result 0" or "the reply object".
func rejectRepeatedKeys(raw []byte) error {
	unreadable := errors.New("could not be read to check for repeated keys")
	dec := json.NewDecoder(bytes.NewReader(raw))
	if tok, err := dec.Token(); err != nil || tok != json.Delim('{') {
		return unreadable
	}
	seen := make(map[string]bool)
	for dec.More() {
		tok, err := dec.Token()
		if err != nil {
			return unreadable
		}
		key, ok := tok.(string)
		if !ok {
			return unreadable
		}
		var value json.RawMessage
		if err := dec.Decode(&value); err != nil {
			return unreadable
		}
		name := canonicalReplyKey(key)
		if seen[name] {
			return fmt.Errorf("has the key %q more than once, so which copy counts would depend on key order",
				sanitizeReplyText(key))
		}
		seen[name] = true
	}
	return nil
}

// canonicalReplyKey maps a key the parser acts on to one spelling, whatever
// its case, and returns any other key unchanged.
func canonicalReplyKey(key string) string {
	for _, keys := range [][]string{parsedMetadataKeys, errorReportKeys, {resultsKey}} {
		for _, k := range keys {
			if strings.EqualFold(key, k) {
				return k
			}
		}
	}
	return key
}

// errorValueIsEmpty reports whether an error key's value is null, [] or {}.
// A value that does not decode counts as non-empty.
func errorValueIsEmpty(value json.RawMessage) bool {
	var v any
	if err := json.Unmarshal(value, &v); err != nil {
		return false
	}
	switch v := v.(type) {
	case nil:
		return true
	case []any:
		return len(v) == 0
	case map[string]any:
		return len(v) == 0
	}
	return false
}

// maxResponseExcerptBytes bounds how much of an unparseable LLM reply is copied
// into an error. The error lands in the library.ai-parse operation record
// (AIBatchFailure.Err), and that store's growth is a measured production
// problem, so the excerpt is enough to recognise the shape, not the whole
// reply.
const maxResponseExcerptBytes = 300

// ReplyParseError reports a reply from the model that could not be turned into
// metadata: the provider answered, and what it said was not a usable result.
//
// It exists so that callers classify the failure by TYPE and never by text.
// Error() includes Excerpt, up to maxResponseExcerptBytes of model-written
// text, because the operation log needs it to diagnose the next bad reply. That
// makes the message unsafe to string-match: a filename echoed into a malformed
// reply can contain "permission_error" or "invalid_api_key", and
// internal/scanner's isPermanentAIFailure used to abort the whole AI phase on
// such a substring. A reply we could not decode is by definition not an auth
// or quota failure from the provider, so that classifier never reads the text
// of a *ReplyParseError, and a reply error on its own is never permanent. A
// *PermanentError joined or wrapped next to one still is.
type ReplyParseError struct {
	// Err says what was wrong with the reply. Its message can quote
	// model-written JSON keys, sanitized the same way as Excerpt.
	Err error
	// Excerpt is a truncated, log-safe copy of the reply (responseExcerpt).
	Excerpt string
}

func (e *ReplyParseError) Error() string {
	return fmt.Sprintf("failed to parse OpenAI response: %v; response: %s", e.Err, e.Excerpt)
}

func (e *ReplyParseError) Unwrap() error {
	return e.Err
}

// ResultCountError is a batch reply that decoded cleanly but carried a
// different number of results than filenames were sent. Results are matched to
// filenames by position, so the whole reply is unusable -- but unlike every
// other reply failure, the same filenames asked in smaller groups usually
// succeed (qwen2.5:7b-instruct collapses some 6-8 filename batches into one
// object). internal/scanner's AI phase splits on this type and on nothing else.
//
// It is always returned WRAPPED in a *ReplyParseError, never on its own: the
// scanner's permanent-failure classifier refuses to read the text of anything
// under a *ReplyParseError, and making this the outer type would put
// model-written text back in front of it. Error() carries no excerpt for the
// same reason; the wrapping ReplyParseError adds it.
type ResultCountError struct {
	Got      int
	Expected int
}

func (e *ResultCountError) Error() string {
	return fmt.Sprintf("got %d result(s) for %d filename(s), and results are matched to filenames by position",
		e.Got, e.Expected)
}

func newReplyParseError(err error, content string) *ReplyParseError {
	return &ReplyParseError{Err: err, Excerpt: responseExcerpt(content)}
}

// responseExcerpt returns a truncated, log-safe copy of an LLM reply for use in
// an error message, so the next parse failure can be diagnosed from the
// operation log instead of by reproducing it against the backend.
func responseExcerpt(content string) string {
	s := strings.TrimSpace(content)
	if len(s) > maxResponseExcerptBytes {
		cut := maxResponseExcerptBytes
		for cut > 0 && !utf8.RuneStart(s[cut]) {
			cut--
		}
		s = fmt.Sprintf("%s... (%d bytes total)", s[:cut], len(s))
	}
	return sanitizeReplyText(s)
}

// sanitizeReplyText makes model-written text safe to put in a log line or an
// operation record. logger.SanitizeLogValue escapes C0 controls and DEL only;
// on top of that this escapes the characters that rearrange or break a line
// without being C0: the Unicode format characters (category Cf, which includes
// the bidi embeddings and overrides U+202A-U+202E and the isolates
// U+2066-U+2069, plus zero-width characters) and the line and paragraph
// separators U+2028 and U+2029 (categories Zl/Zp, not Cf). The shared
// sanitizer is deliberately left alone; this is local to model output.
func sanitizeReplyText(s string) string {
	s = logger.SanitizeLogValue(s)
	if !strings.ContainsFunc(s, isInvisibleReplyRune) {
		return s
	}
	var b strings.Builder
	b.Grow(len(s) + 8)
	for _, r := range s {
		switch {
		case !isInvisibleReplyRune(r):
			b.WriteRune(r)
		case r > 0xFFFF:
			fmt.Fprintf(&b, `\U%08x`, r)
		default:
			fmt.Fprintf(&b, `\u%04x`, r)
		}
	}
	return b.String()
}

func isInvisibleReplyRune(r rune) bool {
	return unicode.Is(unicode.Cf, r) || r == '\u2028' || r == '\u2029'
}

// Facts is the audiobook parse's prompt input for this context.
func (c AudiobookContext) Facts() aiprompts.AudiobookFacts {
	return aiprompts.AudiobookFacts{
		FilePath: c.FilePath, Title: c.Title, AuthorName: c.AuthorName, Narrator: c.Narrator,
		FileCount: c.FileCount, TotalDuration: c.TotalDuration,
	}
}

// DecodeParsedMetadata decodes a one-book parse reply exactly as ParseFilename,
// ParseAudiobook and ParseCoverArt do (lenient numeric fields, wrapper and
// error-report rules), logging any numeric coercion against source. A reply it
// cannot use is a *ReplyParseError.
func DecodeParsedMetadata(source, content string) (*ParsedMetadata, error) {
	m, err := parseMetadataFromJSON(content)
	if err != nil {
		return nil, err
	}
	logNumericCoercions(source, m)
	return m, nil
}

// DecodeParsedBatch decodes a batch parse reply exactly as ParseBatch does:
// exactly len(sources) results, matched by position, or a *ReplyParseError
// (wrapping a *ResultCountError when the count is wrong).
func DecodeParsedBatch(sources []string, content string) ([]*ParsedMetadata, error) {
	results, err := parseBatchMetadataFromJSON(content, len(sources))
	if err != nil {
		return nil, err
	}
	for i, m := range results {
		logNumericCoercions(sources[i], m)
	}
	return results, nil
}

// NewReplyParseError is the error of a reply that answered but could not be
// used: err says why, and content is the reply, kept as a sanitized excerpt.
func NewReplyParseError(err error, content string) *ReplyParseError {
	return newReplyParseError(err, content)
}

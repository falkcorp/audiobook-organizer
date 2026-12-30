// file: internal/audiobooks/search_refusal.go
// guid: 6f983ae1-058d-45dc-af65-5de79e53aa82

package audiobooks

import (
	"errors"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	"github.com/falkcorp/audiobook-organizer/internal/querygrammar"
	"github.com/falkcorp/audiobook-organizer/internal/search"
)

// SearchRefusal is what to tell the person whose search was refused as
// written, or "" when err is no such refusal. busy means the same search may
// work in a moment.
func SearchRefusal(err error) (reason string, busy bool) {
	// A per-user or tag: term the search cannot evaluate as written.
	if search.IsQueryTermError(err) {
		return "invalid search: " + search.QueryTermReason(err), false
	}
	// A search the full-text index refused as too broad (a short prefix or a
	// leading wildcard over a large field): the person narrows it; it is never
	// a 5xx or a fallback that would run the same scan (searchindex.Dispose).
	if searchindex.Dispose(err) == searchindex.Narrow {
		return searchindex.NarrowMessage, false
	}
	if slow, ok := errors.AsType[*querygrammar.TooSlowError](err); ok {
		return slow.Error(), false
	}
	if inexact, ok := errors.AsType[*querygrammar.InexactError](err); ok {
		return inexact.Error(), false
	}
	if b, ok := errors.AsType[*querygrammar.BusyError](err); ok {
		return b.Error(), true
	}
	return "", false
}

// SearchNamesFilterField reports the first field in a search query that the
// library filter layer knows but the search index cannot answer: inside a
// search it would match nothing (and, negated, everything). A query that does
// not parse is left to the search path's own fallback.
func SearchNamesFilterField(q string) (string, bool) {
	if strings.TrimSpace(q) == "" || !strings.Contains(q, ":") {
		return "", false
	}
	ast, err := search.ParseQuery(q)
	if err != nil {
		return "", false
	}
	for _, f := range search.FieldNames(ast) {
		if FieldIsKnown(f) && !search.IsIndexedField(f) {
			return f, true
		}
	}
	return "", false
}

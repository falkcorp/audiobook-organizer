// file: internal/util/genres.go
// guid: 085fff8e-c77a-44d6-b8e8-398a01c392bc

package util

import "strings"

// GenreSeparator joins a list of genres into Book.Genre. A semicolon, not a
// comma: Audible's top-level categories carry commas of their own
// ("Mystery, Thriller & Suspense"), so a comma-joined list could not be read
// back.
const GenreSeparator = "; "

// commaGenres are single genres that contain a comma. A legacy Book.Genre
// value (file tags, Google Books) is a comma list, so a value holding one of
// these alone would otherwise be cut in two by SplitGenres.
var commaGenres = map[string]bool{
	"mystery, thriller & suspense": true,
}

// JoinGenres is the Book.Genre value for a list of genres: trimmed, empty
// and repeated (case-insensitive) entries dropped, order kept, joined with
// GenreSeparator.
func JoinGenres(genres []string) string {
	seen := map[string]bool{}
	var out []string
	for _, g := range genres {
		g = strings.TrimSpace(g)
		if g == "" || seen[strings.ToLower(g)] {
			continue
		}
		seen[strings.ToLower(g)] = true
		out = append(out, g)
	}
	return strings.Join(out, GenreSeparator)
}

// SplitGenres reads a Book.Genre value back into its genres. A value with a
// semicolon is a JoinGenres list and splits on semicolons only. Any other
// value is a legacy comma list ("Fantasy, Adventure") and splits on commas,
// except a value that is exactly one of the known comma-carrying genres.
// Entries are trimmed and empty ones dropped; the result is never nil.
func SplitGenres(raw string) []string {
	out := []string{}
	raw = strings.TrimSpace(raw)
	if raw == "" {
		return out
	}
	sep := ","
	switch {
	case strings.Contains(raw, ";"):
		sep = ";"
	case commaGenres[strings.ToLower(raw)]:
		return append(out, raw)
	}
	for part := range strings.SplitSeq(raw, sep) {
		if part = strings.TrimSpace(part); part != "" {
			out = append(out, part)
		}
	}
	return out
}

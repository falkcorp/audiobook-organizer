// file: internal/handsoff/handsoff.go
// version: 1.0.0
// guid: 7e1c4a92-3b58-4f06-a9d7-5c2e80b6f413
// last-edited: 2026-12-04

// Package handsoff is the owner's two hands-off rules for a book, as pure
// functions over the values a book carries, so every writer that must honour
// them asks one place:
//
//   - owner-manual: Doctor Who, Big Finish and Torchwood books are never
//     touched by a bulk or derived write; the owner applies them by hand
//     (author and narrator are often swapped there). What names those
//     libraries is decided in internal/franchise; this package only decides
//     which fields of a book are read, and in what order.
//   - iTunes: a book with a file under books/itunes/** (the live iTunes
//     library) is hands-off unless the caller has the owner's opt-in.
//
// The maintenance repairs guard (internal/repairs GuardBookTitle,
// GuardBookCredits and the path check, which maintenance.credits-backfill
// runs) and the store's CreateBook (the derived author credit,
// internal/books/store/create_book_credits.go) both call these functions, so
// "the same exclusions as the credits backfill" is one definition, not two
// copies. The repairs guard adds what only a stored book has: symlink
// resolution, book_file rows, transcribed fields and franchise tags.
//
// Layer 0: it imports only internal/franchise and internal/pathutil.
package handsoff

import (
	"github.com/falkcorp/audiobook-organizer/internal/franchise"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
)

// Fields of a book the owner-manual rule reads. A zero field is not read.
type Fields struct {
	// Paths are the book's file paths (Book.FilePath and each book_file row).
	Paths []string
	// SeriesName is the name of the book's series row.
	SeriesName string
	Title      string
	Publisher  string
	// Authors and Narrators are every credited name, flat fields included.
	Authors   []string
	Narrators []string
}

// Names the field that tripped ManualOnly, for a report line.
const (
	FieldPath      = "path"
	FieldSeries    = "series"
	FieldTitle     = "title"
	FieldPublisher = "publisher"
	FieldAuthor    = "author"
	FieldNarrator  = "narrator"
)

// ManualOnlyPath reports whether a path or series name names an owner-manual
// library. One value per argument; "" never matches.
func ManualOnlyPath(path, seriesName string) bool {
	return franchise.Matches(path) || franchise.Matches(seriesName)
}

// ManualOnlyTitle reports whether a title names one: "Doctor Who" anywhere
// except the prose shape "The Doctor Who Fooled the World", the studio in
// full, Torchwood leading or as a separated tag, and the census range terms
// (franchise.MatchTitle).
func ManualOnlyTitle(title string) bool {
	_, ok := franchise.MatchTitle(title)
	return ok
}

// ManualOnlyCredit reports whether one credit value (publisher, author or
// narrator) names an owner-manual library.
func ManualOnlyCredit(v string) bool {
	return v != "" && franchise.Matches(v)
}

// ManualOnly reports which field of f first names an owner-manual library, in
// the order path, series, title, publisher, author, narrator; ok is false when
// none does. value is the text that matched.
func ManualOnly(f Fields) (field, value string, ok bool) {
	for _, p := range f.Paths {
		if ManualOnlyPath(p, "") {
			return FieldPath, p, true
		}
	}
	if ManualOnlyPath("", f.SeriesName) {
		return FieldSeries, f.SeriesName, true
	}
	if ManualOnlyTitle(f.Title) {
		return FieldTitle, f.Title, true
	}
	if ManualOnlyCredit(f.Publisher) {
		return FieldPublisher, f.Publisher, true
	}
	for _, a := range f.Authors {
		if ManualOnlyCredit(a) {
			return FieldAuthor, a, true
		}
	}
	for _, n := range f.Narrators {
		if ManualOnlyCredit(n) {
			return FieldNarrator, n, true
		}
	}
	return "", "", false
}

// ITunesPath reports whether p is under the live iTunes library's frozen tree,
// books/itunes/** (pathutil.UnderFrozenITunesTree, the rule every iTunes-aware
// guard shares). The test is lexical: a symlink that leads there is not seen.
func ITunesPath(p string) bool { return pathutil.UnderFrozenITunesTree(p) }

// AnyITunesPath reports whether any of paths is ITunesPath.
func AnyITunesPath(paths []string) bool {
	for _, p := range paths {
		if ITunesPath(p) {
			return true
		}
	}
	return false
}

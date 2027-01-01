// file: internal/util/normalize.go
// guid: a3f7e2d1-9b4c-4e8a-b6f0-2c5d7a1e3f9b

// Package util provides shared string normalization helpers.
package util

import (
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"
)

// NormalizeTitle trims whitespace and lowercases a title for comparison.
func NormalizeTitle(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// SameTitleText reports whether two titles hold the same words and numbers in
// the same order: case, accents, apostrophes, punctuation and "&" for "and" are
// spelling. Nothing is dropped, so a subtitle, a volume number or an edition
// word on one side makes the titles differ, and "1.5" is neither "15" nor
// "1-5". Two titles without a letter or digit are the same only when
// NormalizeTitle says so.
func SameTitleText(a, b string) bool {
	if NormalizeTitle(a) == NormalizeTitle(b) {
		return true
	}
	ka := titleText(a)
	return ka != "" && ka == titleText(b)
}

func titleText(s string) string {
	runes := []rune(norm.NFD.String(strings.ToLower(norm.NFKC.String(s))))
	digitAt := func(i int) bool { return i >= 0 && i < len(runes) && unicode.IsDigit(runes[i]) }
	var b strings.Builder
	for i, r := range runes {
		switch {
		case unicode.IsLetter(r), unicode.IsNumber(r):
			b.WriteRune(r)
		case unicode.Is(unicode.Mn, r), r == '\'', r == '\u2018', r == '\u2019', r == '`':
		case r == '&':
			b.WriteString(" and ")
		case (r == '.' || r == '-') && digitAt(i-1) && digitAt(i+1):
			b.WriteRune(r)
		default:
			b.WriteByte(' ')
		}
	}
	return strings.Join(strings.Fields(b.String()), " ")
}

// NormalizeAuthor trims whitespace, collapses internal whitespace runs, and
// lowercases an author name for comparison.
//
// It is the key of the Pebble name indexes author:name:, author_alias:name:,
// narrator_name: and series:name:, so "Raymond  L.  Weil" and "Raymond L. Weil"
// resolve to one row. Every whitespace rune unicode.IsSpace recognizes (tab,
// newline, NBSP, U+2000..U+200A, U+3000, ...) collapses to one ASCII space.
//
// Index entries written before 2026-09-12 are keyed by NormalizeAuthorLegacy,
// which did not collapse; the store's lookups fall back to that key, and its
// index deletes check ownership, because the two forms now overlap.
func NormalizeAuthor(s string) string {
	return CollapseSpaces(strings.ToLower(s))
}

// NormalizeAuthorLegacy is the author-name normalization used before
// 2026-09-12: trim and lowercase, with internal whitespace left as it was.
//
// It exists ONLY so index entries written under the old key stay reachable
// (read-compat in internal/books/store/pebble_store_name_index.go). Do not use it
// for anything new. It goes away with the re-key of the legacy index entries,
// which is deliberately deferred until maintenance.author-whitespace-collision-report
// has been reviewed.
func NormalizeAuthorLegacy(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// NormalizeString trims whitespace and lowercases any generic string.
func NormalizeString(s string) string {
	return strings.ToLower(strings.TrimSpace(s))
}

// CollapseSpaces replaces runs of whitespace with a single space and trims.
func CollapseSpaces(s string) string {
	var b strings.Builder
	prevSpace := false
	for _, r := range strings.TrimSpace(s) {
		if unicode.IsSpace(r) {
			if !prevSpace {
				b.WriteRune(' ')
			}
			prevSpace = true
		} else {
			b.WriteRune(r)
			prevSpace = false
		}
	}
	return b.String()
}

// FoldKey is the one name-matching key for people: case, diacritics,
// punctuation and spacing all folded away, so "J.N. Chaney" and "J. N. Chaney",
// "Bryce OConnor" and "Bryce O'Connor", "Emma Törzs" and "Emma Torzs",
// "Ursula K. Le Guin" and "Ursula K. LeGuin", "Michael-Scott Earle" and
// "Michael Scott Earle" are one key. NormalizeAuthor (the name indexes' key)
// folds only case and whitespace, so either alone mints a near-duplicate row.
//
// The output holds letters and digits only, so it never contains ':' or any
// other separator, and is empty for a name with no letter or digit.
//
// It lives here, in the leaf package, so internal/books/store can key an index by
// it without importing internal/authorjunk (a domain-layer package).
// authorjunk.FoldKey delegates to this function.
func FoldKey(name string) string {
	var b strings.Builder
	for _, r := range norm.NFD.String(name) {
		switch {
		case unicode.Is(unicode.Mn, r):
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
		}
	}
	return b.String()
}

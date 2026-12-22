// file: internal/dedup/author_names_to_fix.go
// guid: 47f1515a-6a1b-45b7-9972-488c8067150b

package dedup

import (
	"cmp"
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/runes"
	"golang.org/x/text/transform"
	"golang.org/x/text/unicode/norm"

	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// Why an author record's name is not one person's name.
const (
	NameCombined   = "combined"
	NameRole       = "role"
	NameNotAPerson = "not_a_person"
)

// NameToFix is an author record that must be split, relinked or renamed before it
// can be compared with other authors.
type NameToFix struct {
	Author    database.Author `json:"author"`
	BookCount int             `json:"book_count"`
	Reason    string          `json:"reason"`
}

// NamesToFix lists the records that FindDuplicateAuthors keeps out of every group
// of people, and are on a book, most books first. works holds the records that are
// other books' titles or series (WorkNamedAuthors). The Repairs lane's author
// fixers repair them.
func NamesToFix(authors []database.Author, works map[int]bool, bookCountFn func(int) int) []NameToFix {
	exists := knownAuthorNames(authors)
	var out []NameToFix
	for _, a := range authors {
		reason, _ := nameProblem(a.Name, exists)
		if works[a.ID] {
			reason = NameNotAPerson
		}
		if reason == "" {
			continue
		}
		if n := bookCountFn(a.ID); n > 0 {
			out = append(out, NameToFix{Author: a, BookCount: n, Reason: reason})
		}
	}
	slices.SortFunc(out, func(x, y NameToFix) int {
		return cmp.Or(cmp.Compare(y.BookCount, x.BookCount), cmp.Compare(x.Author.ID, y.Author.ID))
	})
	return out
}

// nameProblem says why name is not one person's name, "" when it may be, and the
// people a combined name lists. Besides lists and names carrying a contributor role
// ("Jane Doe (Translator)") it refuses dirty names, part and track markers
// ("Charles Dickens CD2", "Book 2 (Unabridged)") and what the junk-author
// classifier says is a title, tagline, series or studio (owner 2026-12-21, "these
// are not authors").
func nameProblem(name string, exists func(string) bool) (string, []string) {
	if split := SplitCompositeAuthorName(name); len(split) > 1 {
		return NameCombined, split
	}
	if _, role := metadata.ClassifyContributor(name); role != metadata.RoleAuthor {
		return NameRole, nil
	}
	if IsDirtyAuthorName(name) || personname.HasPartTrackMarker(name) || personname.IsLoneMarkerPhrase(name) || authorjunk.ClassifyName(name).Junk() {
		return NameNotAPerson, nil
	}
	if exists != nil && authorcredit.LooksCombined(name, exists) {
		return NameCombined, authorcredit.LooseParts(name)
	}
	if exists != nil && listsAPenName(name, exists) {
		return NameCombined, authorcredit.LooseParts(name)
	}
	if commas := strings.Split(name, ","); isMultiAuthorString(name) || (len(commas) == 3 && !authorcredit.IsNameSuffix(commas[2])) {
		return NameCombined, nil
	}
	return "", nil
}

// listsAPenName reports whether name is a comma list with a one-word pen name in
// it: "Jae, Alison Grey". "Roiphe, Anne" has the same shape, so the first word must be an author of the library and the rest
// a full name of its own ("King, Stephen" and "Martin, George R. R." are not).
func listsAPenName(name string, exists func(string) bool) bool {
	first, rest, ok := strings.Cut(name, ",")
	if !ok || strings.Contains(rest, ",") || !authorcredit.IsSingleWord(strings.TrimSpace(first)) || !exists(first) {
		return false
	}
	full := 0
	for _, w := range strings.Fields(rest) {
		if len([]rune(strings.Trim(w, "."))) > 1 {
			full++
		}
	}
	return full > 1
}

// knownAuthorNames reports whether a name is one of authors, by util.FoldKey.
func knownAuthorNames(authors []database.Author) func(string) bool {
	known := make(map[string]bool, len(authors))
	for _, a := range authors {
		known[util.FoldKey(a.Name)] = true
	}
	return func(name string) bool {
		k := util.FoldKey(name)
		return k != "" && known[k]
	}
}

// decoratedNameRe matches what a tagger put around a name: a leading "+", "-" or
// sorting "zz" (lower case, so ZZ Packer keeps her name), or a parenthetical.
var decoratedNameRe = regexp.MustCompile(`^\s*[+\-]|^\s*zz+[\s_\-]*\p{Lu}|\(`)

// foldDiacritics drops combining marks: "Éric" is "Eric".
func foldDiacritics(name string) string {
	// transform.Chain keeps state, so each call builds its own.
	out, _, err := transform.String(transform.Chain(norm.NFD, runes.Remove(runes.In(unicode.Mn)), norm.NFC), name)
	if err != nil {
		return name
	}
	return out
}

// spaceInitials writes run-together initials apart: "JN Chaney" is "J. N. Chaney",
// "George RR Martin" is "George R. R. Martin". Only two or three capitals before
// the surname count, and only in a name that also has lower-case letters: in
// "ED MCDONALD" the capitals say nothing.
func spaceInitials(name string) string {
	if strings.ToUpper(name) == name {
		return name
	}
	words := strings.Fields(name)
	surnameFirst := len(words) > 1 && strings.HasSuffix(words[0], ",")
	for i, w := range words {
		if len(w) < 2 || len(w) > 3 || strings.IndexFunc(w, func(r rune) bool { return r < 'A' || r > 'Z' }) >= 0 {
			continue
		}
		if (surnameFirst && i > 0) || (!surnameFirst && i < len(words)-1) {
			words[i] = strings.Join(strings.Split(w, ""), ". ") + "."
		}
	}
	return strings.Join(words, " ")
}

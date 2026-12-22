// file: internal/util/narrator_credit.go
// guid: 103b5e2d-c894-4e2f-b95d-6b796e77762e

package util

import (
	"regexp"
	"strings"
	"unicode"
)

// NarratorCreditVerdict says what CleanNarratorCredit made of a credit.
type NarratorCreditVerdict int

const (
	// NarratorCreditPeople: the returned names are the narrators.
	NarratorCreditPeople NarratorCreditVerdict = iota
	// NarratorCreditEmpty: nothing usable was left (blank, or only role pieces).
	NarratorCreditEmpty
	// NarratorCreditJunk: the credit is not a list of people (a URL). Leave it
	// alone and surface it for review.
	NarratorCreditJunk
	// NarratorCreditAllAuthors: every person in the credit is one of the
	// book's authors. That is either a real self-read or an author mis-tagged
	// as narrator, and the text cannot tell which, so leave it alone and
	// surface it for review.
	NarratorCreditAllAuthors
)

// narratorRoleSuffix matches a piece that names someone in a role other than
// narrator: "Andrew Schmitt - translator", "Stephen Fry - introductions",
// "Zachary Lorang -translated by", "Bryan Schmidt (editor)".
var narratorRoleSuffix = regexp.MustCompile(`(?i)(\s-\s*|\s*-\s+|\s*\()\s*(eds?\.|(?:translator|translated by|translation|editor|edited by|introductions?|introduced by|foreword|afterword|illustrator|adapted by|adaptation)\b)`)

// narratorRolePrefix matches "Translated by X", "Introduction by X",
// "translator: X".
var narratorRolePrefix = regexp.MustCompile(`(?i)^((translated|edited|introduction|introduced|foreword|afterword|adapted)\s+by\b|(translator|editor)\s*:)`)

// narratorByPrefix is the narrator role written before a name: "By:", "Read by",
// "Performed by", "Performer :", "with performances by", "with".
var narratorByPrefix = regexp.MustCompile(`(?i)^((read|narrated|performed|(with\s+)?performances?)\s+by|performer|with|by)\s*:?\s+`)

// narratorSelfSuffix is the narrator role, or the character read, written after
// the name: "Ray Porter (Narrator)", "Ray Porter, narrator", "Ray Porter - read
// by narrator", "Khaya Fraites as May". The field already says as much, so it is
// stripped and the person kept.
var narratorSelfSuffix = regexp.MustCompile(`(?i)(\s*\(\s*(narrator|reader)\s*\)|\s+[-–]\s*(read\s+by\s+)?(narrator|reader)|\s*,\s*narrator|\s+as\s+\S.*)\s*$`)

// narratorCreditJoin is a phrase that joins two people in one credit: "A. With
// performances by: B", "A. Also with: B".
var narratorCreditJoin = regexp.MustCompile(`(?i)[.,;]?\s+(also\s+with\s*:?|with\s+(additional\s+)?performances?\s+by\s*:?)\s+`)

// narratorCreditSentence is a second sentence naming another role: "A.
// Translated by B."
var narratorCreditSentence = regexp.MustCompile(`(?i)\.\s+((translated|edited|introduced|adapted)\s+by\s)`)

// normalizeNarratorCredit rewrites the joins only a narrator credit uses into
// the separators SplitCreditNames knows, and drops invisible format characters
// (a left-to-right mark after a comma is part of no name).
func normalizeNarratorCredit(credit string) string {
	credit = strings.Map(func(r rune) rune {
		if unicode.Is(unicode.Cf, r) {
			return -1
		}
		return r
	}, credit)
	credit = narratorCreditJoin.ReplaceAllString(credit, " & ")
	credit = narratorCreditSentence.ReplaceAllString(credit, " & $1")
	return strings.TrimSpace(credit)
}

// CleanNarratorCredit turns a narrator credit into the people who narrate.
//
// Providers and tags put more than narrators in this field. On 2026-09-23 the
// joined narrator entries in production included author+narrator pairs
// ("Adrian Tchaikovsky, Ben Allen"), authors only ("Craig Martelle, Michael
// Anderle"), translators and editors with a role suffix, a leading "By:", and
// a URL. Rules, in order (owner decision 2026-09-23):
//
//   - A URL-like credit is junk: returned as NarratorCreditJunk, unsplit.
//   - The credit is split with SplitCreditNames ("Surname, Given" stays whole).
//   - A leading "By:" / "Read by" and a trailing "(Narrator)" / "as <character>"
//     are stripped from a piece.
//   - A piece naming a non-narrator role ("- translator", "(editor)",
//     "Introduction by ...") is dropped.
//   - A piece matching one of bookAuthors (NormalizeAuthor equality) is
//     dropped, but only when at least one non-author piece remains. If every
//     piece is an author the verdict is NarratorCreditAllAuthors and nothing
//     is returned.
func CleanNarratorCredit(credit string, bookAuthors []string) ([]string, NarratorCreditVerdict) {
	credit = strings.TrimSpace(credit)
	if credit == "" {
		return nil, NarratorCreditEmpty
	}
	lower := strings.ToLower(credit)
	if strings.Contains(lower, "://") || strings.HasPrefix(lower, "www.") || strings.Contains(lower, " www.") {
		return nil, NarratorCreditJunk
	}
	authors := make(map[string]bool, len(bookAuthors))
	for _, a := range bookAuthors {
		if n := NormalizeAuthor(a); n != "" {
			authors[n] = true
		}
	}
	var people, nonAuthors []string
	seen := make(map[string]bool)
	for _, piece := range SplitCreditNames(normalizeNarratorCredit(credit)) {
		piece, _, ok := NarratorCreditPiecePerson(piece)
		if !ok {
			continue
		}
		norm := NormalizeAuthor(piece)
		if seen[norm] {
			continue
		}
		seen[norm] = true
		people = append(people, piece)
		if !authors[norm] {
			nonAuthors = append(nonAuthors, piece)
		}
	}
	if len(people) == 0 {
		return nil, NarratorCreditEmpty
	}
	if len(nonAuthors) == 0 && len(authors) > 0 {
		return nil, NarratorCreditAllAuthors
	}
	return nonAuthors, NarratorCreditPeople
}

// NarratorCreditPiecePerson reads one credit piece, as SplitCreditNames cuts it,
// the way CleanNarratorCredit does: a leading "By:" / "Read by" and a trailing
// "(Narrator)" or "as <character>" are stripped, and a piece that names a non-narrator role ("- translator", "Introduction by ...")
// or is empty is no narrator (ok is false). person is the stripped, trimmed
// text; offset is its byte offset inside piece, so a caller that edits the
// person in place edits exactly the text the cleaner takes as the name.
func NarratorCreditPiecePerson(piece string) (person string, offset int, ok bool) {
	trimmed := strings.TrimLeftFunc(piece, unicode.IsSpace)
	offset = len(piece) - len(trimmed)
	if loc := narratorByPrefix.FindStringIndex(trimmed); loc != nil {
		offset += loc[1]
		trimmed = trimmed[loc[1]:]
	}
	rest := strings.TrimLeftFunc(trimmed, unicode.IsSpace)
	offset += len(trimmed) - len(rest)
	person = strings.TrimRightFunc(rest, unicode.IsSpace)
	if loc := narratorSelfSuffix.FindStringIndex(person); loc != nil {
		person = person[:loc[0]]
	}
	if person == "" || narratorRoleSuffix.MatchString(person) || narratorRolePrefix.MatchString(person) {
		return "", 0, false
	}
	return person, offset, true
}

// file: internal/dedup/whole_book_guards.go
// guid: 6a2f9c41-d7e3-4b85-9f10-8c3e5a7b2d64

// Package dedup — guards that keep the title-based exact rules comparing
// whole books, not file fragments.
//
// # Why this file exists (2026-12-20)
//
// The owner called the Dupes queue "absolute garbage ... comparing one file
// fragment to another instead of the whole book". A read-only census of all
// 17,649 pending book pairs agreed: about 76% involved a fragment (a chapter,
// a track, a "_copyNN" file imported as a book of its own). The title-based
// rules were the source:
//
//   - duration_title paired 8,770 times among the 139 ten-minute tracks of one
//     book ("008-139 EV03 A Meeting at Corvall" vs "128-139 EV03 ..."): equal
//     runtimes, titles within 6 edits, different track numbers.
//   - duration_title also paired different books of similar length whose
//     titles are close in absolute edits ("The Darkwar Saga 1" vs "The
//     Demonwar Saga 1", 219 s apart; "Anchorage" vs "Whale").
//   - title_author paired chapter files titled with the author's own name
//     ("Dan Simmons" vs "Dan Simmons", "Logan Jacobs", "Jack Vance").
//   - two-thirds of pairs had a side under 30 minutes.
//
// Content rules (identical file content, ISBN/ASIN, metadata source record,
// organize collision) are not touched here: their evidence is not a title.
package dedup

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// titleRuleMinSeconds is the shortest runtime a title-only rule (same author
// and title, or same runtime and similar title) pairs. A whole audiobook is
// rarely under half an hour; a chapter or track nearly always is, and a
// title is no evidence that two such fragments are one book. Below this, only
// content evidence (a shared file, ISBN/ASIN or metadata record) pairs.
const titleRuleMinSeconds = 30 * 60

// titleOnlyRule reports whether an exact rule's only identity evidence is
// the title.
func titleOnlyRule(rule string) bool {
	return rule == ExactRuleTitleAuthor || rule == ExactRuleDurationTitle
}

// fragmentRuntime reports whether a canonical runtime is complete and under
// titleRuleMinSeconds.
func fragmentRuntime(rt database.BookRuntime) bool {
	sec, known := rt.KnownSeconds()
	return known && sec > 0 && sec < titleRuleMinSeconds
}

// titleNumbers is the sorted list of numbers in a title, leading zeros
// dropped ("008-139 EV03" -> 3, 8, 139).
func titleNumbers(title string) []int {
	var out []int
	cur := -1
	flush := func() {
		if cur >= 0 {
			out = append(out, cur)
			cur = -1
		}
	}
	for _, r := range title {
		if unicode.IsDigit(r) && r < 128 {
			if cur < 0 {
				cur = 0
			}
			if cur < 1_000_000 {
				cur = cur*10 + int(r-'0')
			}
			continue
		}
		flush()
	}
	flush()
	slices.Sort(out)
	return out
}

// titleNumbersConflict reports whether both titles carry numbers and the
// numbers differ: track 8 vs track 128 of one set, volume 2 vs volume 3. A
// title with no number on one side is not judged here (the series guards and
// the edit-distance share handle "Title" vs "Title 2").
func titleNumbersConflict(a, b string) bool {
	na, nb := titleNumbers(a), titleNumbers(b)
	if len(na) == 0 || len(nb) == 0 {
		return false
	}
	if len(na) != len(nb) {
		return true
	}
	for i := range na {
		if na[i] != nb[i] {
			return true
		}
	}
	return false
}

var leadingNumberRe = regexp.MustCompile(`^\s*\d+\s+-\s+`)

var titleNumberRe = regexp.MustCompile(`(?i)(?:\b(?:book|bk|volume|vol|number|no|part|pt)\b\.?\s*)?#?\d+`)

// titleVolumesConflict reports whether two titles name different volumes. On top of
// titleNumbersConflict it catches a number on one side only, when nothing else differs:
// "Pilgrim" vs "Pilgrim 4". A 1 is no conflict, the first volume often goes without it.
// Neither is a number in front of one title only ("04 - Semper Fi" vs "Semper Fi"): an
// import put it there, as a series position, a track or a year.
func titleVolumesConflict(a, b string) bool {
	restA, restB := leadingNumberRe.ReplaceAllString(a, ""), leadingNumberRe.ReplaceAllString(b, "")
	if (restA == a) != (restB == b) {
		a, b = restA, restB
	}
	na, nb := titleNumbers(a), titleNumbers(b)
	if len(na) > 0 && len(nb) > 0 {
		return titleNumbersConflict(a, b)
	}
	if one := append(na, nb...); len(one) == 0 || len(one) == 1 && one[0] == 1 {
		return false
	}
	base := func(title string) string {
		return strings.Join(strings.FieldsFunc(strings.ToLower(titleNumberRe.ReplaceAllString(title, " ")),
			func(r rune) bool { return !unicode.IsLetter(r) }), " ")
	}
	return base(a) == base(b)
}

// titleIsAuthorName reports whether a title is just the author's name, the
// mark of a chapter file whose album/title tag carried the author.
func titleIsAuthorName(title, author string) bool {
	if strings.TrimSpace(author) == "" {
		return false
	}
	t := NormalizeAuthorName(title)
	return t != "" && t == NormalizeAuthorName(author)
}

// titlesDifferByWordSubstitution reports whether two normalized titles
// differ by a word REPLACED with a different word, rather than by words added
// or dropped ("foundation" vs "foundation novel") or a typo inside a word
// ("corvall" vs "corval"). A replaced word is a different book under a
// similar name: "darkwar saga" vs "demonwar saga", "anchorage" vs "whale".
// The same-runtime-and-similar-title rule allows 6 edits, which is enough to
// replace a whole short word.
func titlesDifferByWordSubstitution(a, b string) bool {
	onlyA, onlyB := wordDiff(strings.Fields(a), strings.Fields(b))
	if len(onlyA) == 0 || len(onlyB) == 0 {
		return false // only additions or removals
	}
	if len(onlyA) != len(onlyB) {
		return true
	}
	used := make([]bool, len(onlyB))
	for _, wa := range onlyA {
		found := false
		for j, wb := range onlyB {
			if !used[j] && isTypo(wa, wb) {
				used[j], found = true, true
				break
			}
		}
		if !found {
			return true
		}
	}
	return false
}

// wordDiff is the multiset difference of two word lists, both ways.
func wordDiff(a, b []string) (onlyA, onlyB []string) {
	count := make(map[string]int, len(b))
	for _, w := range b {
		count[w]++
	}
	for _, w := range a {
		if count[w] > 0 {
			count[w]--
			continue
		}
		onlyA = append(onlyA, w)
	}
	seen := make(map[string]int, len(a))
	for _, w := range a {
		seen[w]++
	}
	for _, w := range b {
		if seen[w] > 0 {
			seen[w]--
			continue
		}
		onlyB = append(onlyB, w)
	}
	return onlyA, onlyB
}

// isTypo reports whether two words are one spelling apart: one edit, or two
// for words of eight letters or more. In a script without word spaces the
// "word" is a whole phrase and one character is a word, so there it takes eight
// characters to allow one.
func isTypo(a, b string) bool {
	limit := 1
	if hasWideRune(a) || hasWideRune(b) {
		limit = 0
	}
	if len([]rune(a)) >= 8 && len([]rune(b)) >= 8 {
		limit++
	}
	return levenshteinDistance(a, b) <= limit
}

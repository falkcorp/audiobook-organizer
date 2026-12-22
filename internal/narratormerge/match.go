// file: internal/narratormerge/match.go
// guid: f3c23523-fcfc-4c2d-9174-40d788440995

package narratormerge

import (
	"regexp"
	"slices"
	"strings"
	"unicode"

	"golang.org/x/text/unicode/norm"

	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// The narrator matcher. Until 2026-12-22 the similar-name groups came from the
// author matcher (dedup.FindDuplicateAuthors at 0.9), which pairs a bare surname
// with a full name, ignores a middle name, and scores first names by
// Jaro-Winkler. For authors that is a net a person sorts out; for narrators, who
// are thousands of ordinary two-word names, it put different people in one group
// (prod: Anthony Heald / Anthony Stewart Head, Christine / Christopher
// Williams).
//
// Two names are the same person here only when every part of them agrees:
//
//   - the same letters (util.FoldKey), or
//   - the same surname and first name (or its everyday short form, "Chris
//     Boucher" / "Christopher Boucher"), where one side leaves out or shortens to
//     an initial a MIDDLE part ("Kevin Collins" / "Kevin T. Collins", "Eric
//     Summerer" / "Eric Michael Summerer"), or
//   - one typing slip (one letter added, dropped, swapped or, in the surname,
//     replaced) in a part of five letters or more, everything else equal.
//
// "Surname, Given" is read as "Given Surname". A role, the character read, or a
// note in brackets is not part of the name: "Glynn Stewart (Evasion)" and "By:
// Daniel Arenson" are the name alone. A one-word name matches by FoldKey only.
// Only same-letter groups are offered in bulk (Group.Exact); the rest are shown
// for a person to check, so a rule here has to be likely, not certain.

// slipMinLetters is the shortest name part a typing slip is accepted in: in a
// short part one letter is a different name (Jon / Ron, Lee / Leo).
const slipMinLetters = 5

// bracketNote is a note at the end of a name: "(aka Caerulex)", "(Evasion)".
var bracketNote = regexp.MustCompile(`\s*\([^()]*\)\s*$`)

// shortNames maps an everyday short first name to the full names it is short
// for. "Chris" is left out for Christine and Christian: it is most often
// Christopher, and a wrong pair costs more than a missed one.
var shortNames = map[string][]string{
	"alex": {"alexander"}, "andy": {"andrew"}, "ben": {"benjamin"}, "bill": {"william"}, "bob": {"robert"},
	"chris": {"christopher"}, "dan": {"daniel"}, "dave": {"david"}, "ed": {"edward"}, "greg": {"gregory"},
	"jeff": {"jeffrey"}, "jim": {"james"}, "joe": {"joseph"}, "matt": {"matthew"}, "mike": {"michael"},
	"nick": {"nicholas"}, "pete": {"peter"}, "rob": {"robert"}, "sam": {"samuel"},
	"steve": {"steven", "stephen"}, "tom": {"thomas"}, "tony": {"anthony"}, "will": {"william"},
}

func sameFirstName(a, b string) bool {
	return a == b || slices.Contains(shortNames[a], b) || slices.Contains(shortNames[b], a)
}

// nameParts are a narrator name's folded parts, given names first, surname
// last. Initials written together ("R.C.") are separate parts.
func nameParts(name string) []string {
	bare, _ := metadata.ClassifyContributor(name)
	if person, _, ok := util.NarratorCreditPiecePerson(bare); ok {
		bare = person
	}
	if b := strings.TrimSpace(bracketNote.ReplaceAllString(bare, "")); b != "" {
		bare = b
	}
	if l, r, ok := strings.Cut(bare, ","); ok && !strings.Contains(r, ",") {
		if l, r = strings.TrimSpace(l), strings.TrimSpace(r); l != "" && r != "" {
			bare = r + " " + l
		}
	}
	var out []string
	var b strings.Builder
	flush := func() {
		if b.Len() > 0 {
			out = append(out, b.String())
			b.Reset()
		}
	}
	for _, r := range norm.NFD.String(bare) {
		switch {
		case unicode.Is(unicode.Mn, r), r == '\'', r == '’', r == '`':
			// An accent or an apostrophe does not end a part ("O'Connor").
		case unicode.IsLetter(r) || unicode.IsDigit(r):
			b.WriteRune(unicode.ToLower(r))
		default:
			flush()
		}
	}
	flush()
	return out
}

// samePerson reports whether two part lists can be one person's name.
func samePerson(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return false
	}
	if strings.Join(a, "") == strings.Join(b, "") {
		return true
	}
	if len(a) < 2 || len(b) < 2 {
		return false
	}
	aFirst, bFirst := a[0], b[0]
	aLast, bLast := a[len(a)-1], b[len(b)-1]
	aMid, bMid := a[1:len(a)-1], b[1:len(b)-1]

	if sameFirstName(aFirst, bFirst) && aLast == bLast {
		// A bare initial and a surname ("J. Smith" / "J. A. Smith") is too
		// little to say who it is.
		return len([]rune(aFirst)) > 1 && middlesAgree(aMid, bMid)
	}
	if strings.Join(aMid, " ") != strings.Join(bMid, " ") {
		return false
	}
	switch {
	case aLast == bLast:
		return firstNameSlip(aFirst, bFirst)
	case aFirst == bFirst && len([]rune(aFirst)) > 1:
		return oneSlip(aLast, bLast, true)
	}
	return false
}

// middlesAgree reports whether two lists of middle parts can belong to one
// person: one is empty, or they pair up in order with each pair equal or an
// initial of the other.
func middlesAgree(a, b []string) bool {
	if len(a) == 0 || len(b) == 0 {
		return true
	}
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] == b[i] {
			continue
		}
		ra, rb := []rune(a[i]), []rune(b[i])
		if (len(ra) != 1 && len(rb) != 1) || ra[0] != rb[0] {
			return false
		}
	}
	return true
}

// firstNameSlip is oneSlip for a first name. A replaced letter and a letter
// added at the end make another name (Christina / Christine, Robert / Roberta),
// so only a slip inside the name counts (Johnathan / Jonathan).
func firstNameSlip(a, b string) bool {
	if strings.HasPrefix(a, b) || strings.HasPrefix(b, a) {
		return false
	}
	return oneSlip(a, b, false)
}

// oneSlip reports whether a and b, both slipMinLetters or longer and starting
// with the same letter, differ by exactly one added or dropped letter, one swap
// of neighbours, or (when replace is set) one replaced letter.
func oneSlip(a, b string, replace bool) bool {
	ra, rb := []rune(a), []rune(b)
	if len(ra) > len(rb) {
		ra, rb = rb, ra
	}
	if len(ra) < slipMinLetters || len(rb)-len(ra) > 1 || ra[0] != rb[0] {
		return false
	}
	i := 0
	for i < len(ra) && ra[i] == rb[i] {
		i++
	}
	if len(ra) < len(rb) {
		return string(ra[i:]) == string(rb[i+1:])
	}
	if i == len(ra) {
		return false // equal: not a slip
	}
	if replace && string(ra[i+1:]) == string(rb[i+1:]) {
		return true
	}
	return i+1 < len(ra) && ra[i] == rb[i+1] && ra[i+1] == rb[i] && string(ra[i+2:]) == string(rb[i+2:])
}

// clusterSimilar groups indexes of parts whose every pair is samePerson, so a
// chain cannot join two people through a third name ("John A. Smith" and "John
// B. Smith" both agree with "John Smith", but not with each other). Same-letter
// names always land together. Names are compared only inside a bucket of equal
// first letters (full first name and surname), which samePerson requires of every
// pair it accepts apart from same-letter ones; those are joined first by key.
func clusterSimilar(names []string) [][]int {
	parts := make([][]string, len(names))
	byKey := map[string]int{}
	var clusters [][]int
	for i, n := range names {
		parts[i] = nameParts(n)
		// FoldKey of the name as written, so "R.C. Bray" and "RC Bray" are one
		// key; the parts' key also joins "Bray, R.C." and "R.C. Bray (Narrator)".
		key := strings.Join(parts[i], "")
		if key == "" {
			key = util.FoldKey(n)
		}
		if key == "" {
			continue
		}
		if c, ok := byKey[key]; ok {
			clusters[c] = append(clusters[c], i)
			continue
		}
		byKey[key] = len(clusters)
		clusters = append(clusters, []int{i})
	}
	buckets := map[[2]rune][]int{}
	gone := make([]bool, len(clusters))
	for c := range clusters {
		p := parts[clusters[c][0]]
		if len(p) < 2 {
			continue
		}
		first := p[0]
		if full := shortNames[first]; full != nil {
			first = full[0] // Bob is looked for beside Robert
		}
		k := [2]rune{[]rune(first)[0], []rune(p[len(p)-1])[0]}
		joined := false
		for _, other := range buckets[k] {
			ok := true
			for _, m := range clusters[other] {
				for _, n := range clusters[c] {
					if !samePerson(parts[m], parts[n]) {
						ok = false
						break
					}
				}
				if !ok {
					break
				}
			}
			if ok {
				clusters[other] = append(clusters[other], clusters[c]...)
				gone[c] = true
				joined = true
				break
			}
		}
		if !joined {
			buckets[k] = append(buckets[k], c)
		}
	}
	out := clusters[:0:0]
	for c, ms := range clusters {
		if !gone[c] {
			out = append(out, ms)
		}
	}
	return out
}

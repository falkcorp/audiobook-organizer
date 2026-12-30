// file: internal/metadata/stated_position.go
// guid: c6292c8c-eb60-42ec-aaea-da2cb32d6fd1

package metadata

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	// numberAfterRe is a volume number right behind a series name: " - 003 - ",
	// ", Book Four", " (#2)". A part is not one: it is a piece of the book.
	numberAfterRe = regexp.MustCompile(`(?i)^(?:\s+series)?[\s,:()\[\]\-–—]+(?:(\d{1,3})(?:\.\d+)?|((?:volume|vol|book|bk)\.?\s*#?\s*(?:\d{1,3}(?:\.\d+)?|\pL+)|#\s*\d{1,3}(?:\.\d+)?))(.*)$`)
	// numberBeforeRe is a volume number that names the series behind it:
	// "Book Four of the ".
	numberBeforeRe = regexp.MustCompile(`(?i)((?:volume|vol|book|bk)\.?\s*#?\s*(?:\d{1,3}(?:\.\d+)?|\pL+)|#\s*\d{1,3}(?:\.\d+)?)\s+(?:of|in)\s+(?:the\s+)?$`)
	// ofTotalRe follows the number of a track or part: "8 of 9", "8/9".
	ofTotalRe = regexp.MustCompile(`(?i)^\s*(?:of|/)\s*\d`)
	// goesOnRe is a longer number or word than the one that was read.
	goesOnRe = regexp.MustCompile(`^[\pL\d]|^\.\d`)
)

// StatesPosition reports whether text gives position as the place of a book in
// series: the number stands right behind the series name ("<series> - 2 -
// <title>", "<series>, Book 2"), or names it ("Book Two of the <series>").
//
// A number in front of a name states nothing: "8 - Night Falls" is a track as
// often as a volume. Neither does a bare one behind a series that is title, the
// book's own name: "Night Falls - 8" is a track of it.
func StatesPosition(text, series, title string, position int) bool {
	text, series = NormalizeNameText(text), strings.TrimSpace(NormalizeNameText(series))
	if position <= 0 || !hasLetter(series) {
		return false
	}
	if s, n, ok := numberedAlbum(text); ok && n == position && sameSeriesName(s, series) {
		return true
	}
	bare := !SameBookName(series, title)
	name := regexp.MustCompile(`(?i)` + regexp.QuoteMeta(withoutArticle(series)))
	for _, at := range name.FindAllStringIndex(text, -1) {
		before, after := text[:at[0]], text[at[1]:]
		if endsInWord(before) {
			continue
		}
		if m := numberAfterRe.FindStringSubmatch(after); m != nil && !goesOnRe.MatchString(m[3]) && !ofTotalRe.MatchString(m[3]) {
			n, ok := 0, false
			if m[1] != "" {
				v, err := strconv.Atoi(m[1])
				n, ok = v, err == nil && bare
			} else {
				n, ok = volumeOnly(m[2])
			}
			if ok && n == position {
				return true
			}
		}
		if m := numberBeforeRe.FindStringSubmatch(before); m != nil && !goesOnRe.MatchString(after) {
			if n, ok := volumeOnly(m[1]); ok && n == position {
				return true
			}
		}
	}
	return false
}

func withoutArticle(series string) string {
	if len(series) > 4 && strings.EqualFold(series[:4], "the ") {
		return strings.TrimSpace(series[4:])
	}
	return series
}

func sameSeriesName(a, b string) bool {
	return a != "" && strings.EqualFold(withoutArticle(a), withoutArticle(b))
}

func endsInWord(s string) bool {
	r := []rune(s)
	return len(r) > 0 && hasLetter(string(r[len(r)-1]))
}

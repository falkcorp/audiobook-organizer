// file: internal/metadata/numbered_album.go
// guid: 6d156588-24b3-4941-9e4c-1f7ee1684544
//
// Albums that start with the book's number, "Book 12 - Night Falls - Tidewater
// Series", and series numbers with a fraction, "Book 3.5".

package metadata

import (
	"regexp"
	"strconv"
	"strings"
)

var (
	// volumeOnlyRe is a name that is only a place in a series: "Book 12",
	// "Vol. 03.5", "Book 08 Part 1", "Volume Seven".
	volumeOnlyRe = regexp.MustCompile(`(?i)^\s*(?:(?:volume|vol|book|bk|part)\.?\s*#?\s*|#\s*)(\d{1,3}(?:\.\d+)?|\pL+)(?:[\s,]+(?:part|pt)\.?\s*\d+)?\s*$`)
	// seriesTailRe is a name that says it is a series.
	seriesTailRe = regexp.MustCompile(`(?i)^\s*(\S.*?)[\s,:]+series\s*$`)
	// fractionRe is a book number with a fraction.
	fractionRe = regexp.MustCompile(`(?i)(?:\b(?:volume|vol|book|bk|part)\.?\s*#?\s*|#\s*|^\s*)(\d{1,3})\.(\d{1,2})(?:[^\d.]|$)`)
)

// volumeOnly is the number of a name that says nothing but a volume.
func volumeOnly(name string) (int, bool) {
	m := volumeOnlyRe.FindStringSubmatch(name)
	if m == nil {
		return 0, false
	}
	if n, err := strconv.Atoi(strings.Split(m[1], ".")[0]); err == nil {
		return n, true
	}
	n := DetectVolumeNumber(name)
	return n, n > 0
}

// numberedAlbum reads an album that starts with the book's number. series is
// the last part when that says it is one, else "": the rest is the book's name.
func numberedAlbum(album string) (series string, position int, ok bool) {
	parts := strings.Split(album, " - ")
	if len(parts) < 2 {
		return "", 0, false
	}
	position, ok = volumeOnly(parts[0])
	if !ok {
		return "", 0, false
	}
	if m := seriesTailRe.FindStringSubmatch(parts[len(parts)-1]); m != nil && len(parts) > 2 && !IsJunkSeriesBase(m[1]) {
		series = m[1]
	}
	return series, position, true
}

// PositionWithFraction is a book's number as one of names writes it when that
// has a fraction and the whole part position: "3.5" for 3 and "Book 03.5".
// It is "" when none does.
func PositionWithFraction(position int, names ...string) string {
	for _, name := range names {
		for _, m := range fractionRe.FindAllStringSubmatch(name, -1) {
			n, err := strconv.Atoi(m[1])
			frac := strings.TrimRight(m[2], "0")
			if err == nil && n == position && frac != "" {
				return strconv.Itoa(n) + "." + frac
			}
		}
	}
	return ""
}

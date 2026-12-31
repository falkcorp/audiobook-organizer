// file: internal/metadata/volume.go
// guid: 1b2c3d4e-5f6a-7b8c-9d0e-1f2a3b4c5d6e

package metadata

import (
	"regexp"
	"strconv"
	"strings"
	"unicode"
	"unicode/utf8"
)

var (
	// Each pattern takes the whole token after its marker: digits, or a word
	// that only counts when romanVolume reads it as a numeral.
	volumePatterns = []*regexp.Regexp{
		regexp.MustCompile(`(?i)\bvol(?:ume)?\.?(\s*)(\d+|\pL+)`),
		regexp.MustCompile(`(?i)\bbook\.?(\s*)(\d+|\pL+)`),
		regexp.MustCompile(`(?i)\bbk\.?(\s*)(\d+|\pL+)`),
		regexp.MustCompile(`(?i)\bpart(?:ie)?\.?(\s*)(\d+|\pL+)`),
		regexp.MustCompile(`#(\s*)(\d+|\pL+)`),
	}
	seriesVolumeIndicatorRegex = regexp.MustCompile(`(?i)\b(vol(?:ume)?|book|bk|part)\b`)
	seriesHashVolumeRegex      = regexp.MustCompile(`#\s*(\d+|[ivxlIVXL]+)\b`)
	// canonicalRoman is a well-formed numeral up to 49. Series do not run
	// further in numerals, while the letters beyond it spell words and labels:
	// "Book C", "Part D", "Book CD", "mix", "Liv".
	canonicalRoman = regexp.MustCompile(`(?i)^(?:x{0,3}|xl)(?:ix|iv|v?i{0,3})$`)
	// pronounBefore is what stands before the marker in "The Book I Wrote",
	// where "I" is the narrator, not a number.
	pronounBefore = regexp.MustCompile(`(?i)\b(?:the|this|that|a|any|every|first|last|only)\s+$`)
	// bestsellerRank follows the "#1" of a blurb.
	bestsellerRank = regexp.MustCompile(`(?i)^\s+(?:(?:new york times|nyt|usa today|wall street journal|sunday times|washington post|amazon|audible|kindle|international|internationally|national|global|worldwide)\b|best[\s-]?sell)`)
	// longerNumber goes on with a number word: "One Hundred", "Twenty-One".
	longerNumber = regexp.MustCompile(`(?i)^(?:-\pL|\s+(?:hundred|thousand|million|and\s+a\s+half)\b)`)
	// numberEnds is what may follow a number word written small: "book two",
	// "book two: ...", "book two of the saga".
	numberEnds = regexp.MustCompile(`(?i)^\s*(?:$|[^\s\pL\d'’]|(?:of|in)\b)`)
)

// DetectVolumeNumber returns the first volume number found in a string.
// It understands patterns like "Vol. 01", "Volume 1", "Book IV", "Bk. 3", "#4"
// and "Book Seven". A Roman numeral must be the whole word after its marker:
// "Book Cedar" has no number.
func DetectVolumeNumber(text string) int {
	// "Book 16.2 - The Tidewater Compendium - Volume 03" is book 16.
	if _, n, ok := numberedAlbum(text); ok {
		return n
	}
	return firstVolume(text, true)
}

// proseVolumeNumber is DetectVolumeNumber for running text such as a
// description, where a number word after "part" or "book" is often just a word:
// "it plays a part one cannot forget".
func proseVolumeNumber(text string) int {
	return firstVolume(text, false)
}

func firstVolume(text string, words bool) int {
	for _, pattern := range volumePatterns {
		for _, m := range pattern.FindAllStringSubmatchIndex(text, -1) {
			if n, ok := volumeOf(text, m, words); ok && n > 0 {
				return n
			}
		}
	}
	return 0
}

// volumeAt is the volume number whose marker starts at byte start of text; ok
// is false when no number follows the marker ("The Jungle Book").
func volumeAt(text string, start int) (n int, ok bool) {
	for _, pattern := range volumePatterns {
		for _, m := range pattern.FindAllStringSubmatchIndex(text, -1) {
			if m[0] == start {
				return volumeOf(text, m, true)
			}
		}
	}
	return 0, false
}

// volumeOf reads the match m of one of volumePatterns.
func volumeOf(text string, m []int, words bool) (n int, ok bool) {
	before, marker, after := text[:m[0]], text[m[0]:m[2]], text[m[1]:]
	token := text[m[4]:m[5]]
	if value, err := strconv.Atoi(token); err == nil {
		return value, marker != "#" || value != 1 || !bestsellerRank.MatchString(after)
	}
	gap := text[m[2]:m[3]]
	n = romanVolume(before, marker, gap, token, after)
	if n == 0 && words && gap != "" && marker != "#" {
		n = wordVolume(token, after)
	}
	return n, n > 0
}

// wordVolume reads token as a number word up to twenty, or 0 when what follows
// makes it part of a longer number or of a sentence: "Book One Hundred",
// "a book one reads twice".
func wordVolume(token, after string) int {
	n, err := strconv.Atoi(ordinalToDigit[strings.ToLower(token)])
	if err != nil || longerNumber.MatchString(after) {
		return 0
	}
	if r, _ := utf8.DecodeRuneInString(token); unicode.IsUpper(r) || numberEnds.MatchString(after) {
		return n
	}
	return 0
}

// romanVolume reads token as the Roman numeral after a volume marker, or 0 when
// it is a word there. gap is the space between the two.
func romanVolume(before, marker, gap, token, after string) int {
	if !canonicalRoman.MatchString(token) {
		return 0
	}
	// Joined to its marker a numeral shows only by its capitals: "BookIV",
	// not "parti".
	if last := marker[len(marker)-1]; gap == "" && last != '.' && last != '#' &&
		(token != strings.ToUpper(token) || marker == strings.ToUpper(marker)) {
		return 0
	}
	if len(token) == 1 {
		// "Book I've", "Part X-ray". No word starts with "I-": "Volume I-World
		// Apocalypse" is volume 1.
		next, size := utf8.DecodeRuneInString(after)
		if strings.ContainsRune("'’-", next) && (next != '-' || token != "I") {
			if r, _ := utf8.DecodeRuneInString(after[size:]); unicode.IsLetter(r) {
				return 0
			}
		}
		if strings.EqualFold(token, "i") && isPronoun(before, after) {
			return 0
		}
	}
	return romanToInt(token)
}

// isPronoun reports that the "I" between before+marker and after is the
// narrator: "the first book I read", "The Book I Wrote".
func isPronoun(before, after string) bool {
	rest := strings.TrimLeft(after, " \t")
	if rest == after || rest == "" || strings.HasPrefix(strings.ToLower(rest), "of ") {
		return false
	}
	r, _ := utf8.DecodeRuneInString(rest)
	return unicode.IsLower(r) || unicode.IsLetter(r) && pronounBefore.MatchString(before)
}

func extractSeriesFromVolumeString(value string) (string, int) {
	trimmed := strings.TrimSpace(value)
	if trimmed == "" {
		return "", 0
	}

	// A marker with no number behind it is a word of the name: "The Jungle
	// Book", "The Book Thief".
	for _, loc := range seriesVolumeIndicatorRegex.FindAllStringIndex(trimmed, -1) {
		n, ok := volumeAt(trimmed, loc[0])
		if !ok {
			continue
		}
		if series := trimSeriesDelimiters(trimmed[:loc[0]]); series != "" {
			return series, n
		}
	}

	if loc := seriesHashVolumeRegex.FindStringIndex(trimmed); loc != nil && loc[0] > 0 {
		series := trimSeriesDelimiters(trimmed[:loc[0]])
		if series != "" {
			return series, DetectVolumeNumber(trimmed[loc[0]:])
		}
	}

	return "", 0
}

func trimSeriesDelimiters(value string) string {
	return strings.Trim(value, " 	-_,:;–—#[]()")
}

func romanToInt(token string) int {
	upper := strings.ToUpper(strings.TrimSpace(token))
	if upper == "" {
		return 0
	}
	values := map[rune]int{
		'I': 1,
		'V': 5,
		'X': 10,
		'L': 50,
		'C': 100,
		'D': 500,
		'M': 1000,
	}
	total := 0
	prev := 0
	for i := len(upper) - 1; i >= 0; i-- {
		ch := rune(upper[i])
		value, ok := values[ch]
		if !ok {
			return 0
		}
		if value < prev {
			total -= value
		} else {
			total += value
			prev = value
		}
	}
	return total
}

// file: internal/dedup/wide_titles.go
// guid: 97fb0118-7b1e-4781-8be7-503112e76e6b

package dedup

import (
	"regexp"
	"strings"
	"unicode"
)

// The title rules allow a fixed number of edits, chosen on titles spelled with
// an alphabet, where two edits are a typo. In Chinese, Japanese and Korean one
// character is a syllable or a word, so one edit makes another title:
// 銀河鉄道の夜 and 銀河鉄道の父 are different books.

// wideRuneEdits is what one changed character of those scripts counts for. It
// is their length in UTF-8, which is how the edits were counted while the
// limits were set.
const wideRuneEdits = 3

func isWideRune(r rune) bool {
	return unicode.In(r, unicode.Han, unicode.Hiragana, unicode.Katakana, unicode.Hangul)
}

func hasWideRune(s string) bool { return strings.ContainsFunc(s, isWideRune) }

// titleEdits is the distance the title rules' limits are compared with: edits,
// with a character that stands for a word or syllable counted wideRuneEdits
// times. Titles without such characters are measured as ever.
func titleEdits(a, b string) int {
	if !hasWideRune(a) && !hasWideRune(b) {
		return levenshteinDistance(a, b)
	}
	return levenshteinDistance(widen(a), widen(b))
}

func widen(s string) string {
	var sb strings.Builder
	for _, r := range s {
		n := 1
		if isWideRune(r) {
			n = wideRuneEdits
		}
		for range n {
			sb.WriteRune(r)
		}
	}
	return sb.String()
}

// wideVolumeRe finds the volume a Chinese, Japanese or Korean title names: a
// number with a counter anywhere (第三巻, 2권), a bare numeral at the end, or
// one of the "first, middle, last part" marks at the end (上, 下巻, 後編).
var wideVolumeRe = regexp.MustCompile(
	`第?\s*[0-9０-９一二三四五六七八九十百]+\s*(?:巻|卷|冊|册|集|部|話|话|권|부|편)` +
		`|第?\s*[0-9０-９一二三四五六七八九十百]+\s*$` +
		`|(?:上|中|下|前|後|后|상|중|하)\s*(?:巻|卷|冊|册|集|部|編|篇|권|편)?\s*$`)

// wideVolumesConflict reports whether two titles in those scripts are the same
// but for the volume they name, or one names a volume and the other none.
func wideVolumesConflict(a, b string) bool {
	if !hasWideRune(a) || !hasWideRune(b) {
		return false
	}
	split := func(title string) (base, volume string) {
		volume = strings.Join(strings.Fields(strings.Join(wideVolumeRe.FindAllString(title, -1), " ")), " ")
		return strings.Join(strings.Fields(wideVolumeRe.ReplaceAllString(title, " ")), " "), volume
	}
	baseA, volA := split(a)
	baseB, volB := split(b)
	return baseA == baseB && baseA != "" && volA != volB
}

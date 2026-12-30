// file: internal/metadata/file_description.go
// guid: 311868b3-6ece-413e-b9db-3b371fec6ea4

package metadata

import (
	"regexp"
	"strings"
	"unicode/utf8"
)

const (
	// minFileDescriptionRunes and minFileDescriptionWords tell a blurb from the
	// other things a comment tag holds: a ripper's note, a store link, or the
	// long runs of hex iTunes writes (iTunNORM, iTunSMPB).
	minFileDescriptionRunes = 100
	minFileDescriptionWords = 15
	// shortDescriptionAtom is the size an MP4 "desc" atom is cut to by the
	// tools that write one; the whole text then sits in "ldes", if anywhere.
	shortDescriptionAtom = 255
)

// fileDescriptionKeys are the tags a file's blurb is found in, as the two tag
// readers name them, besides the one Comments was taken from.
var fileDescriptionKeys = map[string]bool{
	"DESCRIPTION": true, "LONGDESCRIPTION": true, "LONG_DESCRIPTION": true, "LDES": true, "DESC": true,
	"SYNOPSIS": true, "PODCASTDESC": true, "COMMENT": true, "©CMT": true, "\xa9CMT": true,
}

var fileDescriptionWordRe = regexp.MustCompile(`(?:^|[\s("'“‘])\p{L}{2,}`)

// BookDescription is the book's blurb as the file's own tags give it, as plain
// text, "" when they hold none. The longest usable tag wins. A text that is cut
// off counts as none: filling a book with it would keep the whole description
// a provider has from being filled in later.
func (m *Metadata) BookDescription() string {
	best := fileDescription(m.Comments)
	for k, v := range m.AllTags {
		if !fileDescriptionKeys[strings.ToUpper(k)] {
			continue
		}
		// Equal lengths are settled by the text, so map order never decides.
		if d := fileDescription(v); len(d) > len(best) || (len(d) == len(best) && d < best) {
			best = d
		}
	}
	return best
}

// fileDescription returns one tag value as a description, "" when it is none.
func fileDescription(v string) string {
	v = strings.TrimSpace(v)
	if n := utf8.RuneCountInString(v); n < minFileDescriptionRunes ||
		((n == shortDescriptionAtom || len(v) == shortDescriptionAtom) && !endsSentence(v)) {
		return ""
	}
	d := stripStoreLeftovers(htmlToPlainText(strings.NewReplacer("\r\n", "\n", "\r", "\n").Replace(v)))
	if utf8.RuneCountInString(d) < minFileDescriptionRunes || strings.HasSuffix(d, "...") || strings.HasSuffix(d, "…") ||
		len(fileDescriptionWordRe.FindAllStringIndex(d, minFileDescriptionWords)) < minFileDescriptionWords {
		return ""
	}
	return d
}

func endsSentence(s string) bool {
	return strings.HasSuffix(strings.TrimRight(s, `"'”’)`), ".") || strings.HasSuffix(strings.TrimRight(s, `"'”’)`), "!") ||
		strings.HasSuffix(strings.TrimRight(s, `"'”’)`), "?")
}

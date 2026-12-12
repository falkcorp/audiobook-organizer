// file: internal/langnorm/langnorm.go
// guid: 550703be-9c14-4101-97e3-d2f929c83202

// Package langnorm is the one spelling of a book's language.
//
// Providers and file tags name the same language many ways: Audible sends
// "english", Open Library "eng", Google Books "en", file tags "English" or
// "ENG", and some tags carry placeholders ("XXX", "und"). The prod census of
// 2026-12-12 found english 28,403, en 570, English 470, eng 301, XXX 109 and
// und 7 among 62,247 live books, so the library's language filter listed one
// language five times. Every book write now stores Name(v), and every
// comparison uses Code(v).
package langnorm

import "strings"

type lang struct{ code, name string }

// known maps every accepted spelling (lower-cased) to its language: the
// ISO 639-1 code, both ISO 639-2 codes (bibliographic and terminology) and
// the English name.
var known = func() map[string]lang {
	table := []struct {
		code, name string
		alts       []string
	}{
		{"en", "English", []string{"eng"}},
		{"es", "Spanish", []string{"spa", "español", "espanol", "castilian"}},
		{"fr", "French", []string{"fre", "fra", "français", "francais"}},
		{"de", "German", []string{"ger", "deu", "deutsch"}},
		{"it", "Italian", []string{"ita", "italiano"}},
		{"ja", "Japanese", []string{"jpn"}},
		{"zh", "Chinese", []string{"chi", "zho", "mandarin"}},
		{"pt", "Portuguese", []string{"por", "português", "portugues"}},
		{"ru", "Russian", []string{"rus"}},
		{"nl", "Dutch", []string{"dut", "nld", "flemish", "nederlands"}},
		{"ko", "Korean", []string{"kor"}},
		{"ar", "Arabic", []string{"ara"}},
		{"sv", "Swedish", []string{"swe", "svenska"}},
		{"da", "Danish", []string{"dan", "dansk"}},
		{"no", "Norwegian", []string{"nor", "nob", "nb", "norsk"}},
		{"fi", "Finnish", []string{"fin", "suomi"}},
		{"pl", "Polish", []string{"pol", "polski"}},
		{"cs", "Czech", []string{"cze", "ces"}},
		{"hu", "Hungarian", []string{"hun"}},
		{"el", "Greek", []string{"gre", "ell"}},
		{"tr", "Turkish", []string{"tur"}},
		{"he", "Hebrew", []string{"heb"}},
		{"hi", "Hindi", []string{"hin"}},
		{"uk", "Ukrainian", []string{"ukr"}},
		{"ro", "Romanian", []string{"rum", "ron"}},
		{"la", "Latin", []string{"lat"}},
		{"ga", "Irish", []string{"gle"}},
		{"cy", "Welsh", []string{"wel", "cym"}},
		{"is", "Icelandic", []string{"ice", "isl"}},
		{"af", "Afrikaans", []string{"afr"}},
		{"ca", "Catalan", []string{"cat"}},
	}
	m := make(map[string]lang, len(table)*4)
	for _, t := range table {
		l := lang{code: t.code, name: t.name}
		m[t.code] = l
		m[strings.ToLower(t.name)] = l
		for _, a := range t.alts {
			m[a] = l
		}
	}
	return m
}()

// placeholders name no language. "und" (undetermined), "zxx" (no linguistic
// content) and "mis" (uncoded) are ISO 639-2 codes for exactly that; "xxx" is
// the tag-writer placeholder seen on 109 prod books.
var placeholders = map[string]struct{}{
	"und": {}, "zxx": {}, "mis": {}, "xxx": {}, "unknown": {}, "n/a": {}, "na": {}, "none": {}, "-": {},
}

// key is the lookup form of v: trimmed, lower-cased, and with a region
// subtag dropped ("en-US", "en_GB" -> "en").
func key(v string) string {
	s := strings.ToLower(strings.TrimSpace(v))
	if i := strings.IndexAny(s, "-_"); i == 2 || i == 3 {
		if _, ok := known[s[:i]]; ok {
			return s[:i]
		}
	}
	return s
}

// Name is the stored spelling of v: the English name of a known language
// ("eng", "en-US", "english" -> "English"), "" for a placeholder or blank,
// and otherwise v trimmed, so an unrecognised language is kept, not dropped.
func Name(v string) string {
	k := key(v)
	if k == "" {
		return ""
	}
	if _, ok := placeholders[k]; ok {
		return ""
	}
	if l, ok := known[k]; ok {
		return l.name
	}
	return strings.TrimSpace(v)
}

// Code is the comparison form of v: the ISO 639-1 code of a known language,
// "" for a placeholder or blank, and otherwise v trimmed and lower-cased.
func Code(v string) string {
	k := key(v)
	if _, ok := placeholders[k]; ok {
		return ""
	}
	if l, ok := known[k]; ok {
		return l.code
	}
	return k
}

// IsKnown reports whether v names a language this package recognises (any
// spelling, with or without a region subtag).
func IsKnown(v string) bool {
	_, ok := known[key(v)]
	return ok
}

// NormalizePtr rewrites *p to Name(*p) and returns the pointer to store: nil
// when the value names no language.
func NormalizePtr(p *string) *string {
	if p == nil {
		return nil
	}
	n := Name(*p)
	if n == "" {
		return nil
	}
	if n != *p {
		return &n
	}
	return p
}

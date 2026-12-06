// file: internal/transcribe/announcement.go
// version: 1.0.0
// guid: 7c4e1a92-5d38-4b06-9f27-e1a60c83d5b4
// last-edited: 2026-12-03

package transcribe

import "strings"

// Announcement is one structural heading read by ParseAnnouncement: the
// keyword that announced it, the number it stated, and what followed.
//
// It is the exported face of the package's marker grammar (parseMarkerAt and
// the number reader in numbers.go), so a caller outside the package that needs
// "does this text open with a chapter heading" reads numbers the same way the
// intro classifier does, instead of carrying a fourth copy of the number words
// and roman numerals. It carries no policy: which keywords a caller accepts is
// the caller's decision (see Keyword and Class).
type Announcement struct {
	// Keyword is the lowercase word that announced the heading: "chapter",
	// "part", "book", "disc", "track", "section", "episode", or a matter word
	// such as "prologue". A bare "12." heading reports "chapter" with
	// FromBareNumber set, so a caller that only wants spoken headings can drop it.
	Keyword string
	// Class says whether Keyword is a position (chapter), a larger division
	// (part, book) or front/back matter (prologue, epilogue).
	Class AnnouncementClass
	// Number is the announced number; meaningful only when HasNumber is true.
	Number    int
	HasNumber bool
	// FromBareNumber is true for the "12." heading form that has no keyword.
	FromBareNumber bool
	// Rest is the text after the heading, untrimmed.
	Rest string
	// Title is the chapter title that follows the heading ("Chapter 5. The
	// Joker's Gambit." gives "The Joker's Gambit"), or "" when none is stated
	// or its end is ambiguous (see chapterTitleAfter).
	Title string
}

// AnnouncementClass is the kind of division a heading names.
type AnnouncementClass int

const (
	// AnnouncementChapter is a position inside the book: chapter, track, episode.
	AnnouncementChapter AnnouncementClass = iota + 1
	// AnnouncementPart is a larger division: part, book, section, disc.
	AnnouncementPart
	// AnnouncementMatter is front or back matter: prologue, epilogue, ...
	AnnouncementMatter
)

// ParseAnnouncement parses a structural heading at the START of s and reports
// whether there was one. Text that merely begins with a heading word ("Part of
// me", "Book him", "Chapter the best") is not a heading, exactly as for the
// intro classifier.
func ParseAnnouncement(s string) (Announcement, bool) {
	s = strings.TrimSpace(s)
	m, ok := parseMarkerAt(s)
	if !ok {
		return Announcement{}, false
	}
	rest := s[m.End:]
	a := Announcement{
		Keyword:        m.Keyword,
		Number:         m.Number,
		HasNumber:      m.HasNumber,
		FromBareNumber: bareNumberRe.MatchString(s) && !markerKeywordRe.MatchString(s),
		Rest:           rest,
		Title:          chapterTitleAfter(rest),
	}
	switch m.Class {
	case markerChapter:
		a.Class = AnnouncementChapter
	case markerPart:
		a.Class = AnnouncementPart
	default:
		a.Class = AnnouncementMatter
	}
	return a, true
}

// TitleAfterHeading extracts the chapter title from the text that follows a
// heading, or "" when there is none or its end is ambiguous. It is the same
// rule ParseAnnouncement applies to Announcement.Title, for a caller whose
// heading and title arrived in separate pieces of text.
func TitleAfterHeading(rest string) string { return chapterTitleAfter(rest) }

// ParseSpokenNumber reads s as ONE number and nothing else: digits ("7", "07"),
// or spelled-out cardinals ("seven", "twenty-one", "one hundred and five"),
// with surrounding space and sentence punctuation ignored. It reports false for
// anything with more in it ("seven eleven"), for a roman numeral ("I" is a
// pronoun far more often than a one) and for an ordinal without "the".
//
// numbers.go's grammar is deliberately anchored to a keyword so that a bare
// number in running prose is never a chapter number. This is the opposite
// policy, for the one caller that has an independent reason to believe the
// number: a narrator who announces a chapter by its number alone ("Seven.")
// confirms a provider title that already says "Chapter 7", and ONLY that. The
// caller owns that restriction; this function does not make a bare number a
// heading.
func ParseSpokenNumber(s string) (int, bool) {
	s = strings.Trim(s, " \t\r\n.,:;!?…\"'()")
	if s == "" {
		return 0, false
	}
	if numDigitsRe.MatchString(s) {
		n, used, ok := scanNumber(s)
		return n, ok && used == len(s)
	}
	n, used, ok := scanSpelled(s, false)
	return n, ok && used == len(s)
}

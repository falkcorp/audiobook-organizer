// file: internal/metadata/series_credit.go
// guid: 1d72f608-9bd4-4636-a241-9996dff226b6

package metadata

import (
	"html"
	"regexp"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/personname"
)

// SeriesCredit is a series name that is, or ends in, a narrator credit
// ("read by narrator", "A Shade Closer - Ellake - read by narrator",
// "Harry Potter (Narrated by Stephen Fry)"). Such a name is a file name or a
// tag read as a series: on prod (2026-12-23) 1,809 books are in one, and in
// 1,205 of the 1,247 whose credit follows other text, that text is the book's
// own title, author or folder, not a series.
type SeriesCredit struct {
	// Before is the text ahead of the first credit, "" when there is none.
	Before string
	// Narrator is who the credit names, "" for a bare credit ("read by
	// narrator").
	Narrator string
	// Bracket is the bracketed text after the narrator, which on these files
	// is usually the real series ("read by Seth Ring (Tower)").
	Bracket string
	// spaced: only a space parts Before from the credit, so "read by" may be
	// words of the name itself.
	spaced bool
}

var (
	seriesCreditCopyRe = regexp.MustCompile(`(?i)(?:_copy\d+)+$`)
	// seriesCreditRe finds the first credit: at the start, or behind a dash,
	// an opening bracket or a space.
	seriesCreditRe     = regexp.MustCompile(`(?i)^(?:(.*?)(\s+[-–—]\s+|\s*[(\[]\s*|\s+))?(?:read|narrated|performed)\s+by\s+(.+)$`)
	seriesCreditDashRe = regexp.MustCompile(`\s+[-–—]\s+`)
	seriesCreditTailRe = regexp.MustCompile(`^(.*?)\s*\(([^()]+)\)$`)
	seriesCreditNoneRe = regexp.MustCompile(`(?i)^(?:the\s+)?(?:narrator|author|unknown(?:\s+narrator)?)$`)
	seriesByAuthorRe   = regexp.MustCompile(`(?i)^(.+?)\s+by\s+(.+)$`)
	numberedSeriesRe   = regexp.MustCompile(`(?i)^(.*?\pL.*?)[\s,]+(?:(?:books?|vol(?:ume)?s?\.?|#)\s*)?\d{1,3}(?:\s*(?:&|-|and)\s*\d{1,3})?$`)
)

// ParseSeriesCredit splits a series name holding a narrator credit. ok is
// false for a name with no credit in it.
func ParseSeriesCredit(name string) (SeriesCredit, bool) {
	n := html.UnescapeString(strings.TrimSpace(name))
	n = seriesCreditCopyRe.ReplaceAllString(n, "")
	// "_ " is a colon a file system would not store.
	n = strings.ReplaceAll(n, "_ ", ": ")
	m := seriesCreditRe.FindStringSubmatch(n)
	if m == nil {
		return SeriesCredit{}, false
	}
	c := SeriesCredit{Before: strings.TrimSpace(m[1])}
	sep, who := strings.TrimSpace(m[2]), strings.TrimSpace(m[3])
	c.spaced = c.Before != "" && sep == ""
	if sep == "(" || sep == "[" {
		// The credit is the bracket: it must close at the end of the name.
		inner, closed := strings.CutSuffix(who, map[string]string{"(": ")", "[": "]"}[sep])
		if !closed || strings.ContainsAny(inner, "()[]") {
			return SeriesCredit{}, false
		}
		who = strings.TrimSpace(inner)
	} else {
		// "read by X - Unknown Author - read by X": the first credit's name.
		who = seriesCreditDashRe.Split(who, 2)[0]
		if t := seriesCreditTailRe.FindStringSubmatch(who); t != nil {
			who, c.Bracket = t[1], strings.TrimSpace(t[2])
		}
	}
	if !seriesCreditNoneRe.MatchString(who) {
		c.Narrator = who
	}
	return c, true
}

// Certain reports whether the name alone shows a credit: it names nobody
// ("read by narrator") or a person. "Read by Moonlight" and "Consider Phlebas
// Read by Peter Kenny" need the book's own evidence.
func (c SeriesCredit) Certain() bool {
	return !c.spaced && (c.Narrator == "" || personname.LooksLikePersonName(c.Narrator))
}

// SeriesHints returns the series names the text ahead of the credit may hold:
// a name with a book number ("Rune Seeker 6 - J. M. Clarke" is "Rune Seeker",
// "The Ogre Apprentice - The Bowl of Souls 1-12" is "The Bowl of Souls") or
// with its author ("Alison Brownstone By Judith Berens"). They are guesses to
// check against the library's series: a track number has the same shape
// ("Robots & Empire 11").
func (c SeriesCredit) SeriesHints() []string {
	var out []string
	for _, part := range seriesCreditDashRe.Split(c.Before, -1) {
		part, _, _ = strings.Cut(part, ":")
		if !strings.Contains(strings.TrimSpace(part), " ") {
			part = strings.ReplaceAll(part, "_", " ")
		}
		part = strings.TrimSpace(part)
		if m := seriesByAuthorRe.FindStringSubmatch(part); m != nil && personname.LooksLikePersonName(m[2]) {
			part = strings.TrimSpace(m[1])
			out = append(out, part)
		}
		// "The Halcyon System Book 01 001": a track number behind the book's.
		for m := numberedSeriesRe.FindStringSubmatch(part); m != nil; m = numberedSeriesRe.FindStringSubmatch(part) {
			part = strings.TrimSpace(m[1])
			out = append(out, part)
		}
	}
	return out
}

// IsCreditSeriesName reports whether name is certainly a narrator credit and
// so never a series to look up or create.
func IsCreditSeriesName(name string) bool {
	c, ok := ParseSeriesCredit(name)
	return ok && c.Certain()
}

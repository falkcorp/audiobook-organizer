// file: internal/plugins/maintenance/fragment_title_guard.go
// guid: 1aa07beb-408a-4d15-9f2a-b0ac4002b0c3

package maintenance

import (
	"fmt"
	"strings"
	"unicode"

	"github.com/falkcorp/audiobook-organizer/internal/boilerplate"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
)

// fragSkipTitleMismatch: a fragment whose own title names a work, and whose
// single parent's title shares no word with it. The match itself may be
// right (the same audio), but the parent can be a book assembled wrong that
// holds another work's file: on prod 2026-12-16 the post-#5380 preview had
// about 15 such parents ("2021" holding a Project Hail Mary file, "Jonathan
// Strange & Mr Norrell" holding a Piranesi one). Folding the fragment in would
// bury it inside the wrong book, so the row is held for a person.
const fragSkipTitleMismatch = "held_title_mismatch"

// fragTitleStopWords are words two unrelated titles share all the time.
var fragTitleStopWords = map[string]bool{
	"the": true, "and": true, "for": true, "with": true, "from": true, "that": true, "this": true,
	"book": true, "part": true, "chapter": true, "volume": true, "vol": true, "disc": true, "track": true,
	"unabridged": true, "abridged": true, "audiobook": true, "edition": true, "copy": true, "intro": true,
}

// fragTitleWords is the set of a title's words that can name a work: three or
// more letters or digits, not a stop word, not a bare number.
func fragTitleWords(title string) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(title), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len(w) < 3 || fragTitleStopWords[w] || strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) }) < 0 {
			continue
		}
		out[w] = true
	}
	return out
}

// fragTitleMismatch says why fragment c's title is another work than parent
// p's ("" when they agree or c's title names no work). A title that is only
// a chapter number, a placeholder ("read by narrator") or boilerplate
// ("Opening Credits") names no work and never holds: the audio match is the
// whole evidence for those.
func fragTitleMismatch(lib *fragLibrary, c *fragCandidate, parentID string) string {
	ft := c.Book.Title
	if metadata.IsChapterOnlyTitle(ft) || metadata.IsUnsearchableTitle(ft) || boilerplate.IsBoilerplateTitle(ft) {
		return ""
	}
	fw := fragTitleWords(ft)
	if len(fw) == 0 {
		return ""
	}
	p, ok := lib.books[parentID]
	if !ok {
		return ""
	}
	for w := range fragTitleWords(p.Title) {
		if fw[w] {
			return ""
		}
	}
	return fmt.Sprintf("fragment %s is titled %q and its parent %s %q: the titles share no word, so the parent may be another work assembled around this file; check the parent before folding the fragment in",
		c.Book.ID, ft, parentID, p.Title)
}

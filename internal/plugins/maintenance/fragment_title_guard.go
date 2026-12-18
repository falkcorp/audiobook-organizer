// file: internal/plugins/maintenance/fragment_title_guard.go
// guid: 1aa07beb-408a-4d15-9f2a-b0ac4002b0c3

package maintenance

import (
	"fmt"
	"path/filepath"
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

var fragGenreWords = map[string]bool{"litrpg": true, "gamelit": true, "novel": true, "series": true, "saga": true, "adventure": true}

// fragTitleWords is the set of a title's words that can name a work: three or
// more letters or digits, not a stop word, not a bare number.
func fragTitleWords(title string) map[string]bool {
	return fragTokens(title, true)
}

func fragTokens(title string, filterGenre bool) map[string]bool {
	out := map[string]bool{}
	for _, w := range strings.FieldsFunc(strings.ToLower(title), func(r rune) bool {
		return !unicode.IsLetter(r) && !unicode.IsDigit(r)
	}) {
		if len(w) < 3 || fragTitleStopWords[w] || (filterGenre && fragGenreWords[w]) || strings.IndexFunc(w, func(r rune) bool { return !unicode.IsDigit(r) }) < 0 {
			continue
		}
		out[w] = true
	}
	return out
}

func fragMainTitle(title string) string {
	title, _, _ = strings.Cut(title, ": ")
	title = strings.TrimSpace(title)
	for len(title) > 0 {
		var start int
		switch title[len(title)-1] {
		case ')':
			start = strings.LastIndex(title, "(")
		case ']':
			start = strings.LastIndex(title, "[")
		default:
			return title
		}
		if start <= 0 {
			return title
		}
		title = strings.TrimSpace(title[:start])
	}
	return title
}

func fragWorkWords(title string) map[string]bool {
	if metadata.IsChapterOnlyTitle(title) || metadata.IsUnsearchableTitle(title) || boilerplate.IsBoilerplateTitle(title) {
		return nil
	}
	return fragTitleWords(fragMainTitle(title))
}

func fragWordsOverlap(a, b map[string]bool) bool {
	for word := range a {
		if b[word] {
			return true
		}
	}
	return false
}

// Treat only positive contradictions as evidence against an unnamed chapter.
// A generic storage folder or an absent credit cannot identify another work.
func fragTitleMismatch(lib *fragLibrary, c *fragCandidate, parentID string) string {
	p, ok := lib.books[parentID]
	if !ok {
		return ""
	}
	pw := fragTitleWords(fragMainTitle(p.Title))
	ft := c.Book.Title
	if fw := fragWorkWords(ft); len(fw) > 0 {
		if fragWordsOverlap(fw, pw) {
			return ""
		}
		return fmt.Sprintf("fragment %s is titled %q and its parent %s %q: the titles share no word, so check the parent before folding the fragment in", c.Book.ID, ft, parentID, p.Title)
	}
	// A suffix or genre filter can erase every token. Preserve an existing
	// mismatch rather than silently making a formerly held row applicable.
	if !metadata.IsChapterOnlyTitle(ft) && !metadata.IsUnsearchableTitle(ft) && !boilerplate.IsBoilerplateTitle(ft) {
		if original := fragTokens(ft, false); len(original) > 0 && !fragWordsOverlap(original, fragTokens(p.Title, false)) {
			return fmt.Sprintf("fragment %q and parent %q share no word", ft, p.Title)
		}
	}
	if lib.authorName(c.Book) != "" && lib.authorName(p) != "" && !lib.sameFragAuthor(lib.realAuthorID(c.Book, filepath.Dir(c.File.Path)), lib.realAuthorID(p, "")) {
		return fmt.Sprintf("fragment %s credits %q but parent %s credits %q", c.Book.ID, lib.authorName(c.Book), parentID, lib.authorName(p))
	}
	if len(pw) == 0 {
		return ""
	}
	if a := fragWorkWords(c.File.Album); len(a) > 0 {
		if !fragWordsOverlap(a, pw) {
			return fmt.Sprintf("fragment album %q and parent %q share no word", c.File.Album, p.Title)
		}
		return ""
	}
	for _, path := range []string{c.ImportPath, c.File.Path} {
		folder := filepath.Base(filepath.Dir(path))
		if fragNameKey(folder) == fragNameKey(lib.authorName(c.Book)) || fragNameKey(folder) == fragNameKey(lib.authorName(p)) {
			continue
		}
		words := fragWorkWords(folder)
		for _, generic := range []string{"audio", "books", "audiobooks", "library", "downloads", "incoming", "import", "unknown", "files", "music", "complete"} {
			delete(words, generic)
		}
		if len(words) < 2 {
			continue
		}
		if !fragWordsOverlap(words, pw) {
			return fmt.Sprintf("fragment folder %q and parent %q share no word", folder, p.Title)
		}
		return ""
	}
	return ""
}

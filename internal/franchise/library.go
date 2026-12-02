// file: internal/franchise/library.go
// version: 1.0.0
// guid: 7c3e91d4-52ab-4f08-b6d7-a14e0c9f3b25
// last-edited: 2026-12-02

package franchise

import (
	"regexp"
	"strings"
	"sync/atomic"
	"unicode"
)

// BattlestarGalactica is the franchise id of the owner-manual Battlestar
// Galactica library. Unlike Doctor Who / Big Finish / Torchwood it has no
// range terms and no census yet; it is held by series, title, path and credit
// text alone, through the Library list below.
const BattlestarGalactica = "battlestar-galactica"

// libraryTerm is the Term id a Library hit carries (Hit.Term).
const libraryTerm = "library"

// Library is an owner-manual library recognised by words alone: any value
// containing one of Terms as whole words (case-insensitive, any run of space,
// ".", "_" or "-" between the words of a term) names Franchise. It is the
// list the owner-manual guards read for libraries that have no census range
// terms of their own.
//
// A Library hit is a non-core hit, so the Repairs title rule (MatchTitle)
// counts it as well as the bulk-apply guard (Matches), and Detect reports a
// title it names as weak (not enough to tag without reading the row) and a
// series, path or credit it names as strong.
type Library struct {
	// Franchise is the id the library is tagged as (FranchiseTagPrefix +
	// Franchise) and classified under.
	Franchise string
	// Terms are the words or phrases that name the library. Empty terms are
	// ignored.
	Terms []string
}

// defaultLibraries is the production list.
//
// "Galactica" and "Battlestar" are each a term on their own: a book can sit in
// the series, or in a folder, under either word alone ("Battlestar" with the
// ship's name dropped, a bare "Galactica" folder). Both are distinctive words;
// the matcher fails toward holding, as for every owner-manual library.
var defaultLibraries = []Library{
	{Franchise: BattlestarGalactica, Terms: []string{"battlestar", "galactica"}},
}

// DefaultLibraries returns a copy of the production Library list, so a test can
// build a value from the list's own terms instead of spelling the names out.
func DefaultLibraries() []Library {
	out := make([]Library, len(defaultLibraries))
	for i, l := range defaultLibraries {
		out[i] = Library{Franchise: l.Franchise, Terms: append([]string(nil), l.Terms...)}
	}
	return out
}

// compiledLibrary is one Library ready to match.
type compiledLibrary struct {
	franchise string
	re        *regexp.Regexp
	// anchors: at least one occurs, lowercased, in every text re matches
	// (the first word of each term). nil means the prefilter cannot be used
	// (a non-ASCII term) and re always runs.
	anchors []string
}

// librarySet is the immutable snapshot MatchAll reads. It is swapped whole, so
// a reader never sees a half-built list.
type librarySet struct {
	libs []compiledLibrary
	tags map[string]bool
}

var activeLibraries atomic.Pointer[librarySet]

func init() { activeLibraries.Store(compileLibraries(defaultLibraries)) }

// wordSep is what may sit between the words of one term.
const wordSep = `[\s._-]*`

// termEdge is the boundary before and after a term: the text edge or any
// character that is not a letter or digit. It is used instead of \b so a term
// that starts or ends in punctuation still has an edge.
const (
	termStart = `(?:^|[^\p{L}\p{N}])`
	termEnd   = `(?:$|[^\p{L}\p{N}])`
)

func compileLibraries(libs []Library) *librarySet {
	set := &librarySet{tags: map[string]bool{}}
	for _, l := range libs {
		if l.Franchise == "" {
			continue
		}
		var alts, anchors []string
		anchored := true
		for _, term := range l.Terms {
			words := strings.Fields(Fold(term))
			if len(words) == 0 {
				continue
			}
			quoted := make([]string, len(words))
			for i, w := range words {
				quoted[i] = regexp.QuoteMeta(w)
			}
			alts = append(alts, strings.Join(quoted, wordSep))
			first := strings.ToLower(words[0])
			if !isASCII(first) {
				anchored = false
			}
			anchors = append(anchors, first)
		}
		if len(alts) == 0 {
			continue
		}
		if !anchored {
			anchors = nil
		}
		set.libs = append(set.libs, compiledLibrary{
			franchise: l.Franchise,
			re:        regexp.MustCompile(`(?i)` + termStart + `(?:` + strings.Join(alts, "|") + `)` + termEnd),
			anchors:   anchors,
		})
		set.tags[FranchiseTagPrefix+strings.ToLower(l.Franchise)] = true
	}
	return set
}

// ReplaceLibraries swaps the Library list the matcher reads and returns a
// function that restores the previous one. It is the injection point for
// tests, which pass stand-in names instead of the production list; production
// code never calls it. Call restore from t.Cleanup. Tests that replace the
// list must not run in parallel with other tests that read the matcher.
func ReplaceLibraries(libs []Library) (restore func()) {
	prev := activeLibraries.Swap(compileLibraries(libs))
	return func() { activeLibraries.Store(prev) }
}

// matchLibraries returns one hit per Library whose terms occur in the value.
// f is the folded text, lc its lowercase form ("" when filter is false).
func matchLibraries(f, lc string, filter bool) []Hit {
	var out []Hit
	for _, l := range activeLibraries.Load().libs {
		if filter && l.anchors != nil && !anchorsIn(lc, l.anchors) {
			continue
		}
		loc := l.re.FindStringIndex(f)
		if loc == nil {
			continue
		}
		text := strings.TrimFunc(f[loc[0]:loc[1]], func(r rune) bool {
			return !unicode.IsLetter(r) && !unicode.IsDigit(r)
		})
		out = append(out, Hit{Franchise: l.franchise, Term: libraryTerm, Text: text})
	}
	return out
}

// isLibraryTag reports whether a lowercased, trimmed tag is the franchise tag
// of a Library.
func isLibraryTag(tag string) bool { return activeLibraries.Load().tags[tag] }

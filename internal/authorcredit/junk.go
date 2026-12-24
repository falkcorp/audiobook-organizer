// file: internal/authorcredit/junk.go
// guid: 31114410-f554-47b6-9c23-e35d2670e057

package authorcredit

import (
	"regexp"
	"sort"
	"strings"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// JunkContext is what an existing author credit is judged against when an
// owner-picked metadata match decides whether to replace it (owner decision
// 2026-12-16, "Fix the junk main author").
type JunkContext struct {
	// MatchAuthors are the picked match's author names. A credit that agrees
	// with one of them is a real person, never junk.
	MatchAuthors []string
	// Narrators are the book's and the match's narrator names. A combined
	// narrator string ("A, B & C") is split here.
	Narrators []string
	// Names are the book's title, series name and folder name, and the
	// match's title and series: a credit equal to one of them (case, space
	// and punctuation ignored) came from a path or tag, not a person.
	Names []string
}

// hostRe is a bare host name ("kickass.to", "www.example.com") with a common
// top-level domain. The list keeps dotted initials out: "r.a.salvatore" ends in
// no TLD from it.
var hostRe = regexp.MustCompile(`^(?:www\.)?[a-z0-9-]+(?:\.[a-z0-9-]+)*\.(?:com|org|net|to|io|me|info|ru|cc|ws|se|co|uk|de|nz|xyz|biz|tv|us|eu|in|ch|li|is|ag|am|fm|sx|lt|pw|gg|cx|nl|fr|it|es|pl|cz|top|site|online|club)$`)

// junkWords are tokens that path splitting turns into author credits.
var junkWords = map[string]bool{"user": true, "users": true, "uploader": true, "torrent": true, "torrents": true}

// IsURLCredit reports a credit that is a piece of a URL: a scheme
// ("https:", "http://..."), a host ("kickass.to"), or a path word ("user").
func IsURLCredit(name string) bool {
	s := strings.ToLower(strings.TrimSpace(name))
	if s == "" {
		return false
	}
	if strings.Contains(s, "://") || s == "http:" || s == "https:" || s == "http" || s == "https" {
		return true
	}
	return hostRe.MatchString(s) || junkWords[s]
}

// isHardJunk is junk whatever the match says: a URL piece, a bracketed
// segment ("GraphicAudio [Seth Ring]": a label with the author in brackets,
// which util.AuthorAgrees would otherwise take for Seth Ring), or a name
// personname calls dirty (publishers, rights lines).
func isHardJunk(name string) bool {
	if IsURLCredit(name) {
		return true
	}
	if strings.ContainsAny(name, "[]{}") {
		return true
	}
	return personname.IsDirtyAuthorName(name)
}

// AgreesWithMatch reports a credit naming one of the match's authors. Many
// matches carry all their authors in one string ("Brandon Sanderson, Mary
// Robinette Kowal"), so each name in it counts.
// util.AuthorAgrees passes any heard name of three characters or fewer, so a
// short credit must equal the match author letter for letter instead.
func AgreesWithMatch(name string, match []string) bool {
	key := LettersKey(name)
	for _, m := range matchNames(match) {
		if key != "" && key == LettersKey(m) {
			return true
		}
		if len(strings.TrimSpace(name)) > 3 && util.AuthorAgrees(m, name) {
			return true
		}
	}
	return false
}

// matchNames is match plus the single names inside each combined string. The
// whole string stays: a split "Surname, First" or title would lose it.
func matchNames(match []string) []string {
	out := append([]string(nil), match...)
	for _, m := range match {
		if parts := LooseParts(m); len(parts) > 1 && !OnePersonShape(m) {
			out = append(out, parts...)
		}
	}
	return out
}

// SplitNarrators splits "A, B & C" / "A and B" into names.
func SplitNarrators(s string) []string {
	s = strings.NewReplacer(" & ", ",", " and ", ",", ";", ",").Replace(s)
	var out []string
	for p := range strings.SplitSeq(s, ",") {
		if p = strings.TrimSpace(p); p != "" {
			out = append(out, p)
		}
	}
	return out
}

// readerCreditRe is a credit that says itself it names a reader: "Narrated by:
// X", "read by narrator", "X (narrator)". The suffix form takes one name only,
// so "Author, Reader (narrator)" does not match.
var readerCreditRe = regexp.MustCompile(`(?i)^\s*(?:(?:read|narrated|performed)\s+by\b|[^,;&/]+\(\s*(?:narrator|reader)\s*\)\s*$)`)

// byRe counts the "by" phrases of a credit: "Read by X, written by Y" names an
// author too.
var byRe = regexp.MustCompile(`(?i)\bby\b`)

func isReaderCredit(name string) bool {
	return readerCreditRe.MatchString(name) && len(byRe.FindAllString(name, 2)) < 2
}

// parenRe is a parenthesized note in a title or series name ("(Unabridged)").
var parenRe = regexp.MustCompile(`\([^()]*\)`)

// isSlashPiece reports a one-word credit that is one side of a slash in a
// title, series or folder name: "Rose" of "Rose/House (Unabridged)", which path
// splitting takes for a folder. A longer piece can be a real co-author
// ("Stephen King/Peter Straub") and is not judged.
func isSlashPiece(credit, name string) bool {
	if !IsSingleWord(credit) || !strings.Contains(name, "/") {
		return false
	}
	key := LettersKey(credit)
	for piece := range strings.SplitSeq(parenRe.ReplaceAllString(name, ""), "/") {
		if key != "" && LettersKey(piece) == key {
			return true
		}
	}
	return false
}

// Why JunkReason calls a credit junk.
const (
	// JunkNotAName: a URL piece, a bracketed label, a publisher line or no letters.
	JunkNotAName = "not_a_name"
	// JunkNarrator: the name of the book's or the match's narrator, or a credit
	// that says it is a reader's ("Narrated by X").
	JunkNarrator = "narrator"
	// JunkTitle: the book's title, series or folder name.
	JunkTitle = "title"
)

// junkReason says which rule makes an existing author credit junk an
// owner-picked match may drop, or "" for a credit that is not junk:
//
//   - hard junk (isHardJunk), whatever the match says;
//   - a credit worded as a reader's (isReaderCredit), whatever the match says:
//     when the author reads their own book the match credits them by name;
//   - otherwise, never a name that agrees with one of the match's authors (an
//     author who narrates their own book stays);
//   - a narrator's name, or a title, series or folder name (LettersKey
//     equality: "TheEdgeofWorlds" is "The Edge of Worlds"), or one word a slash
//     cut off such a name (isSlashPiece).
func junkReason(name string, ctx JunkContext) string {
	if strings.TrimSpace(name) == "" {
		return ""
	}
	if isHardJunk(name) {
		return JunkNotAName
	}
	if isReaderCredit(name) {
		return JunkNarrator
	}
	if AgreesWithMatch(name, ctx.MatchAuthors) {
		return ""
	}
	key := LettersKey(name)
	if key == "" {
		return JunkNotAName
	}
	for _, n := range ctx.Narrators {
		for _, one := range SplitNarrators(n) {
			if LettersKey(one) == key {
				return JunkNarrator
			}
		}
	}
	for _, n := range ctx.Names {
		if LettersKey(n) == key || isSlashPiece(name, n) {
			return JunkTitle
		}
	}
	return ""
}

// JunkCredits judges a book's credit names together and returns one verdict
// per name. It is junkReason plus one rule that needs the whole list: when
// any credit is a URL piece, the credits were split from a link
// ("https://kickass.to/user/Morrogoth"), so a single-word credit beside it
// that does not agree with the match is the uploader's handle and junk too.
func JunkCredits(names []string, ctx JunkContext) []bool {
	out := make([]bool, len(names))
	for i, why := range JunkReasons(names, ctx) {
		out[i] = why != ""
	}
	return out
}

// JunkReasons is JunkCredits with each verdict's reason, "" for a credit that
// is kept.
func JunkReasons(names []string, ctx JunkContext) []string {
	out := make([]string, len(names))
	fromURL := false
	for i, n := range names {
		out[i] = junkReason(n, ctx)
		if IsURLCredit(n) {
			fromURL = true
		}
	}
	if fromURL {
		for i, n := range names {
			if out[i] == "" && IsSingleWord(n) && !AgreesWithMatch(n, ctx.MatchAuthors) {
				out[i] = JunkNotAName
			}
		}
	}
	return out
}

// isAuthorRole reports a credit row in the author role (empty is the legacy
// spelling of it). Other roles (translator, editor) are never judged junk.
func isAuthorRole(role string) bool { return role == "" || role == "author" }

// ReplaceJunkCredits is AddCredits for an OWNER-PICKED apply on a book with
// junk credits (owner decision 2026-12-16): the match's authors become the
// first credits, in the match's order, so authors[0] is the primary; every
// author-role credit whose id is in junk is dropped; every other existing
// credit stays, after them, in its old order. A book whose primary lives only
// in its AuthorID is judged with that primary as its one credit, and a junk
// primary the join does not list is dropped like a listed one.
//
// When no existing credit is junk it is exactly AddCredits: the rule only
// replaces junk, real people are still added to, never displaced. removed
// lists the dropped author ids, in their old order.
func ReplaceJunkCredits(cur []database.BookAuthor, bookID string, primary *int, authors []database.Author, junk map[int]bool) (next []database.BookAuthor, removed []int, changed bool) {
	base := append([]database.BookAuthor(nil), cur...)
	if len(base) == 0 && primary != nil && *primary > 0 {
		base = append(base, database.BookAuthor{BookID: bookID, AuthorID: *primary, Role: "author", Position: 0})
	}
	anyJunk := false
	primaryListed := primary == nil || *primary <= 0
	for _, ba := range base {
		primaryListed = primaryListed || ba.AuthorID == *primary
	}
	if !primaryListed && junk[*primary] {
		anyJunk = true
		removed = append(removed, *primary)
	}
	for _, ba := range base {
		if isAuthorRole(ba.Role) && junk[ba.AuthorID] {
			anyJunk = true
			break
		}
	}
	if !anyJunk || len(authors) == 0 {
		next, changed = AddCredits(cur, bookID, primary, authors)
		return next, nil, changed
	}
	sort.SliceStable(base, func(i, j int) bool { return base[i].Position < base[j].Position })
	matched := map[int]bool{}
	for _, a := range authors {
		if matched[a.ID] {
			continue
		}
		matched[a.ID] = true
		next = append(next, database.BookAuthor{BookID: bookID, AuthorID: a.ID, Role: "author", Position: len(next)})
	}
	for _, ba := range base {
		if isAuthorRole(ba.Role) && matched[ba.AuthorID] {
			continue
		}
		if isAuthorRole(ba.Role) && junk[ba.AuthorID] {
			removed = append(removed, ba.AuthorID)
			continue
		}
		ba.BookID = bookID
		ba.Position = len(next)
		next = append(next, ba)
	}
	return next, removed, !sameCredits(cur, next)
}

// sameCredits reports whether two joins credit the same authors in the same
// roles and positions.
func sameCredits(a, b []database.BookAuthor) bool {
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i].AuthorID != b[i].AuthorID || a[i].Role != b[i].Role || a[i].Position != b[i].Position {
			return false
		}
	}
	return true
}

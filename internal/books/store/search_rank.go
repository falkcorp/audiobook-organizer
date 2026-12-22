// file: internal/books/store/search_rank.go
// guid: a46bc2cf-3cc2-4402-b32f-c2fba2c7c95c

package store

import (
	"container/heap"
	"sort"
	"strings"
	"unicode"
	"unicode/utf8"

	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// Relevance tiers for the SearchBooks substring predicate, best first.
//
// Before these existed, SearchBooks returned the FIRST `limit` matches in
// book-ULID (creation) order and stopped. ABS search has no pagination, so on
// production q="Roll" returned "The Silas Kane Scrolls" and "The Apocalypse
// Troll" and never reached the book titled exactly "Roll" — and the newest
// books were the likeliest to be cut. Ranking happens before offset and limit
// are applied, so the cut drops the least relevant matches, never arbitrary
// ones.
const (
	SearchTierExactTitle  = 0 // normalized title equals the query
	SearchTierTitlePrefix = 1 // title starts with the query
	SearchTierTitleWord   = 2 // query is a whole word / word sequence in the title
	SearchTierTitleSubstr = 3 // query is somewhere inside the title
	SearchTierAuthor      = 4 // only the primary author's name matches
	SearchTierNarrator    = 5 // only the narrator matches
)

// SearchRank is one match's sort key. Order: Tier ascending, then TitleLen
// ascending (a shorter title is a closer match for the same tier), then ID
// ascending. ID is unique, so the order is total and deterministic: the memdb
// scan, the Pebble disk scan and the scoped service fallback return the same
// rows in the same order for the same data, and offset paging over it is stable.
type SearchRank struct {
	Tier     int
	TitleLen int
	ID       string
}

// Less reports whether r sorts before o.
func (r SearchRank) Less(o SearchRank) bool {
	if r.Tier != o.Tier {
		return r.Tier < o.Tier
	}
	if r.TitleLen != o.TitleLen {
		return r.TitleLen < o.TitleLen
	}
	return r.ID < o.ID
}

// SubstringSearchRank is THE SearchBooks predicate plus a relevance tier: a
// whole-query substring match over title, primary-author name and narrator, and
// the single copy shared by the Pebble disk scan, the memdb scan and the
// audiobooks service's author_id/series_id-scoped fallback search, so all three
// decide "does this book match" identically. ok is false when the book does not
// match.
//
// authorNames maps author id to util.NormalizeAuthor(name) (lower + whitespace
// collapse); lowerQuery is strings.ToLower(query). The author branch matches the
// query in either form: as typed (lower-cased) OR run through the same
// util.NormalizeAuthor the stored side used, so a query carrying a tab or NBSP
// finds "bruce wayne" and a query typed in the stored form still hits. Title and
// narrator compare against a bare strings.ToLower. That asymmetry is
// pre-existing and kept on purpose -- see the quirk list on SearchBookIDs.
// Ranking never changes WHICH books match, only their order.
//
// An empty query matches every book (strings.Contains(x, "") is true). It gets
// one tier and a zero title length so those results stay in plain ID order, as
// they were before ranking.
func SubstringSearchRank(id, title string, narrator *string, authorID *int, authorNames map[int]string, lowerQuery string) (SearchRank, bool) {
	if lowerQuery == "" {
		return SearchRank{Tier: SearchTierExactTitle, ID: id}, true
	}
	lowerQuery = searchFold(lowerQuery)
	lt := searchFold(strings.ToLower(title))
	r := SearchRank{TitleLen: len(lt), ID: id}
	if strings.Contains(lt, lowerQuery) {
		tq := strings.TrimSpace(lowerQuery)
		tt := strings.TrimSpace(lt)
		switch {
		case lt == lowerQuery || (tq != "" && tt == tq):
			r.Tier = SearchTierExactTitle
		case strings.HasPrefix(lt, lowerQuery) || (tq != "" && strings.HasPrefix(tt, tq)):
			r.Tier = SearchTierTitlePrefix
		case containsWholeWord(lt, lowerQuery):
			r.Tier = SearchTierTitleWord
		default:
			r.Tier = SearchTierTitleSubstr
		}
		return r, true
	}
	if tier, ok := WordSearchTier(lt, lowerQuery); ok {
		r.Tier = tier
		return r, true
	}
	if authorID != nil {
		if name, ok := authorNames[*authorID]; ok && (authorMatchesQuery(searchFold(name), lowerQuery) || matchesByWords(name, lowerQuery)) {
			r.Tier = SearchTierAuthor
			return r, true
		}
	}
	if narrator != nil {
		ln := searchFold(strings.ToLower(*narrator))
		if strings.Contains(ln, lowerQuery) || matchesByWords(ln, lowerQuery) {
			r.Tier = SearchTierNarrator
			return r, true
		}
	}
	return SearchRank{}, false
}

// WordSearchTier matches a lower-cased name against a lower-cased query with
// punctuation set aside on both sides: "dune messiah" finds "Dune: Messiah",
// "cant hurt me" and "can’t hurt me" find "Can't Hurt Me". It is the second try,
// after the substring match on the text as written, so it only adds matches.
//
// The query has to start at the start of a word, and when it was typed with
// punctuation or a space after its last word that word has to be whole ("dune:"
// is not "dunes"). A query with fewer than two letters or digits is left to the
// substring match: without its punctuation "c++" is any title with a c in it.
// The tier is one of SearchTierExactTitle, SearchTierTitlePrefix and
// SearchTierTitleWord.
func WordSearchTier(lowerName, lowerQuery string) (int, bool) {
	q, qChanged := wordFold(lowerQuery)
	if utf8.RuneCountInString(q) < 2 {
		return 0, false
	}
	n, nChanged := wordFold(lowerName)
	if !qChanged && !nChanged {
		return 0, false // the substring match already compared exactly these
	}
	if n == q {
		return SearchTierExactTitle, true
	}
	last, _ := utf8.DecodeLastRuneInString(lowerQuery)
	wholeWord := !isFoldWordRune(last)
	for from := 0; from <= len(n)-len(q); {
		i := strings.Index(n[from:], q)
		if i < 0 {
			break
		}
		start := from + i
		end := start + len(q)
		if (start == 0 || n[start-1] == ' ') && (!wholeWord || end == len(n) || n[end] == ' ') {
			if start == 0 {
				return SearchTierTitlePrefix, true
			}
			return SearchTierTitleWord, true
		}
		from = end
	}
	return 0, false
}

func matchesByWords(lowerName, lowerQuery string) bool {
	_, ok := WordSearchTier(lowerName, lowerQuery)
	return ok
}

// wordFold keeps the words of s, one space apart: an apostrophe is dropped (can't
// and cant are one word) and any other punctuation separates words. changed is
// false, and nothing is allocated, when s holds only words and spaces: how it is
// spaced is searchFold's business, so "rock " still does not match "Punk Rock".
func wordFold(s string) (folded string, changed bool) {
	if strings.IndexFunc(s, func(r rune) bool { return r != ' ' && !isFoldWordRune(r) }) < 0 {
		return strings.TrimSpace(s), false
	}
	var b strings.Builder
	b.Grow(len(s))
	gap := false
	for _, r := range s {
		switch {
		case isFoldWordRune(r):
			if gap && b.Len() > 0 {
				b.WriteByte(' ')
			}
			gap = false
			b.WriteRune(r)
		case r == '\'' || r == '\u2018' || r == '\u2019':
		default:
			gap = true
		}
	}
	return b.String(), true
}

// isFoldWordRune is isWordRune plus combining marks, which belong to the letter
// before them.
func isFoldWordRune(r rune) bool {
	if r < utf8.RuneSelf {
		return 'a' <= r && r <= 'z' || '0' <= r && r <= '9' || 'A' <= r && r <= 'Z'
	}
	return isWordRune(r) || unicode.IsMark(r)
}

// authorMatchesQuery reports whether the stored, already-normalized author name
// contains the query. It tries the query as typed (the lower-cased fallback),
// then the query normalized by util.NormalizeAuthor -- the function that built
// the stored side -- so the two sides are compared in the same form. The
// normalized form differs from the as-typed one only for queries with
// non-ASCII-space whitespace or edge spaces, and it is trimmed: an author's
// stored name has no edge spaces, so "wayne " now finds "bruce wayne" (the
// title branch still keeps a trailing space meaningful). A query that
// normalizes to empty matches nothing. Matches only ever widen.
func authorMatchesQuery(foldedName, foldedQuery string) bool {
	if strings.Contains(foldedName, foldedQuery) {
		return true
	}
	nq := searchFold(util.NormalizeAuthor(foldedQuery))
	return nq != foldedQuery && nq != "" && strings.Contains(foldedName, nq)
}

// searchFold is the one normalization the search predicate applies to the
// query and to every compared field: an underscore reads as a space, and a run
// of spaces reads as one. Files named by tools that replace spaces carry that
// into the title ("Arcane_Chef_2__A_LitRPG_Adventure", "Rebel Stars_ Books
// 0-2"), and "arcane chef 2 a litrpg" / "stars books" must find them. Ends are
// NOT trimmed: the exact/prefix tiers already compare a trimmed form, and a
// deliberate trailing space in the query ("roll ") keeps its meaning.
//
// Strings with no underscore and no double space are returned unchanged
// without allocating, so the common case costs one scan.
// SearchQueryKey is the form of a substring-search query that decides its
// result: strings.ToLower, then searchFold. Two queries with the same key
// match the same books in the same order on every substring path (memdb scan,
// disk scan, scoped fallback), so a result cache may share one entry between
// them; queries with different keys may not share. Nothing is trimmed:
// searchFold keeps a leading or trailing space, and "rock " does not match
// "Punk Rock".
func SearchQueryKey(query string) string { return searchFold(strings.ToLower(query)) }

func searchFold(s string) string {
	if !strings.Contains(s, "_") && !strings.Contains(s, "  ") {
		return s
	}
	var b strings.Builder
	b.Grow(len(s))
	prevSpace := false
	for _, r := range s {
		if r == '_' {
			r = ' '
		}
		if r == ' ' {
			if prevSpace {
				continue
			}
			prevSpace = true
		} else {
			prevSpace = false
		}
		b.WriteRune(r)
	}
	return b.String()
}

// containsWholeWord reports whether needle occurs in s with no letter or digit
// immediately before or after it — "roll" in "rock and roll" but not in
// "scrolls". A needle that itself starts or ends with a non-word rune ("roll ")
// is still checked the same way; it simply matches less often.
func containsWholeWord(s, needle string) bool {
	for from := 0; from <= len(s)-len(needle); {
		i := strings.Index(s[from:], needle)
		if i < 0 {
			return false
		}
		start := from + i
		end := start + len(needle)
		before, after := true, true
		if start > 0 {
			r, _ := utf8.DecodeLastRuneInString(s[:start])
			before = !isWordRune(r)
		}
		if end < len(s) {
			r, _ := utf8.DecodeRuneInString(s[end:])
			after = !isWordRune(r)
		}
		if before && after {
			return true
		}
		// Advance one rune past this occurrence's start.
		_, size := utf8.DecodeRuneInString(s[start:])
		if size == 0 {
			size = 1
		}
		from = start + size
	}
	return false
}

func isWordRune(r rune) bool { return unicode.IsLetter(r) || unicode.IsDigit(r) }

// searchRanker collects ranked matches and returns the [offset, offset+limit)
// window of them in SearchRank order. It is the single place every SearchBooks
// backend applies offset and limit, so they cannot disagree about the cut.
//
// With a positive limit it keeps only the best offset+limit items in a bounded
// max-heap (worst on top), so a one-letter query that matches most of the
// library costs O(n log k) and holds k items, not every match. limit == 0 means
// "no limit" (every match, fully sorted); a negative limit returns nothing,
// which is what both scans did before ranking existed.
type searchRanker[T any] struct {
	k     int // 0 = unbounded
	items rankedHeap[T]
	none  bool
}

type rankedItem[T any] struct {
	rank SearchRank
	val  T
}

// rankedHeap is a max-heap on SearchRank: the WORST kept item is at index 0.
type rankedHeap[T any] []rankedItem[T]

func (h rankedHeap[T]) Len() int           { return len(h) }
func (h rankedHeap[T]) Less(i, j int) bool { return h[j].rank.Less(h[i].rank) }
func (h rankedHeap[T]) Swap(i, j int)      { h[i], h[j] = h[j], h[i] }
func (h *rankedHeap[T]) Push(x any)        { *h = append(*h, x.(rankedItem[T])) }
func (h *rankedHeap[T]) Pop() any {
	old := *h
	n := len(old)
	it := old[n-1]
	*h = old[:n-1]
	return it
}

func newSearchRanker[T any](limit, offset int) *searchRanker[T] {
	if limit < 0 {
		return &searchRanker[T]{none: true}
	}
	if offset < 0 {
		offset = 0
	}
	r := &searchRanker[T]{}
	if limit > 0 {
		// overflow: a hostile offset; keep everything (bounded by the library)
		k := max(offset+limit, 0)
		r.k = k
	}
	return r
}

// Add offers one match. Nothing is preallocated from limit or offset: both come
// from request input (see the CodeQL note in searchBookIDs).
func (r *searchRanker[T]) Add(rank SearchRank, v T) {
	if r.none {
		return
	}
	it := rankedItem[T]{rank: rank, val: v}
	if r.k == 0 {
		r.items = append(r.items, it)
		return
	}
	if len(r.items) < r.k {
		heap.Push(&r.items, it)
		return
	}
	if rank.Less(r.items[0].rank) {
		r.items[0] = it
		heap.Fix(&r.items, 0)
	}
}

// Result returns the kept matches in rank order with the first offset dropped.
func (r *searchRanker[T]) Result(offset int) []T {
	if r.none {
		return []T{}
	}
	items := []rankedItem[T](r.items)
	sort.Slice(items, func(i, j int) bool { return items[i].rank.Less(items[j].rank) })
	if offset < 0 {
		offset = 0
	}
	if offset >= len(items) {
		return []T{}
	}
	items = items[offset:]
	out := make([]T, 0, len(items))
	for _, it := range items {
		out = append(out, it.val)
	}
	return out
}

// RankSubstringMatches filters books by the SearchBooks predicate and returns
// the matches in SearchRank order — the same order the store's SearchBooks
// returns. Used by callers that already hold a candidate set (the audiobooks
// service's scoped search) so their order agrees with the store's.
func RankSubstringMatches(books []Book, authorNames map[int]string, lowerQuery string) []Book {
	r := newSearchRanker[Book](0, 0)
	for i := range books {
		b := &books[i]
		if rank, ok := SubstringSearchRank(b.ID, b.Title, b.Narrator, b.AuthorID, authorNames, lowerQuery); ok {
			r.Add(rank, *b)
		}
	}
	return r.Result(0)
}

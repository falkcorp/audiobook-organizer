// file: internal/books/searchindex/search.go
// guid: e5d502f1-92c7-4045-ab82-4dcb1fdfea09

package searchindex

import (
	"context"
	"errors"
	"fmt"

	"github.com/blevesearch/bleve/v2/search/query"
	"github.com/falkcorp/mediacore/storage/index"
)

// Searcher is books' library search over the core full-text index (F7-09):
// what HEAD's search.BleveIndex answered for the search, playlist, collection,
// facet and metrics callers, on index.Index. It takes the bleve query trees
// HEAD's translator builds (search.TranslateQuery, search.MixedQuery, a scope
// of book IDs) and compiles them with Convert, so every rule of HEAD's
// translation stays HEAD's own.
//
// Errors from the index keep their identity, so a caller classifies them with
// Dispose: index.ErrTooBroad is a 400-class "narrow your search", and
// index.ErrDegraded falls back. A nil *Searcher is a server with no index: it is
// never Searchable and its reads fail with ErrNoIndex.
type Searcher struct {
	idx index.Index
}

// ErrNoIndex is a read through a nil Searcher (no index was opened).
var ErrNoIndex = fmt.Errorf("searchindex: no full-text index is open: %w", index.ErrDegraded)

// NewSearcher is the Searcher over idx; nil for a nil idx.
func NewSearcher(idx index.Index) *Searcher {
	if idx == nil {
		return nil
	}
	return &Searcher{idx: idx}
}

// Index is the index under s, nil for a nil s.
func (s *Searcher) Index() index.Index {
	if s == nil {
		return nil
	}
	return s.idx
}

// State is the index's serving state; index.Degraded for a nil s.
func (s *Searcher) State() index.State {
	if s == nil {
		return index.Degraded
	}
	return s.idx.State()
}

// Searchable reports whether a search may be answered from the index: it is
// open and Ready. A Rebuilding index does not yet cover the library (a miss
// is not "no such book") and a Degraded one cannot answer, so callers serve
// their substring fallback instead, as HEAD did while its index rebuilt.
func (s *Searcher) Searchable() bool { return s.State() == index.Ready }

// scopePageSize is the page size of a scope filtered outside the query.
const scopePageSize = 1000

// IDs runs q, a bleve tree as HEAD builds it, and returns one page of matching
// book IDs, best score first, and the total match count.
//
// A DocIDQuery that is the whole query or a top-level conjunct is HEAD's scope
// (a restrict list, the tag scope). A scope of up to maxIDTerms IDs is a term
// set in the query; a larger one is applied to the hits instead, walking every
// match of the rest of the query in score order, so the page and the total
// are exact either way.
func (s *Searcher) IDs(ctx context.Context, q query.Query, from, size int) ([]string, uint64, error) {
	if s == nil {
		return nil, 0, ErrNoIndex
	}
	scope, rest := splitScope(q)
	if scope == nil || len(scope) <= maxIDTerms {
		iq, err := s.compile(rest)
		if err != nil {
			return nil, 0, err
		}
		if scope != nil {
			ids, err := idsQuery(scope)
			if err != nil {
				return nil, 0, err
			}
			iq = index.And(iq, ids)
		}
		res, err := s.idx.Search(ctx, iq, index.Page{From: from, Size: size})
		if err != nil {
			return nil, 0, err
		}
		return hitIDs(res.Hits), res.Total, nil
	}
	iq, err := s.compile(rest)
	if err != nil {
		return nil, 0, err
	}
	in := make(map[string]bool, len(scope))
	for _, id := range scope {
		in[id] = true
	}
	var kept []string
	err = s.walk(ctx, iq, func(ids []string) {
		for _, id := range ids {
			if in[id] {
				kept = append(kept, id)
			}
		}
	})
	if err != nil {
		return nil, 0, err
	}
	total := uint64(len(kept))
	if from >= len(kept) {
		return []string{}, total, nil
	}
	kept = kept[from:]
	if size > 0 && size < len(kept) {
		kept = kept[:size]
	}
	return kept, total, nil
}

// AllIDs returns every book matching q. While the match set fits the engine's
// result window it is read in one search, in score order, as HEAD read it.
// Past the window, the set is walked in book-ID ranges (FieldBookID prefixes,
// each small enough for one page) and comes back ordered by ID: every match,
// never a truncated list. Callers that need an order sort the result.
func (s *Searcher) AllIDs(ctx context.Context, q query.Query) ([]string, error) {
	if s == nil {
		return nil, ErrNoIndex
	}
	scope, rest := splitScope(q)
	if scope != nil && len(scope) > maxIDTerms {
		ids, _, err := s.IDs(ctx, q, 0, 0)
		if err != nil {
			return nil, err
		}
		return ids, nil
	}
	iq, err := s.compile(rest)
	if err != nil {
		return nil, err
	}
	if scope != nil {
		ids, err := idsQuery(scope)
		if err != nil {
			return nil, err
		}
		iq = index.And(iq, ids)
	}
	var out []string
	err = s.walk(ctx, iq, func(ids []string) { out = append(out, ids...) })
	return out, err
}

// Count is the number of documents in the index (HEAD's DocCount).
func (s *Searcher) Count(ctx context.Context) (uint64, error) {
	if s == nil {
		return 0, ErrNoIndex
	}
	return s.idx.Count(ctx, index.All())
}

// FacetCounts is HEAD's FacetCounts: value -> count over every document for
// genre, language and tags; size caps the values per facet (<= 0 is 200). A
// facet with no values is an empty map, never nil.
func (s *Searcher) FacetCounts(ctx context.Context, size int) (genres, languages, tags map[string]int, err error) {
	if s == nil {
		return nil, nil, nil, ErrNoIndex
	}
	if size <= 0 {
		size = 200
	}
	res, err := s.idx.Facets(ctx, index.All(), FacetFields, size)
	if err != nil {
		return nil, nil, nil, err
	}
	counts := func(field string) map[string]int {
		out := map[string]int{}
		for _, v := range res[field] {
			out[v.Term] = v.Count
		}
		return out
	}
	return counts(FieldGenre), counts(FieldLanguage), counts(FieldTags), nil
}

// compile is Convert with a bare match-all as index.All.
func (s *Searcher) compile(q query.Query) (index.Query, error) {
	if q == nil {
		return index.All(), nil
	}
	iq, all, err := convert(q)
	if err != nil {
		return nil, err
	}
	if all {
		return index.All(), nil
	}
	return iq, nil
}

// Convert compiles a bleve query tree, as HEAD's translator and its callers
// build it, onto the index contract. matchAll reports a tree that constrains
// nothing. A shape the contract cannot express with HEAD's meaning is
// ErrNotExpressible.
func Convert(q query.Query) (iq index.Query, matchAll bool, err error) { return convert(q) }

// splitScope takes HEAD's scope off q: the IDs of every DocIDQuery that is q
// itself or a conjunct of q, nested conjunctions flattened (a scope ANDed onto
// a query that already carried one), intersected; and q without them. scope is
// nil when q has none.
func splitScope(q query.Query) (scope []string, rest query.Query) {
	var others []query.Query
	var found bool
	var walk func(q query.Query)
	walk = func(q query.Query) {
		switch v := q.(type) {
		case *query.DocIDQuery:
			scope, found = intersect(scope, v.IDs), true
		case *query.ConjunctionQuery:
			for _, c := range v.Conjuncts {
				walk(c)
			}
		default:
			others = append(others, q)
		}
	}
	walk(q)
	if !found {
		return nil, q
	}
	switch len(others) {
	case 0:
		return scope, query.NewMatchAllQuery()
	case 1:
		return scope, others[0]
	}
	return scope, query.NewConjunctionQuery(others)
}

// intersect is b on the first call (a nil a), else the IDs in both.
func intersect(a, b []string) []string {
	if a == nil {
		return append([]string{}, b...)
	}
	in := make(map[string]bool, len(b))
	for _, id := range b {
		in[id] = true
	}
	out := []string{}
	for _, id := range a {
		if in[id] {
			out = append(out, id)
		}
	}
	return out
}

// windowSize is the most hits one search returns (the engine's result window).
const windowSize = 10000

// errIDRanges is a match set the ID ranges could not cover: an ID with a
// character outside idAlphabet.
var errIDRanges = errors.New("searchindex: the book IDs matching the search could not be walked in ranges")

// idAlphabet is the characters a lowercased book ID is made of (ULIDs and
// UUIDs, and HEAD's older numeric and dashed IDs).
const idAlphabet = "0123456789abcdefghijklmnopqrstuvwxyz-_"

// walk hands every match of q to emit. A match set that fits one page is one
// search in score order; a larger one is split by FieldBookID prefix until
// each range fits, and each range is read by ID.
func (s *Searcher) walk(ctx context.Context, q index.Query, emit func(ids []string)) error {
	n, err := s.idx.Count(ctx, q)
	if err != nil {
		return err
	}
	if n == 0 {
		return nil
	}
	if n <= windowSize {
		res, err := s.idx.Search(ctx, q, index.Page{Size: int(n)})
		if err != nil {
			return err
		}
		emit(hitIDs(res.Hits))
		return nil
	}
	return s.walkPrefix(ctx, q, "", n, emit)
}

// walkPrefix emits the matches of q whose ID starts with prefix; n is their
// count.
func (s *Searcher) walkPrefix(ctx context.Context, q index.Query, prefix string, n uint64, emit func(ids []string)) error {
	if n <= windowSize {
		rq := q
		if prefix != "" {
			rq = index.And(q, index.Prefix(FieldBookID, prefix))
		}
		for from := 0; from < int(n); from += scopePageSize {
			res, err := s.idx.Search(ctx, rq, index.Page{From: from, Size: min(scopePageSize, int(n)-from), SortBy: []string{"_id"}})
			if err != nil {
				return err
			}
			emit(hitIDs(res.Hits))
		}
		return nil
	}
	var covered uint64
	for _, c := range idAlphabet {
		if err := ctx.Err(); err != nil {
			return err
		}
		p := prefix + string(c)
		m, err := s.idx.Count(ctx, index.And(q, index.Prefix(FieldBookID, p)))
		if err != nil {
			return err
		}
		if m == 0 {
			continue
		}
		covered += m
		if err := s.walkPrefix(ctx, q, p, m, emit); err != nil {
			return err
		}
	}
	if covered != n {
		return fmt.Errorf("%w: %d of %d under %q", errIDRanges, covered, n, prefix)
	}
	return nil
}

func hitIDs(hits []index.Hit) []string {
	out := make([]string, len(hits))
	for i, h := range hits {
		out[i] = h.ID
	}
	return out
}

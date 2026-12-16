// file: internal/books/searchindex/search.go
// guid: e5d502f1-92c7-4045-ab82-4dcb1fdfea09

package searchindex

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"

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

// IDs runs q, a bleve tree as HEAD builds it, and returns one page of matching
// book IDs, best score first, and the total match count.
//
// A DocIDQuery that is the whole query or a top-level conjunct is HEAD's scope
// (a restrict list, the tag scope). A scope of up to maxScopeTerms IDs is a term
// set in the query; a larger one is applied to the hits instead, walking every
// match of the rest of the query, so the page and the total are exact either
// way. A page that ends past the engine's result window is cut from every
// match, walked (walk): in score order while the matches fit the window, in
// no particular order past it.
func (s *Searcher) IDs(ctx context.Context, q query.Query, from, size int) ([]string, uint64, error) {
	if s == nil {
		return nil, 0, ErrNoIndex
	}
	scope, rest := splitScope(q)
	if len(scope) <= maxScopeTerms {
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
		if from < 0 || size < 0 {
			return nil, 0, fmt.Errorf("%w: page [from %d, size %d]", index.ErrInvalidQuery, from, size)
		}
		if from+size <= windowSize {
			res, err := s.idx.Search(ctx, iq, index.Page{From: from, Size: size})
			if err != nil {
				return nil, 0, err
			}
			return hitIDs(res.Hits), res.Total, nil
		}
		// A page that ends past the engine's result window (the post-filter
		// over-fetch, a result cache build asking for the whole set): every
		// match, walked, then the page.
		var all []string
		if err := s.walk(ctx, iq, func(ids []string) { all = append(all, ids...) }); err != nil {
			return nil, 0, err
		}
		return page(all, from, size), uint64(len(all)), nil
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
	return page(kept, from, size), uint64(len(kept)), nil
}

// page is ids[from:from+size], clamped; size 0 is the rest. Never nil.
func page(ids []string, from, size int) []string {
	if from >= len(ids) {
		return []string{}
	}
	ids = ids[from:]
	if size > 0 && size < len(ids) {
		ids = ids[:size]
	}
	if ids == nil {
		return []string{}
	}
	return ids
}

// AllIDs returns every book matching q, never a truncated list, and never nil
// on success. While the match set fits the engine's result window it is read
// in one search, in score order, as HEAD read it. Past the window, the set is
// walked in ID buckets (walk) and comes back in no particular order: callers
// that need an order sort the result.
func (s *Searcher) AllIDs(ctx context.Context, q query.Query) ([]string, error) {
	if s == nil {
		return nil, ErrNoIndex
	}
	scope, rest := splitScope(q)
	if len(scope) > maxScopeTerms {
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
	out := []string{}
	if err := s.walk(ctx, iq, func(ids []string) { out = append(out, ids...) }); err != nil {
		return nil, err
	}
	return out, nil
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

// FacetCountsOf is FacetCounts over only the books in ids, read in chunks of
// maxIDTerms so a set of any size fits the engine's query bound. Every value
// of every facet is counted (no size cap), so the result can be subtracted
// from FacetCounts exactly.
func (s *Searcher) FacetCountsOf(ctx context.Context, ids []string) (genres, languages, tags map[string]int, err error) {
	if s == nil {
		return nil, nil, nil, ErrNoIndex
	}
	genres, languages, tags = map[string]int{}, map[string]int{}, map[string]int{}
	for start := 0; start < len(ids); start += maxIDTerms {
		chunk := ids[start:min(start+maxIDTerms, len(ids))]
		q, qerr := idsQuery(chunk)
		if qerr != nil {
			return nil, nil, nil, qerr
		}
		// A chunk has at most len(chunk) books, so no facet can have more
		// distinct values than that times the values per book; a generous
		// fixed cap keeps every one.
		res, ferr := s.idx.Facets(ctx, q, FacetFields, 10000)
		if ferr != nil {
			return nil, nil, nil, ferr
		}
		add := func(dst map[string]int, field string) {
			for _, v := range res[field] {
				dst[v.Term] += v.Count
			}
		}
		add(genres, FieldGenre)
		add(languages, FieldLanguage)
		add(tags, FieldTags)
	}
	return genres, languages, tags, nil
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

// maxScopeTerms is the most scope IDs IDs and AllIDs put in the query as
// terms. It is half of maxIDTerms: a scope has an exact alternative (filtering
// the walked matches), so it leaves the rest of the query most of the engine's
// node budget instead of risking a query refused as too large.
const maxScopeTerms = maxIDTerms / 2

// windowSize is the most hits one search returns (the engine's result window).
const windowSize = 10000

// errIDRanges is a match set the ID buckets could not cover: a bucket past
// the result window on its own (a library of tens of millions of books), or
// documents without a bucket (an index built before FieldIDBucket, which the
// mapping version rebuilds).
var errIDRanges = errors.New("searchindex: the book IDs matching the search could not be walked in buckets")

// maxBucketGroup bounds the buckets one search of a walk ORs together, well
// inside the engine's query-node cap with the caller's query beside it.
const maxBucketGroup = 256

// walk hands every match of q to emit. A match set that fits the engine's
// result window is one search, in score order. A larger one is read in
// ID buckets (FieldIDBucket): one facet count of q's matches per bucket, then
// buckets packed greedily into groups of at most a window's matches, one
// search per group. Every term in the walk is an exact bucket Term, so no
// search expands past the engine's term cap however large the library, and a
// walk of n matches takes about n/windowSize searches.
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
	facets, err := s.idx.Facets(ctx, q, []string{FieldIDBucket}, IDBuckets)
	if err != nil {
		return err
	}
	buckets := facets[FieldIDBucket]
	slices.SortFunc(buckets, func(a, b index.FacetValue) int { return strings.Compare(a.Term, b.Term) })
	var (
		group   []index.Query
		inGroup int
		covered uint64
	)
	flush := func() error {
		if len(group) == 0 {
			return nil
		}
		res, err := s.idx.Search(ctx, index.And(q, index.Or(group...)), index.Page{Size: inGroup})
		if err != nil {
			return err
		}
		emit(hitIDs(res.Hits))
		group, inGroup = group[:0], 0
		return nil
	}
	for _, b := range buckets {
		if err := ctx.Err(); err != nil {
			return err
		}
		if b.Count > windowSize {
			return fmt.Errorf("%w: bucket %s holds %d matches", errIDRanges, b.Term, b.Count)
		}
		if inGroup+b.Count > windowSize || len(group) == maxBucketGroup {
			if err := flush(); err != nil {
				return err
			}
		}
		group = append(group, index.Term(FieldIDBucket, b.Term))
		inGroup += b.Count
		covered += uint64(b.Count)
	}
	if err := flush(); err != nil {
		return err
	}
	if covered != n {
		return fmt.Errorf("%w: the buckets hold %d of %d matches", errIDRanges, covered, n)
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

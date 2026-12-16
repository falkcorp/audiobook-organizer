// file: internal/audiobooks/service_facets.go
// guid: 7d2b1c4e-8f3a-4b6d-9e0c-1a2b3c4d5e6f

// AudiobookService.FacetCounts (INIT-4 T4) — a thin wrapper around
// BleveIndex.FacetCounts giving the /audiobooks/facets response optional
// genre/language/tag value->count maps. Deliberately its own file (not
// service_query.go, which owns searchWithBleve) per the task-04 brief: this
// surface is additive and independently owned so sibling tasks touching
// service_query.go don't collide with it.

package audiobooks

import (
	"context"
	"errors"
)

// ErrSearchIndexUnavailable indicates the Bleve index is not open yet (e.g.
// early startup, before Server.Start finishes opening it). Mirrors
// internal/playlist/evaluator.go's sentinel of the same name; defined
// locally rather than imported so this package doesn't take a dependency on
// internal/playlist for a single error value. Callers fail open to a
// DB-distinct-only response rather than surfacing a 500.
var ErrSearchIndexUnavailable = errors.New("search index not yet available")

// FacetCounts returns value->count maps for the genre, language, and tags
// keyword fields via the Bleve index. Returns ErrSearchIndexUnavailable
// when the index hasn't been wired in yet (SetSearchIndex not called, or
// called with nil) — never a panic, never a partial/inconsistent result.
func (svc *AudiobookService) FacetCounts() (genres, languages, tags map[string]int, err error) {
	// A rebuilding index would report counts for only the books indexed so
	// far; that is a partial result, so it is unavailable too.
	if !svc.bleveSearchable() {
		return nil, nil, nil, ErrSearchIndexUnavailable
	}
	return svc.searchIndex.FacetCounts(context.Background(), 0)
}

// FacetCountsExcluding is FacetCounts less the books ex holds: the counts an
// audience that may not see those books gets. A value left at zero is
// dropped, so a genre, language or tag only hidden books carry never shows.
func (svc *AudiobookService) FacetCountsExcluding(ex *Excluded) (genres, languages, tags map[string]int, err error) {
	genres, languages, tags, err = svc.FacetCounts()
	if err != nil || ex == nil || len(ex.Books) == 0 {
		return genres, languages, tags, err
	}
	g, l, t, err := svc.searchIndex.FacetCountsOf(context.Background(), ex.IDs())
	if err != nil {
		return nil, nil, nil, err
	}
	return subtractCounts(genres, g), subtractCounts(languages, l), subtractCounts(tags, t), nil
}

// subtractCounts returns all minus less, without the values that reach zero.
func subtractCounts(all, less map[string]int) map[string]int {
	out := make(map[string]int, len(all))
	for k, n := range all {
		if n -= less[k]; n > 0 {
			out[k] = n
		}
	}
	return out
}

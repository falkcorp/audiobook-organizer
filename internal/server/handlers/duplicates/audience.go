// file: internal/server/handlers/duplicates/audience.go
// guid: 46b46a89-e35a-4668-aa35-63a19cb1dbf3

package duplicates

import (
	"encoding/json"
	"fmt"
	"maps"
	"slices"

	"github.com/gin-gonic/gin"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
)

type bookCountReader interface {
	GetAllAuthorBookCounts() (map[int]int, error)
	GetAllSeriesBookCounts() (map[int]int, error)
}

// The scans of duplicate author and series names run over the whole library and
// are cached once, for the owner. These two narrow the cached answer for anyone
// else (internal/audience): a name whose only books are hidden from the caller
// is hidden with them, as in the author and series lists.

// visibleAuthorGroups is the cached author scan as the caller may see it.
func (h *Handler) visibleAuthorGroups(c *gin.Context, cached gin.H) (gin.H, error) {
	aud := audience.FromContext(c.Request.Context())
	if aud == audience.Everything {
		return cached, nil
	}
	ex, counts, err := h.hiddenCounts(aud)
	if err != nil {
		return nil, err
	}
	total, err := counts.GetAllAuthorBookCounts()
	if err != nil {
		return nil, err
	}
	minus := ex.CountedByAuthor()
	gone := func(a database.Author) bool { return minus[a.ID] > 0 && total[a.ID] <= minus[a.ID] }

	groups, _ := cached["groups"].([]dedup.AuthorDedupGroup)
	out := make([]dedup.AuthorDedupGroup, 0, len(groups))
	for _, g := range groups {
		if gone(g.Canonical) {
			continue
		}
		less := minus[g.Canonical.ID]
		for _, v := range g.Variants {
			less += minus[v.ID]
		}
		g.BookCount = max(0, g.BookCount-less)
		if kept := slices.DeleteFunc(slices.Clone(g.Variants), gone); len(kept) < len(g.Variants) {
			if len(kept) == 0 {
				continue
			}
			// The suggestion may be the hidden spelling.
			g.Variants, g.SuggestedName = kept, ""
		}
		out = append(out, g)
	}
	return withGroups(cached, out, len(out)), nil
}

// visibleSeriesGroups is the cached series scan as the caller may see it.
func (h *Handler) visibleSeriesGroups(c *gin.Context, cached gin.H) (gin.H, error) {
	ctx := c.Request.Context()
	aud := audience.FromContext(ctx)
	if aud == audience.Everything {
		return cached, nil
	}
	hidden, err := audiobooks.HiddenFrom(ctx, h.store)
	if err != nil {
		return nil, err
	}
	ex, counts, err := h.hiddenCounts(aud)
	if err != nil {
		return nil, err
	}
	total, err := counts.GetAllSeriesBookCounts()
	if err != nil {
		return nil, err
	}
	minus := ex.CountedBySeries()

	groups, _ := cached["groups"].([]dedup.SeriesDupGroup)
	out := make([]dedup.SeriesDupGroup, 0, len(groups))
	for _, g := range groups {
		kept := make([]dedup.SeriesWithBooks, 0, len(g.Series))
		for _, s := range g.Series {
			if minus[s.ID] > 0 && total[s.ID] <= minus[s.ID] {
				continue
			}
			s.Books = slices.DeleteFunc(slices.Clone(s.Books), func(b dedup.SeriesBookSummary) bool { return hidden.Has(b.ID) })
			kept = append(kept, s)
		}
		if len(kept) < len(g.Series) {
			if len(kept) < 2 {
				continue
			}
			g.Name, g.SuggestedName, g.Count = kept[0].Name, "", len(kept)
		}
		g.Series = kept
		out = append(out, g)
	}
	return withGroups(cached, out, len(out)), nil
}

func (h *Handler) hiddenCounts(aud audience.Audience) (*audiobooks.Excluded, bookCountReader, error) {
	ex, err := audiobooks.ExcludedFrom(h.store, aud)
	if err != nil {
		return nil, nil, err
	}
	counts, ok := database.AsCapability[bookCountReader](h.store)
	if !ok {
		return nil, nil, fmt.Errorf("store cannot count books per author and series")
	}
	return ex, counts, nil
}

// withGroups is cached with its groups replaced; cached itself is shared and
// stays as it is.
func withGroups(cached gin.H, groups any, n int) gin.H {
	out := maps.Clone(cached)
	out["groups"], out["count"] = groups, n
	return out
}

// visibleJournals is the merge journals the caller may read: one that names a
// hidden book anywhere (a book, a file, a warning) is not listed. On false the
// 500 is written.
func visibleJournals[J any](c *gin.Context, store any, journals []J) ([]J, bool) {
	hidden, err := audiobooks.HiddenNamesFrom(c.Request.Context(), store)
	if err != nil {
		httputil.InternalError(c, "failed to apply book visibility", err)
		return nil, false
	}
	if hidden == nil {
		return journals, true
	}
	out := make([]J, 0, len(journals))
	for _, j := range journals {
		raw, err := json.Marshal(j)
		if err != nil {
			httputil.InternalError(c, "failed to apply book visibility", err)
			return nil, false
		}
		if !hidden.Mentions(string(raw)) {
			out = append(out, j)
		}
	}
	return out, true
}

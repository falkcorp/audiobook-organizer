// file: internal/server/handlers/abs/audience_caches.go
// guid: e73fd3e3-6725-4ee8-a930-2f4c260b61d3

package abs

import (
	"maps"
	"strconv"
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
)

// cacheView is whose view of the library a cached build holds, and since which
// change to who may see what (Handler.AudienceChanged). A build started before a
// hide publishes under the view it was started for, which no request asks for
// any more, so it cannot put the hidden book back.
type cacheView struct {
	aud   audience.Audience
	epoch uint64
}

func (v cacheView) String() string { return v.aud.String() + "@" + strconv.FormatUint(v.epoch, 10) }

// viewOf is aud's view now. The owner's never changes: they see every book.
// Take it BEFORE a build and publish under it.
func (h *Handler) viewOf(aud audience.Audience) cacheView {
	if aud == audience.Everything {
		return cacheView{aud: aud}
	}
	return cacheView{aud: aud, epoch: h.audienceEpoch.Load()}
}

// perAudience is one library-wide cache's slots, one per audience
// (internal/audience): the three class views plus one per user the owner
// shared books with. Callers hold the cache's own mutex; a nil map reads as
// empty and setView allocates it on first write.
type perAudience[V any] map[cacheView]V

// setView stores val in m's slot for v.
func setView[V any](m *perAudience[V], v cacheView, val V) {
	if *m == nil {
		*m = perAudience[V]{}
	}
	(*m)[v] = val
}

// dropOld removes the builds of every view a change has retired.
func (m perAudience[V]) dropOld(epoch uint64) {
	maps.DeleteFunc(m, func(v cacheView, _ V) bool { return v.aud != audience.Everything && v.epoch < epoch })
}

// AudienceChanged makes the next request of everyone but the owner see a change
// to who may see which books (a hide, a share, an explicit mark), instead of a
// list built before it. Call it after the change is written.
func (h *Handler) AudienceChanged() {
	epoch := h.audienceEpoch.Add(1)

	h.authorsCacheMu.Lock()
	h.authorsCache.dropOld(epoch)
	h.authorsCacheAt.dropOld(epoch)
	h.authorsCacheMu.Unlock()

	h.seriesBooksCacheMu.Lock()
	h.seriesBooksCache.dropOld(epoch)
	h.seriesBooksCacheAt.dropOld(epoch)
	h.seriesBooksCacheMu.Unlock()

	h.attrIndexMu.Lock()
	h.attrIndex.dropOld(epoch)
	h.attrIndexAt.dropOld(epoch)
	h.attrIndexGen.dropOld(epoch)
	h.attrIndexMu.Unlock()

	h.filterDataMu.Lock()
	h.filterDataCache.dropOld(epoch)
	h.filterDataCachedAt.dropOld(epoch)
	h.filterDataMu.Unlock()

	h.itemsCountMu.Lock()
	clear(h.itemsCount)
	h.itemsCountMu.Unlock()

	h.searchCacheMu.Lock()
	clear(h.searchCache)
	h.searchCacheMu.Unlock()
}

// audienceRefreshers holds one background refresher per audience for one
// cache (cache_refresh.go). Safe for concurrent use.
type audienceRefreshers struct {
	mu sync.Mutex
	m  map[audience.Audience]*cacheRefresher
}

// of returns a's refresher, creating it on first use.
func (r *audienceRefreshers) of(a audience.Audience) *cacheRefresher {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.m == nil {
		r.m = map[audience.Audience]*cacheRefresher{}
	}
	cr, ok := r.m[a]
	if !ok {
		cr = &cacheRefresher{}
		r.m[a] = cr
	}
	return cr
}

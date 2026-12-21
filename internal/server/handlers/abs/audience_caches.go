// file: internal/server/handlers/abs/audience_caches.go
// guid: e73fd3e3-6725-4ee8-a930-2f4c260b61d3

package abs

import (
	"sync"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
)

// perAudience is one library-wide cache's slots, one per audience
// (internal/audience): the three class views plus one per user the owner
// shared books with. Callers hold the cache's own mutex; a nil map reads as
// empty and setAud allocates it on first write.
type perAudience[V any] map[audience.Audience]V

// setAud stores v in m's slot for a.
func setAud[V any](m *perAudience[V], a audience.Audience, v V) {
	if *m == nil {
		*m = perAudience[V]{}
	}
	(*m)[a] = v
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

// wait blocks until every refresher's running build has finished.
func (r *audienceRefreshers) wait() {
	r.mu.Lock()
	all := make([]*cacheRefresher, 0, len(r.m))
	for _, cr := range r.m {
		all = append(all, cr)
	}
	r.mu.Unlock()
	for _, cr := range all {
		cr.wg.Wait()
	}
}

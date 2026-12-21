// file: internal/audience/shares.go
// guid: 2057b9d1-4d3b-4dee-ad26-4eff3d1e637d

package audience

import (
	"reflect"
	"sync"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// shareLister is what SharedViewers reads: a store that applies a summary
// filter's Predicate in place.
type shareLister interface {
	GetAllBookSummariesFiltered(limit, offset int, f database.BookSummaryFilter) ([]database.BookSummary, error)
	HonorsEveryBookSummaryFilter()
}

// sharesTTL bounds how long a new share or an unshare takes to reach the
// resolver when nothing dropped the index: the order of the per-audience
// caches' own TTLs. SetBookAudience drops it at once (ForgetShares).
const sharesTTL = 30 * time.Second

type sharesEntry struct {
	at      time.Time
	viewers map[string]struct{}
}

var (
	sharesMu    sync.Mutex
	sharesCache = map[any]sharesEntry{} // store -> entry
)

// SharedViewers returns the user ids named in any live book's SharedWith,
// read at most once per sharesTTL per store. A request resolver asks it
// whether a caller needs a view of their own (Audience.WithViewer) without a
// library walk per request.
//
// A store that cannot filter in place, or a failed read, is an error: the
// caller then resolves the class audience alone, which shows less, never more.
func SharedViewers(store any) (map[string]struct{}, error) {
	// Only a comparable store can key the cache (stores are pointers in
	// practice); any other is read every time rather than panic on a map key.
	cacheable := store != nil && reflect.TypeOf(store).Comparable()
	if cacheable {
		sharesMu.Lock()
		e, ok := sharesCache[store]
		sharesMu.Unlock()
		if ok && time.Since(e.at) < sharesTTL {
			return e.viewers, nil
		}
	}
	s, ok := database.AsCapability[shareLister](store)
	if !ok {
		return nil, errNoShareLister
	}
	viewers := map[string]struct{}{}
	_, err := s.GetAllBookSummariesFiltered(0, 0, database.BookSummaryFilter{
		Predicate: func(b *database.Book) bool {
			for _, id := range b.SharedWith {
				viewers[id] = struct{}{}
			}
			return false
		},
	})
	if err != nil {
		return nil, err
	}
	if cacheable {
		sharesMu.Lock()
		sharesCache[store] = sharesEntry{at: time.Now(), viewers: viewers}
		sharesMu.Unlock()
	}
	return viewers, nil
}

// ForgetShares drops every cached share index, so the next request sees a
// share or unshare that was just written.
func ForgetShares() {
	sharesMu.Lock()
	clear(sharesCache)
	sharesMu.Unlock()
}

// WithShares is a with userID as its viewer when at least one book is shared
// with userID, else a unchanged. A share index that cannot be read leaves a
// unchanged (the narrower view).
func (a Audience) WithShares(store any, userID string) Audience {
	if a.Class == ClassEverything || userID == "" {
		return a
	}
	viewers, err := SharedViewers(store)
	if err != nil {
		return a
	}
	if _, ok := viewers[userID]; !ok {
		return a
	}
	return a.WithViewer(userID)
}

type shareListerError struct{}

func (shareListerError) Error() string { return "store cannot list shared books" }

var errNoShareLister error = shareListerError{}

// file: internal/audiobooks/audience_hidden.go
// guid: 12aa7e25-e890-4535-a48b-6b107e129c08

package audiobooks

import (
	"context"
	"fmt"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// HiddenSet is the ids of the books one audience may not see. Nil hides
// nothing (the owner's).
type HiddenSet map[string]struct{}

// Has reports whether id is hidden.
func (s HiddenSet) Has(id string) bool {
	_, ok := s[id]
	return ok
}

// HasAny reports whether any of ids is hidden.
func (s HiddenSet) HasAny(ids ...string) bool {
	for _, id := range ids {
		if s.Has(id) {
			return true
		}
	}
	return false
}

type hiddenStore interface {
	GetAllBookSummariesFiltered(limit, offset int, f database.BookSummaryFilter) ([]database.BookSummary, error)
	HonorsEveryBookSummaryFilter()
}

type hiddenEntry struct {
	at  time.Time
	gen uint64
	set HiddenSet
}

var hiddenCache sync.Map // excludedKey -> hiddenEntry

// HiddenFrom returns the ids of every book the request ctx belongs to may not
// see, read from store at most once per excludedTTL. It is what the review
// surfaces (duplicate pairs, folder groups, repair plans) leave out: they name
// books by id from stores of their own, which carry no audience.
//
// Unlike ExcludedFrom it covers books in the trash too: a merged pair, a label
// or a finished folder group still names the copy that was merged away.
//
// A store that cannot filter its summaries is an error, so the caller fails
// closed.
func HiddenFrom(ctx context.Context, store any) (HiddenSet, error) {
	return cachedFor(ctx, store, &hiddenCache, func(e hiddenEntry) (time.Time, uint64) { return e.at, e.gen },
		func(key excludedKey, gen uint64) (hiddenEntry, error) {
			at := time.Now()
			sums, err := hiddenSummaries(store, key.aud)
			if err != nil {
				return hiddenEntry{}, err
			}
			set := make(HiddenSet, len(sums))
			for i := range sums {
				set[sums[i].ID] = struct{}{}
			}
			return hiddenEntry{at: at, gen: gen, set: set}, nil
		}, func(e hiddenEntry) HiddenSet { return e.set })
}

// hiddenSummaries lists the books of store, trash included, aud may not see.
func hiddenSummaries(store any, aud audience.Audience) ([]database.BookSummary, error) {
	s, ok := database.AsCapability[hiddenStore](store)
	if !ok {
		return nil, fmt.Errorf("store cannot list the books an audience may not see")
	}
	var out []database.BookSummary
	for _, trashed := range []bool{false, true} {
		sums, err := s.GetAllBookSummariesFiltered(0, 0, database.BookSummaryFilter{
			MarkedForDeletion: &trashed,
			Predicate:         func(b *database.Book) bool { return !aud.Allows(b) },
		})
		if err != nil {
			return nil, err
		}
		out = append(out, sums...)
	}
	return out, nil
}

// audienceGen counts the changes to who may see what (ForgetHidden). A cached
// answer is served only in the generation it was STARTED in, so a read that
// began before a hide cannot put the old answer back after it.
var audienceGen atomic.Uint64

// ForgetHidden drops every cached answer to which books an audience may not
// see, so the next request sees a hide, a share or an explicit mark that was
// just written.
func ForgetHidden() {
	audienceGen.Add(1)
	hiddenCache.Clear()
	excludedCache.Clear()
	namesCache.Clear()
	creditsCache.Clear()
}

// cachedFor is build's answer for the audience ctx belongs to, kept in cache
// for excludedTTL. The owner's is the zero V, without asking the store.
func cachedFor[E, V any](ctx context.Context, store any, cache *sync.Map,
	stamp func(E) (time.Time, uint64), build func(excludedKey, uint64) (E, error), value func(E) V,
) (V, error) {
	var none V
	aud := audience.FromContext(ctx)
	if aud == audience.Everything {
		return none, nil
	}
	key := excludedKey{store: store, aud: aud}
	gen := audienceGen.Load()
	if v, ok := cache.Load(key); ok {
		e := v.(E)
		if at, g := stamp(e); g == gen && time.Since(at) < excludedTTL {
			return value(e), nil
		}
	}
	e, err := build(key, gen)
	if err != nil {
		return none, err
	}
	cache.Store(key, e)
	return value(e), nil
}

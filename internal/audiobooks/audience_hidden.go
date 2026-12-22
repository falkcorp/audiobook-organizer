// file: internal/audiobooks/audience_hidden.go
// guid: 12aa7e25-e890-4535-a48b-6b107e129c08

package audiobooks

import (
	"context"
	"fmt"
	"sync"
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
	aud := audience.FromContext(ctx)
	if aud == audience.Everything {
		return nil, nil
	}
	s, ok := database.AsCapability[hiddenStore](store)
	if !ok {
		return nil, fmt.Errorf("store cannot list the books an audience may not see")
	}
	key := excludedKey{store: store, aud: aud}
	if v, ok := hiddenCache.Load(key); ok {
		if e := v.(hiddenEntry); time.Since(e.at) < excludedTTL {
			return e.set, nil
		}
	}
	set := HiddenSet{}
	for _, trashed := range []bool{false, true} {
		sums, err := s.GetAllBookSummariesFiltered(0, 0, database.BookSummaryFilter{
			MarkedForDeletion: &trashed,
			Predicate:         func(b *database.Book) bool { return !aud.Allows(b) },
		})
		if err != nil {
			return nil, err
		}
		for i := range sums {
			set[sums[i].ID] = struct{}{}
		}
	}
	hiddenCache.Store(key, hiddenEntry{at: time.Now(), set: set})
	return set, nil
}

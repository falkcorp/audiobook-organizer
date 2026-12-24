// file: internal/audiobooks/audience_excluded.go
// guid: 15b33dca-d42b-4b65-a9bc-5d3aa3a08ea5

package audiobooks

import (
	"fmt"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// Excluded is what one audience may not see (internal/audience): the books,
// and the authors each of them counts toward. Library-wide aggregates built
// for the owner (facet counts, author and series book counts) are narrowed for
// another audience by taking these books back out, which is exact and cheap:
// the excluded set is the few books the owner hid plus, for the clean
// audience, the explicit ones.
type Excluded struct {
	Books []database.Book
	// AuthorIDs holds, per excluded book ID, the authors it counts toward in
	// GetAllAuthorBookCounts (its book_authors rows, else Book.AuthorID).
	AuthorIDs map[string][]int
}

// excludedStore is what ExcludedFrom reads.
type excludedStore interface {
	GetAllBookSummariesFiltered(limit, offset int, f database.BookSummaryFilter) ([]database.BookSummary, error)
	HonorsEveryBookSummaryFilter()
	GetBookByID(id string) (*database.Book, error)
	GetBookAuthors(bookID string) ([]database.BookAuthor, error)
}

// excludedTTL bounds how stale a narrowed aggregate can be after a hide: the
// same order as the Audiobookshelf surface's per-audience caches.
const excludedTTL = 30 * time.Second

type excludedKey struct {
	store any
	aud   audience.Audience
}

type excludedEntry struct {
	at  time.Time
	gen uint64
	ex  *Excluded
}

var excludedCache sync.Map // excludedKey -> excludedEntry

// ExcludedFrom returns the books aud may not see in store, read at most once
// per excludedTTL. Everything excludes nothing (nil). A store that cannot
// filter its summaries in place is an error: the caller then has to fail
// closed rather than serve the owner's aggregate.
func ExcludedFrom(store any, aud audience.Audience) (*Excluded, error) {
	if aud == audience.Everything {
		return nil, nil
	}
	key := excludedKey{store: store, aud: aud}
	gen, started := audienceGen.Load(), time.Now()
	if v, ok := excludedCache.Load(key); ok {
		if e := v.(excludedEntry); e.gen == gen && time.Since(e.at) < excludedTTL {
			return e.ex, nil
		}
	}
	s, ok := database.AsCapability[excludedStore](store)
	if !ok {
		return nil, fmt.Errorf("store cannot list the books an audience may not see")
	}
	sums, err := s.GetAllBookSummariesFiltered(0, 0, database.BookSummaryFilter{
		Predicate: func(b *database.Book) bool { return !aud.Allows(b) },
	})
	if err != nil {
		return nil, err
	}
	ex := &Excluded{Books: make([]database.Book, 0, len(sums)), AuthorIDs: make(map[string][]int, len(sums))}
	for _, sum := range sums {
		b, err := s.GetBookByID(sum.ID)
		if err != nil {
			return nil, err
		}
		if b == nil || aud.Allows(b) {
			continue
		}
		ex.Books = append(ex.Books, *b)
		bas, err := s.GetBookAuthors(b.ID)
		if err != nil {
			return nil, err
		}
		seen := map[int]bool{}
		for _, ba := range bas {
			if !seen[ba.AuthorID] {
				seen[ba.AuthorID] = true
				ex.AuthorIDs[b.ID] = append(ex.AuthorIDs[b.ID], ba.AuthorID)
			}
		}
		if len(bas) == 0 && b.AuthorID != nil {
			ex.AuthorIDs[b.ID] = []int{*b.AuthorID}
		}
	}
	excludedCache.Store(key, excludedEntry{at: started, gen: gen, ex: ex})
	return ex, nil
}

// counted reports whether b is in the library-wide book counts (primary
// version, not in the trash), so taking it out of them is right.
func counted(b *database.Book) bool {
	return database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion) && !b.IsSoftDeleted()
}

// CountedByAuthor is how many of each author's counted books ex hides.
func (ex *Excluded) CountedByAuthor() map[int]int {
	minus := map[int]int{}
	if ex == nil {
		return minus
	}
	for i := range ex.Books {
		if counted(&ex.Books[i]) {
			for _, id := range ex.AuthorIDs[ex.Books[i].ID] {
				minus[id]++
			}
		}
	}
	return minus
}

// CountedBySeries is CountedByAuthor for series.
func (ex *Excluded) CountedBySeries() map[int]int {
	minus := map[int]int{}
	if ex == nil {
		return minus
	}
	for i := range ex.Books {
		if b := &ex.Books[i]; b.SeriesID != nil && counted(b) {
			minus[*b.SeriesID]++
		}
	}
	return minus
}

// NarrowAuthors returns resp without what ex hides: book counts lose the
// excluded books, and an author left with no visible book (who had some) is
// dropped. resp is not modified.
func (ex *Excluded) NarrowAuthors(resp *AuthorWithCountListResponse) *AuthorWithCountListResponse {
	if ex == nil || resp == nil {
		return resp
	}
	minus := ex.CountedByAuthor()
	out := &AuthorWithCountListResponse{Items: make([]AuthorWithCount, 0, len(resp.Items))}
	for _, a := range resp.Items {
		if m := minus[a.ID]; m > 0 {
			if a.BookCount <= m {
				continue
			}
			a.BookCount -= m
		}
		out.Items = append(out.Items, a)
	}
	out.Count, out.Total = len(out.Items), len(out.Items)
	return out
}

// NarrowSeries is NarrowAuthors for series.
func (ex *Excluded) NarrowSeries(resp *SeriesWithCountsResponse) *SeriesWithCountsResponse {
	if ex == nil || resp == nil {
		return resp
	}
	minus := ex.CountedBySeries()
	out := &SeriesWithCountsResponse{Items: make([]SeriesWithCount, 0, len(resp.Items))}
	for _, s := range resp.Items {
		if m := minus[s.ID]; m > 0 {
			if s.BookCount <= m {
				continue
			}
			s.BookCount -= m
		}
		out.Items = append(out.Items, s)
	}
	out.Count, out.Total = len(out.Items), len(out.Items)
	return out
}

// IDs lists the excluded book IDs.
func (ex *Excluded) IDs() []string {
	if ex == nil {
		return nil
	}
	ids := make([]string, len(ex.Books))
	for i := range ex.Books {
		ids[i] = ex.Books[i].ID
	}
	return ids
}

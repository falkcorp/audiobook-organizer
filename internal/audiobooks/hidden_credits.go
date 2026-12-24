// file: internal/audiobooks/hidden_credits.go
// guid: e7dd6d9d-2b56-4b92-8e63-c556ea10f62b

package audiobooks

import (
	"context"
	"fmt"
	"maps"
	"runtime"
	"sync"
	"time"

	"golang.org/x/sync/errgroup"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
)

// HiddenCredits is what the books an audience may not see add to the lists of
// works, narrators and tags. Those lists hold names of their own and no
// audience, so a work, narrator or tag that only hidden books have would still
// name them. Nil hides nothing (the owner's), and every method works on nil.
type HiddenCredits struct {
	works      map[string]bool // works holding hidden books and no other
	workCounts map[string]int  // hidden books in GetAllWorkBookCounts, per work
	narrators  map[int]bool    // narrators credited on hidden books and no other
	tags       map[string]int  // hidden books per user tag
}

type hiddenCreditsReader interface {
	GetBookByID(id string) (*database.Book, error)
	GetBookNarrators(bookID string) ([]database.BookNarrator, error)
	GetBookTags(bookID string) ([]string, error)
	GetBooksByWorkID(workID string) ([]database.Book, error)
	BookNarratorsLinking(narratorIDs map[int]bool) (map[string][]database.BookNarrator, error)
}

type creditsEntry struct {
	at      time.Time
	gen     uint64
	credits *HiddenCredits
}

var creditsCache sync.Map // excludedKey -> creditsEntry

// HiddenCreditsFrom is HiddenFrom for the lists of works, narrators and tags:
// read at most once per excludedTTL, an error (fail closed) from a store that
// cannot say.
func HiddenCreditsFrom(ctx context.Context, store any) (*HiddenCredits, error) {
	return cachedFor(ctx, store, &creditsCache, func(e creditsEntry) (time.Time, uint64) { return e.at, e.gen },
		func(_ excludedKey, gen uint64) (creditsEntry, error) {
			at := time.Now()
			hidden, err := HiddenFrom(ctx, store)
			if err != nil {
				return creditsEntry{}, err
			}
			hc, err := buildHiddenCredits(ctx, store, hidden)
			return creditsEntry{at: at, gen: gen, credits: hc}, err
		}, func(e creditsEntry) *HiddenCredits { return e.credits })
}

func buildHiddenCredits(ctx context.Context, store any, hidden HiddenSet) (*HiddenCredits, error) {
	r, ok := database.AsCapability[hiddenCreditsReader](store)
	if !ok {
		return nil, fmt.Errorf("store cannot list the credits of the books an audience may not see")
	}
	hc := &HiddenCredits{works: map[string]bool{}, workCounts: map[string]int{}, narrators: map[int]bool{}, tags: map[string]int{}}
	var mu sync.Mutex // guards hc
	g, _ := errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for id := range hidden {
		g.Go(func() error {
			b, err := r.GetBookByID(id)
			if err != nil {
				return err
			}
			narrators, err := r.GetBookNarrators(id)
			if err != nil {
				return err
			}
			tags, err := r.GetBookTags(id)
			if err != nil {
				return err
			}
			mu.Lock()
			defer mu.Unlock()
			if b != nil && b.WorkID != nil && *b.WorkID != "" {
				hc.works[*b.WorkID] = true
				if counted(b) {
					hc.workCounts[*b.WorkID]++
				}
			}
			for _, n := range narrators {
				hc.narrators[n.NarratorID] = true
			}
			for _, t := range tags {
				hc.tags[t]++
			}
			return nil
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}

	// A work or narrator that a book the caller may see has too stays.
	shared := make(chan string, len(hc.works))
	g, _ = errgroup.WithContext(ctx)
	g.SetLimit(runtime.NumCPU())
	for id := range hc.works {
		g.Go(func() error {
			books, err := r.GetBooksByWorkID(id)
			for i := range books {
				if !hidden.Has(books[i].ID) {
					shared <- id
					break
				}
			}
			return err
		})
	}
	if err := g.Wait(); err != nil {
		return nil, err
	}
	close(shared)
	for id := range shared {
		delete(hc.works, id)
	}
	if len(hc.narrators) == 0 {
		return hc, nil
	}
	links, err := r.BookNarratorsLinking(maps.Clone(hc.narrators))
	if err != nil {
		return nil, err
	}
	for id, rows := range links {
		if !hidden.Has(id) {
			for _, n := range rows {
				delete(hc.narrators, n.NarratorID)
			}
		}
	}
	return hc, nil
}

// HidesWork reports whether every book of the work is hidden.
func (h *HiddenCredits) HidesWork(id string) bool { return h != nil && h.works[id] }

// WorkBooks is how many of the work's counted books are hidden.
func (h *HiddenCredits) WorkBooks(id string) int {
	if h == nil {
		return 0
	}
	return h.workCounts[id]
}

// HidesNarrator reports whether only hidden books credit the narrator.
func (h *HiddenCredits) HidesNarrator(id int) bool { return h != nil && h.narrators[id] }

// NarrowTags is tags without the hidden books' count, and without the tags
// only they have.
func (h *HiddenCredits) NarrowTags(tags []database.TagWithCount) []database.TagWithCount {
	if h == nil {
		return tags
	}
	out := make([]database.TagWithCount, 0, len(tags))
	for _, t := range tags {
		less := h.tags[t.Tag]
		if t.Count -= less; less == 0 || t.Count > 0 {
			out = append(out, t)
		}
	}
	return out
}

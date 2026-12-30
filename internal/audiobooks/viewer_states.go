// file: internal/audiobooks/viewer_states.go
// guid: e16f3262-d71a-48ea-91ac-4cdb23696010

package audiobooks

import (
	"context"
	"time"

	"github.com/blevesearch/bleve/v2/search/query"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/search"
)

// walkPointReadMax is how many rows a library walk reads one at a time before it
// lists the viewer's rows instead. A walk that gets past a few usually judges the
// whole library, and on a busy disk one read per book took 7 seconds a walk; the
// rows of a viewer lie together and list in milliseconds (perUserPointReadMax).
const walkPointReadMax = 16

// viewerStateReader returns a lookup of userID's state row for a book, for a loop
// that asks about one book after another. nil is "no row", and also a row that
// cannot be read: the book then counts as not started. A store that cannot list
// rows, or fails to, is read one row at a time throughout.
//
// The lookup is not safe for concurrent use.
func (svc *AudiobookService) viewerStateReader(ctx context.Context, userID string) func(bookID string) *database.UserBookState {
	var rows map[string]*database.UserBookState
	asked, listed := 0, false
	return func(bookID string) *database.UserBookState {
		if listed {
			return rows[bookID]
		}
		if asked++; asked == walkPointReadMax+1 {
			if lister, ok := database.AsCapability[database.UserBookStateLister](svc.store); ok {
				all, err := lister.ListUserBookStates(ctx, userID)
				if err == nil {
					rows, listed = all, true
					return rows[bookID]
				}
				perUserSearchLog.Warn("bulk per-user state read failed; reading one row per book: user_id=%s err=%s",
					logger.SanitizeLogValue(userID), logger.SanitizeLogValue(err.Error()))
			}
		}
		state, err := svc.store.GetUserBookState(userID, bookID)
		if err != nil {
			return nil
		}
		return state
	}
}

// searchPerUserInIndex answers one page of q AND filters, with the exact number of
// matches, by turning the filters into an index query over all of userID's rows.
func (svc *AudiobookService) searchPerUserInIndex(ctx context.Context, q query.Query, limit, offset int, userID string, filters []search.PerUserFilter, now time.Time) ([]string, int, error) {
	rows, err := svc.viewerRowsForMixedQuery(ctx, userID)
	if err != nil {
		return nil, 0, err
	}
	ids, total, err := svc.searchIndex.IDs(ctx, query.NewConjunctionQuery([]query.Query{q, search.PerUserFiltersQuery(filters, rows, now)}), offset, limit)
	return ids, int(total), err
}

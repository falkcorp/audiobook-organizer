// file: internal/server/handlers/chapters/handler.go
// guid: c92d4f08-7a31-4e5b-b6d0-3e18a5f7c249

// Package chaptershandler serves the chapter review queue: books whose chapters
// are only the per-file fallback, whose embedded markers are not chapters, or
// whose detected or provider set failed verification. The list is derived by
// internal/chapterreview; this package only parses the query and shapes the page.
package chaptershandler

import (
	"fmt"
	"net/http"
	"slices"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/chapterreview"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/gin-gonic/gin"
)

const (
	defaultLimit = 50
	maxLimit     = 1000

	// Error codes. One per parameter so a client can tell which one it got wrong.
	codeReason = "CHAPTER_REVIEW_REASON_INVALID"
	codeFiles  = "CHAPTER_REVIEW_FILES_INVALID"
	codeSort   = "CHAPTER_REVIEW_SORT_INVALID"
	codeOrder  = "CHAPTER_REVIEW_ORDER_INVALID"
	codeLimit  = "CHAPTER_REVIEW_LIMIT_INVALID"
	codeOffset = "CHAPTER_REVIEW_OFFSET_INVALID"
)

// Handler serves GET /api/v1/chapters/review.
type Handler struct {
	// index is nil when the store cannot scan chapter sets; ListReview answers 503.
	index *chapterreview.Index
	// store says which books the caller may not see (audiobooks.HiddenFrom).
	store Store
}

// Store is what the handler reads: the bulk library readers and the review item
// lister the queue is derived from. It is deliberately not the wide store interface; the
// chapter-set scan is a capability resolved from the same value (below), so the
// handler names no wide interface.
type Store interface {
	chapterreview.Library
	chapterreview.Reviews
}

// New builds the handler over store. A store that cannot scan chapter sets
// (anything that is not, or does not wrap, the Pebble store) yields a handler
// that answers 503 instead of an empty queue.
func New(store Store) *Handler {
	h := &Handler{}
	if store == nil {
		return h
	}
	sets, _ := database.AsCapability[database.ChapterSetScanner](store)
	if sets == nil {
		return h
	}
	h.store = store
	h.index = chapterreview.NewIndex(chapterreview.Deps{Library: store, Reviews: store, Sets: sets}, chapterreview.DefaultTTL)
	return h
}

// reviewPage is the response: the shared list envelope plus per-reason counts.
type reviewPage struct {
	httputil.ListResponse
	// Counts is the number of matching books per reason with the files and q
	// filters applied but not the reason filter. See chapterreview.Result.
	Counts map[string]int `json:"counts"`
}

// ListReview handles GET /api/v1/chapters/review.
//
// Query parameters, every one of them reflected in a pasteable URL:
//
//	reason  synthesized | fake_markers | single_chapter | needs_titles | coverage_mismatch | legacy_unverified | refused   (absent = any)
//	files   single | multi                         (absent = any)
//	q       case-insensitive substring of title or author
//	sort    title (default) | duration | files
//	order   asc (default) | desc
//	limit   1..1000, default 50
//	offset  0 or greater, default 0
//
// An unknown value is a 400 naming the parameter, never a silent fallback: a
// mistyped reason that quietly meant "any" would show the whole queue under the
// wrong heading.
func (h *Handler) ListReview(c *gin.Context) {
	if h.index == nil {
		httputil.RespondWithServiceUnavailable(c, "chapter review is not available on this store")
		return
	}
	q, ok := parseQuery(c)
	if !ok {
		return
	}
	hidden, err := audiobooks.HiddenFrom(c.Request.Context(), h.store)
	if err != nil {
		httputil.InternalError(c, "failed to apply book visibility", err)
		return
	}
	if len(hidden) > 0 {
		q.Hidden = hidden.Has
	}
	res, err := h.index.Query(c.Request.Context(), q)
	if err != nil {
		httputil.InternalError(c, "failed to build the chapter review queue", err)
		return
	}
	counts := make(map[string]int, len(chapterreview.Reasons))
	for _, r := range chapterreview.Reasons {
		counts[r] = res.Counts[r]
	}
	c.JSON(http.StatusOK, reviewPage{
		ListResponse: httputil.ListResponse{
			Items:  res.Rows,
			Count:  len(res.Rows),
			Limit:  q.Limit,
			Offset: q.Offset,
			Total:  res.Total,
		},
		Counts: counts,
	})
}

func parseQuery(c *gin.Context) (chapterreview.Query, bool) {
	q := chapterreview.Query{
		Reason: c.Query("reason"),
		Files:  c.Query("files"),
		Search: c.Query("q"),
		Sort:   c.Query("sort"),
	}
	if q.Reason != "" && !slices.Contains(chapterreview.Reasons, q.Reason) {
		return q, bad(c, codeReason, "reason", q.Reason, strings.Join(chapterreview.Reasons, ", "))
	}
	if q.Files != "" && q.Files != chapterreview.FilesSingle && q.Files != chapterreview.FilesMulti {
		return q, bad(c, codeFiles, "files", q.Files, "single, multi")
	}
	switch q.Sort {
	case "", chapterreview.SortTitle, chapterreview.SortDuration, chapterreview.SortFiles:
	default:
		return q, bad(c, codeSort, "sort", q.Sort, "title, duration, files")
	}
	switch c.Query("order") {
	case "", "asc":
	case "desc":
		q.Desc = true
	default:
		return q, bad(c, codeOrder, "order", c.Query("order"), "asc, desc")
	}

	q.Limit = defaultLimit
	if raw := c.Query("limit"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 1 || n > maxLimit {
			httputil.RespondWithError(c, http.StatusBadRequest,
				fmt.Sprintf("limit must be an integer between 1 and %d, got %q; page with offset instead", maxLimit, raw), codeLimit)
			return q, false
		}
		q.Limit = n
	}
	if raw := c.Query("offset"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil || n < 0 {
			httputil.RespondWithError(c, http.StatusBadRequest,
				fmt.Sprintf("offset must be an integer 0 or greater, got %q", raw), codeOffset)
			return q, false
		}
		q.Offset = n
	}
	return q, true
}

func bad(c *gin.Context, code, param, got, allowed string) bool {
	httputil.RespondWithError(c, http.StatusBadRequest,
		fmt.Sprintf("%s %q is not one of: %s", param, got, allowed), code)
	return false
}

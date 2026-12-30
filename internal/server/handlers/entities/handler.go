// file: internal/server/handlers/entities/handler.go
// guid: b02a07d8-1806-4c86-bb72-f0688d6caff3

// Package entities hosts the entity-domain HTTP handlers extracted from the
// server package: works, authors, series, and narrators — CRUD plus merges,
// splits, reclassification, and listing. Business logic that depended on the
// *Server receiver is reached through narrow interfaces (EntitiesStore,
// WorkService, AuthorSeriesService, OperationsRegistry) and an injected
// enrichBooks function, so package entities never imports package server.

package entities

import (
	"context"
	"errors"
	"fmt"
	"io"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/work"
	"github.com/gin-gonic/gin"
)

// AuthorMergeOpParams holds the parameters for the entities.author-merge op. It is
// exported, and package server decodes the op's params into this same type, so the
// wire shape has one definition: it used to be declared twice, coupled only by
// matching JSON tags, and editing one side left the build green.
type AuthorMergeOpParams struct {
	KeepID   int    `json:"keep_id"`
	MergeIDs []int  `json:"merge_ids"`
	KeepName string `json:"keep_name"`
	// HonorLocks: leave a book with a user-locked author_name on the author it is
	// credited to (that author is then kept and reported). Absent means TRUE, like
	// dry_run's safe default: the Authors & series lane merges many groups from one
	// click and its request carries no such field. An explicit false restores the
	// old "the user chose these ids" behaviour.
	HonorLocks *bool `json:"honor_locks,omitempty"`
}

// AuthorReclassifyOpID is the op POST /authors/:id/reclassify-as-narrator enqueues.
// It must match the id package server registers.
const AuthorReclassifyOpID = "entities.author-reclassify"

// AuthorReclassifyOpParams holds the parameters for the entities.author-reclassify
// op. Like AuthorMergeOpParams it is the one definition of the wire shape: the
// handler builds it and package server decodes into this same type.
type AuthorReclassifyOpParams struct {
	AuthorID int `json:"author_id"`
}

// entitiesLog is the package logger (the handlers here logged through slog
// directly until 2026-09-14).
var entitiesLog = logger.New("handlers.entities")

// seriesRenameOpID is the op PUT /series/:id/name and PATCH /series/:id
// enqueue. It must match the id package server registers.
const seriesRenameOpID = "entities.series-rename"

// seriesRenameOpParams mirrors the server-package type of the same name. The
// json tags MUST stay identical to the server-package definition.
type seriesRenameOpParams struct {
	SeriesID int    `json:"series_id"`
	Name     string `json:"name"`
}

// resolveProductionAuthorOpParams holds the parameters for the
// entities.resolve-production-author op. Mirrors the server-package type.
type resolveProductionAuthorOpParams struct {
	AuthorID       int    `json:"author_id"`
	ProdAuthorName string `json:"prod_author_name"`
}

// Handler hosts the entities-domain HTTP endpoints.
type Handler struct {
	store               EntitiesStore
	workService         WorkService
	authorSeriesService AuthorSeriesService
	start               taskstart.Starter

	// Concrete caches (spec cache exception): the exact T matches the
	// server-package field types.
	authorsCache *cache.Cache[*audiobooks.AuthorWithCountListResponse]
	seriesCache  *cache.Cache[*audiobooks.SeriesWithCountsResponse]
	dedupCache   *cache.Cache[gin.H]

	// enrichBooks resolves author/series/narrator names for a list of books and
	// returns JSON-ready values (one per input book, in order). It wraps the
	// server-private batchFetchBookAuthorsAndNarrators + enrichBookForResponse
	// pair, whose return type (enrichedBookResponse) is server-private. The
	// controller (wire_handlers.go, package server) implements it.
	enrichBooks func(books []database.Book) []any
}

// New constructs an entities Handler from its dependencies.
func New(
	store EntitiesStore,
	workService WorkService,
	authorSeriesService AuthorSeriesService,
	start taskstart.Starter,
	authorsCache *cache.Cache[*audiobooks.AuthorWithCountListResponse],
	seriesCache *cache.Cache[*audiobooks.SeriesWithCountsResponse],
	dedupCache *cache.Cache[gin.H],
	enrichBooks func(books []database.Book) []any,
) *Handler {
	return &Handler{
		store:               store,
		workService:         workService,
		authorSeriesService: authorSeriesService,
		start:               start,
		authorsCache:        authorsCache,
		seriesCache:         seriesCache,
		dedupCache:          dedupCache,
		enrichBooks:         enrichBooks,
	}
}

// --- Works ---

// ListWorks implements GET /works.
func (h *Handler) ListWorks(c *gin.Context) {
	resp, err := h.workService.ListWorks()
	if err != nil {
		httputil.InternalError(c, "failed to list works", err)
		return
	}
	hidden, ok := h.hiddenCredits(c)
	if !ok {
		return
	}
	if hidden != nil {
		items := visibleWorks(hidden, resp.Items)
		resp = &work.WorkListResponse{Items: items, Count: len(items)}
	}
	httputil.RespondWithOK(c, resp)
}

// CreateWork implements POST /works.
func (h *Handler) CreateWork(c *gin.Context) {
	var work database.Work
	if err := c.ShouldBindJSON(&work); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	created, err := h.workService.CreateWork(&work)
	if err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	httputil.RespondWithCreated(c, created)
}

// GetWork implements GET /works/:id.
func (h *Handler) GetWork(c *gin.Context) {
	id := c.Param("id")
	work, err := h.workService.GetWork(id)
	if err != nil {
		httputil.RespondWithNotFound(c, "work", id)
		return
	}
	hidden, ok := h.hiddenCredits(c)
	if !ok {
		return
	}
	if hidden.HidesWork(id) {
		httputil.RespondWithNotFound(c, "work", id)
		return
	}
	httputil.RespondWithOK(c, work)
}

// UpdateWork implements PUT /works/:id.
func (h *Handler) UpdateWork(c *gin.Context) {
	id := c.Param("id")
	var work database.Work
	if err := c.ShouldBindJSON(&work); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if strings.TrimSpace(work.Title) == "" {
		httputil.RespondWithBadRequest(c, "title is required")
		return
	}
	updated, err := h.workService.UpdateWork(id, &work)
	if err != nil {
		if err.Error() == "work not found" {
			httputil.RespondWithNotFound(c, "work", id)
			return
		}
		httputil.InternalError(c, "failed to update work", err)
		return
	}
	httputil.RespondWithOK(c, updated)
}

// DeleteWork implements DELETE /works/:id.
func (h *Handler) DeleteWork(c *gin.Context) {
	id := c.Param("id")
	if err := h.workService.DeleteWork(id); err != nil {
		if err.Error() == "work not found" {
			httputil.RespondWithNotFound(c, "work", id)
			return
		}
		httputil.InternalError(c, "failed to delete work", err)
		return
	}
	httputil.RespondWithNoContent(c)
}

// ListWorkBooks implements GET /works/:id/books.
func (h *Handler) ListWorkBooks(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	id := c.Param("id")
	books, err := h.store.GetBooksByWorkID(id)
	if err != nil {
		httputil.InternalError(c, "failed to list work books", err)
		return
	}
	books = allowedBooks(c, books)
	httputil.RespondWithOK(c, gin.H{"items": books, "count": len(books)})
}

// ListWork returns work items (audiobooks grouped by work entity), paginated.
// Uses GetAllWorkBookCounts to compute book counts in a single pass instead of
// per-work GetBooksByWorkID calls (N+1 on a 50K-work corpus). Books for each
// work in the page are still fetched individually so callers that need the
// books slice continue to work; pagination bounds the per-request cost.
// Implements GET /work.
func (h *Handler) ListWork(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	params := httputil.ParsePaginationParams(c)

	works, err := h.store.GetAllWorks()
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to retrieve works")
		return
	}

	counts, err := h.store.GetAllWorkBookCounts()
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to retrieve work book counts")
		return
	}
	hidden, ok := h.hiddenCredits(c)
	if !ok {
		return
	}
	works = visibleWorks(hidden, works)

	total := len(works)
	start := min(params.Offset, total)
	end := min(start+params.Limit, total)
	page := works[start:end]

	items := make([]map[string]any, 0, len(page))
	for _, work := range page {
		books, err := h.store.GetBooksByWorkID(work.ID)
		if err != nil {
			// An unreadable work must fail the page, not be listed as a work
			// with no books.
			httputil.InternalError(c, "failed to list work books", err)
			return
		}

		items = append(items, map[string]any{
			"id":         work.ID,
			"title":      work.Title,
			"author_id":  work.AuthorID,
			"book_count": max(0, counts[work.ID]-hidden.WorkBooks(work.ID)),
			"books":      allowedBooks(c, books),
		})
	}

	httputil.RespondWithOK(c, gin.H{
		"items":  items,
		"total":  total,
		"limit":  params.Limit,
		"offset": params.Offset,
	})
}

// GetWorkStats returns statistics about work items. Uses GetAllWorkBookCounts
// to compute per-work counts in a single store call instead of N+1
// GetBooksByWorkID lookups. Implements GET /work/stats.
func (h *Handler) GetWorkStats(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	works, err := h.store.GetAllWorks()
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to retrieve works")
		return
	}

	counts, err := h.store.GetAllWorkBookCounts()
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to retrieve work book counts")
		return
	}
	hidden, ok := h.hiddenCredits(c)
	if !ok {
		return
	}
	works = visibleWorks(hidden, works)

	totalWorks := len(works)
	totalBooks := 0
	worksWithMultipleEditions := 0

	for _, work := range works {
		bookCount := max(0, counts[work.ID]-hidden.WorkBooks(work.ID))
		totalBooks += bookCount
		if bookCount > 1 {
			worksWithMultipleEditions++
		}
	}

	httputil.RespondWithOK(c, gin.H{
		"total_works":                  totalWorks,
		"total_books":                  totalBooks,
		"works_with_multiple_editions": worksWithMultipleEditions,
		"average_editions_per_work":    float64(totalBooks) / float64(max(totalWorks, 1)),
	})
}

// --- Authors ---

// ListAuthors implements GET /authors with optional server-side search,
// filter, sort and paging.
//
// Query parameters, all optional:
//
//	limit, offset  window over the matches (limit 0 or absent means "to the end")
//	q              case-insensitive substring of the name or any alias name
//	filter         with_books | zero_books | all (default all)
//	sort, order    name | book_count | alias_count | id, asc | desc
//
// The response keeps `count` as the number of authors MATCHING q/filter across
// every page and adds `total` for the whole table, so a client paging through
// knows how much is left and can still say "12 of 17,477".
//
// The handler previously ignored limit and offset and always returned every
// author; the Authors page then paged, searched and sorted that ~17k-row
// download in the browser, and re-downloaded it after every merge, delete and
// undo (WEB-01). Filtering, sorting and slicing are applied AFTER the cache
// rather than pushed into the query on purpose: building the list is the
// expensive part (it joins book and file counts per author), so one cached build
// serves every page slice and every sort order.
//
// 🔑 A request with none of these parameters still returns everything in the
// cached order. The Library page's author filter dropdown reads the whole list
// through the sibling GET /authors client (getAuthors), so narrowing is strictly
// opt-in; defaulting to a page size here would silently truncate it.
func (h *Handler) ListAuthors(c *gin.Context) {
	q, ok := parseListQuery(c)
	if !ok {
		return
	}
	if err := q.ValidateAuthors(); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	resp, err := h.AuthorList(c.Request.Context())
	if err != nil {
		httputil.InternalError(c, "failed to list authors", err)
		return
	}
	if resp == nil || !q.Narrows() {
		httputil.RespondWithOK(c, resp)
		return
	}
	httputil.RespondWithOK(c, resp.Apply(q))
}

// GetAuthor implements GET /authors/:id.
//
// The Authors page previously had no way to address a single author: the only
// author-shaped reads were the whole-list ListAuthors and the per-author
// /books and /aliases sub-resources. A drill-down page needs the author's own
// row (name + counts + aliases) without downloading all ~20k of them, so this
// serves one row out of the cached list when there is one. Without it, the row
// is worked out from this author's own books (AuthorWithCounts, which counts by
// the list's rules): building the whole list for one row held this page for
// almost 2 minutes after a restart (#5877), and every author write drops the
// cached list.
func (h *Handler) GetAuthor(c *gin.Context) {
	authorID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid author ID")
		return
	}

	resp, ok := h.authorsCache.Get("all")
	if !ok || resp == nil {
		author, err := h.authorSeriesService.AuthorWithCounts(authorID, audience.FromContext(c.Request.Context()))
		if err != nil {
			httputil.InternalError(c, "failed to get author", err)
			return
		}
		if author == nil {
			httputil.RespondWithNotFound(c, "author", c.Param("id"))
			return
		}
		httputil.RespondWithOK(c, gin.H{"author": author})
		return
	}
	if resp, ok = h.narrowAuthors(c, resp); !ok {
		return
	}

	for i := range resp.Items {
		if resp.Items[i].ID == authorID {
			httputil.RespondWithOK(c, gin.H{"author": resp.Items[i]})
			return
		}
	}
	httputil.RespondWithNotFound(c, "author", c.Param("id"))
}

// parseListWindow reads limit/offset. paged is false when neither is supplied,
// so the caller can preserve the historical return-everything behaviour rather
// than guessing a default page size. An unparseable value is ignored, matching
// how the rest of the list endpoints behave; a NEGATIVE value is a client bug
// (a pager that underflowed) and is reported through badValue so the caller can
// answer 400 rather than serve a page nobody asked for.
func parseListWindow(c *gin.Context) (limit, offset int, paged bool, badValue string) {
	read := func(name string) (n int, set bool) {
		v := c.Query(name)
		if v == "" {
			return 0, false
		}
		n, err := strconv.Atoi(v)
		if err != nil {
			return 0, false
		}
		if n < 0 {
			badValue = name
			return 0, false
		}
		return n, true
	}
	var l, o bool
	limit, l = read("limit")
	offset, o = read("offset")
	return limit, offset, l || o, badValue
}

// parseListQuery reads the shared list parameters (window, q, filter, sort,
// order). An unparseable window value is ignored but a negative one is a 400
// (see parseListWindow), as is an `order` other than asc/desc, because silently serving the wrong direction is the
// kind of mistake a table header cannot show. The filter and sort vocabularies
// differ per endpoint and are checked by the caller. ok is false once a 400 has
// been written.
func parseListQuery(c *gin.Context) (q audiobooks.ListQuery, ok bool) {
	var bad string
	q.Limit, q.Offset, q.Paged, bad = parseListWindow(c)
	if bad != "" {
		httputil.RespondWithBadRequest(c, "invalid "+bad+" (must not be negative)")
		return q, false
	}
	q.Search = strings.TrimSpace(c.Query("q"))
	q.Filter = c.Query("filter")
	q.Sort = c.Query("sort")
	switch order := strings.ToLower(c.Query("order")); order {
	case "", "asc":
	case "desc":
		q.Desc = true
	default:
		httputil.RespondWithBadRequest(c, "invalid order (want asc or desc)")
		return q, false
	}
	return q, true
}

// CountAuthors implements GET /authors/count.
func (h *Handler) CountAuthors(c *gin.Context) {
	count, err := h.store.CountAuthors()
	if err != nil {
		httputil.InternalError(c, "failed to count authors", err)
		return
	}
	if audience.FromContext(c.Request.Context()) != audience.Everything {
		built, err := h.authorSeriesService.ListAuthorsWithCounts()
		if err != nil {
			httputil.InternalError(c, "failed to count authors", err)
			return
		}
		narrowed, ok := h.narrowAuthors(c, built)
		if !ok {
			return
		}
		count -= len(built.Items) - len(narrowed.Items)
	}
	httputil.RespondWithOK(c, gin.H{"count": count})
}

// RenameAuthor implements PUT /authors/:id/name.
func (h *Handler) RenameAuthor(c *gin.Context) {
	authorID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid author ID")
		return
	}

	var req struct {
		Name string `json:"name" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	name := strings.TrimSpace(req.Name)
	if name == "" {
		httputil.RespondWithBadRequest(c, "name must not be empty")
		return
	}

	if err := h.store.UpdateAuthorName(authorID, name); err != nil {
		httputil.InternalError(c, "failed to rename author", err)
		return
	}

	h.dedupCache.Invalidate("author-duplicates")
	h.authorsCache.InvalidateAll()
	httputil.RespondWithOK(c, gin.H{"id": authorID, "name": name})
}

// repointPrimaryAuthor is the method form of the package function of the same
// name (reclassify.go), which package server's AI apply op shares.
func (h *Handler) repointPrimaryAuthor(book *database.BookCore, deletedAuthorID int, newPrimary *database.Author) {
	repointPrimaryAuthor(h.store, book, deletedAuthorID, newPrimary)
}

// SplitCompositeAuthor splits an author like "Author1 / Author2" or "Author1, Author2"
// into individual author records, relinking all books to each new author.
// Implements POST /authors/:id/split.
func (h *Handler) SplitCompositeAuthor(c *gin.Context) {
	authorID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid author ID")
		return
	}

	author, err := h.store.GetAuthorByID(authorID)
	if err != nil || author == nil {
		httputil.RespondWithNotFound(c, "author", "")
		return
	}

	// Optional: caller can provide explicit names to split into.
	//
	// "Optional" is why an EMPTY body stays valid and still auto-detects. But a
	// body that failed to parse is not the same as one that was never sent: the
	// caller DID supply explicit names, they were unreadable, Names fell to empty,
	// and the auto-detect below split the author some other way — mutating author
	// records into a shape nobody asked for, behind a 200.
	var req struct {
		Names []string `json:"names"`
	}
	if err := c.ShouldBindJSON(&req); err != nil && !errors.Is(err, io.EOF) {
		httputil.RespondWithBadRequest(c, "invalid request body: "+err.Error())
		return
	}

	// If no explicit names, auto-detect split
	names := req.Names
	if len(names) == 0 {
		names = dedup.SplitCompositeAuthorName(author.Name)
	}
	if len(names) <= 1 {
		httputil.RespondWithBadRequest(c, "author name does not appear to be composite")
		return
	}

	// Create or find each individual author
	var newAuthors []database.Author
	for _, name := range names {
		name = strings.TrimSpace(name)
		if name == "" {
			continue
		}
		existing, err := h.store.GetAuthorByName(name)
		if err == nil && existing != nil {
			newAuthors = append(newAuthors, *existing)
			continue
		}
		created, err := h.store.CreateAuthor(name)
		if err != nil {
			// A part the creation gate refuses is the caller's input, not a
			// server fault: say which part and why, and change nothing.
			if implausible, ok := errors.AsType[*database.ImplausibleAuthorNameError](err); ok {
				httputil.RespondWithBadRequest(c, fmt.Sprintf("refusing to create author %q: %s", implausible.Name, implausible.Reason))
				return
			}
			httputil.InternalError(c, "failed to create author", err)
			return
		}
		newAuthors = append(newAuthors, *created)
	}

	// Get all books linked to the composite author, trash included: the
	// DeleteAuthor below sweeps trashed books' junction rows too.
	books, err := h.store.GetBooksByAuthorIDForRelinkCore(authorID)
	if err != nil {
		httputil.InternalError(c, "failed to get author books", err)
		return
	}

	booksUpdated := 0
	for _, book := range books {
		bookAuthors, err := h.store.GetBookAuthors(book.ID)
		if err != nil {
			continue
		}

		// Find the role/position of the composite author entry
		role := "author"
		for _, ba := range bookAuthors {
			if ba.AuthorID == authorID {
				role = ba.Role
				break
			}
		}

		// Remove composite author, add individual authors
		var updated []database.BookAuthor
		for _, ba := range bookAuthors {
			if ba.AuthorID != authorID {
				updated = append(updated, ba)
			}
		}
		for i, na := range newAuthors {
			// Check not already linked
			alreadyLinked := false
			for _, ba := range updated {
				if ba.AuthorID == na.ID {
					alreadyLinked = true
					break
				}
			}
			if !alreadyLinked {
				updated = append(updated, database.BookAuthor{
					BookID:   book.ID,
					AuthorID: na.ID,
					Role:     role,
					Position: len(updated) + i,
				})
			}
		}
		if err := h.store.SetBookAuthors(book.ID, updated); err != nil {
			continue
		}
		if len(newAuthors) > 0 {
			h.repointPrimaryAuthor(&book, authorID, &newAuthors[0])
		}
		booksUpdated++
	}

	// Delete the composite author, unless a book the loop above skipped still
	// credits it.
	if h.refuseDeleteWhileLinked(c, authorID) {
		return
	}
	if err := h.store.DeleteAuthor(authorID); err != nil {
		httputil.InternalError(c, "failed to delete author", err)
		return
	}

	result := make([]gin.H, len(newAuthors))
	for i, a := range newAuthors {
		result[i] = gin.H{"id": a.ID, "name": a.Name}
	}

	h.dedupCache.Invalidate("author-duplicates")
	h.authorsCache.InvalidateAll()
	httputil.RespondWithOK(c, gin.H{"authors": result, "books_updated": booksUpdated})
}

// MergeAuthors implements POST /authors/merge.
func (h *Handler) MergeAuthors(c *gin.Context) {
	var req struct {
		KeepID   int   `json:"keep_id" binding:"required"`
		MergeIDs []int `json:"merge_ids" binding:"required"`
		// HonorLocks is optional; absent means true (see AuthorMergeOpParams).
		HonorLocks *bool `json:"honor_locks"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	if len(req.MergeIDs) == 0 {
		httputil.RespondWithBadRequest(c, "merge_ids must not be empty")
		return
	}

	keepAuthor, err := h.store.GetAuthorByID(req.KeepID)
	if err != nil || keepAuthor == nil {
		httputil.RespondWithNotFound(c, "author", "")
		return
	}

	params := AuthorMergeOpParams{
		KeepID:     req.KeepID,
		MergeIDs:   req.MergeIDs,
		KeepName:   keepAuthor.Name,
		HonorLocks: req.HonorLocks,
	}
	opID, ok := h.startEntityJob(c, taskstart.Request{Kind: "books.entities.author-merge", Params: params})
	if !ok {
		return
	}
	httputil.RespondWithSuccess(c, 202, entityOpResponse{
		ID:     opID,
		Type:   "entities.author-merge",
		Status: "queued",
	})
}

// entityOpResponse is what the async entity handlers return.
//
// They used to respond with the whole v1 database.Operation row. There is no
// such row now, and returning it was actively broken: the id in it named a v1
// operation, while the UI feeds that id straight to getOperationStatus, which
// reads /operations/v2/:id. The v2 row has a different id, so the lookup 404'd
// and DedupAuthorTab reported "Failed to merge" for merges that had in fact
// succeeded. The id here is the v2 run's own, so polling resolves.
//
// Field names match what the frontend Operation type reads.
type entityOpResponse struct {
	ID     string `json:"id"`
	Type   string `json:"type"`
	Status string `json:"status"`
}

// DeleteAuthor implements DELETE /authors/:id.
func (h *Handler) DeleteAuthor(c *gin.Context) {
	authorID, err := strconv.Atoi(c.Param("id"))
	if err != nil || authorID <= 0 {
		httputil.RespondWithBadRequest(c, "invalid author ID")
		return
	}
	// "Is anything still pointing at this author?" is NOT the question
	// GetBooksByAuthorIDCore answers — it skips trashed and non-primary books,
	// which still hold the author_id, and it is a per-author listing rather than
	// a junction-aware reference count. Deleting on its zero is what stranded
	// 13,322 books behind 6,893 series on the series side of this same bug; see
	// internal/books/store/author_bookref.go.
	refCounts, err := authorRefCounts(h.store)
	if err != nil {
		httputil.InternalError(c, "failed to count author references", err)
		return
	}
	if refCounts[authorID] > 0 {
		httputil.RespondWithConflict(c, "cannot delete author with books")
		return
	}
	if err := h.store.DeleteAuthor(authorID); err != nil {
		httputil.InternalError(c, "failed to delete author", err)
		return
	}
	h.authorsCache.InvalidateAll()
	httputil.RespondWithOK(c, gin.H{"message": "author deleted"})
}

// BulkDeleteAuthors deletes multiple zero-book authors at once.
// Implements POST /authors/bulk-delete.
func (h *Handler) BulkDeleteAuthors(c *gin.Context) {
	var req struct {
		IDs []int `json:"ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	deleted := 0
	skipped := 0
	var errors []string
	// Counted ONCE for the whole library rather than per author. That is both the
	// only form in which "referenced by nothing" is answerable — the per-author
	// getter skips trashed and non-primary books that still hold the author_id,
	// and misses junction-only co-author credits entirely — and cheaper than one
	// scan per requested ID.
	refCounts, err := authorRefCounts(h.store)
	if err != nil {
		httputil.InternalError(c, "failed to count author references", err)
		return
	}
	for _, id := range req.IDs {
		if refCounts[id] > 0 {
			skipped++
			continue
		}
		if err := h.store.DeleteAuthor(id); err != nil {
			errors = append(errors, fmt.Sprintf("author %d: %v", id, err))
			continue
		}
		deleted++
	}
	if deleted > 0 {
		h.authorsCache.InvalidateAll()
	}
	httputil.RespondWithOK(c, gin.H{
		"deleted": deleted,
		"skipped": skipped,
		"errors":  errors,
		"total":   len(req.IDs),
	})
}

// GetAuthorBooks implements GET /authors/:id/books.
func (h *Handler) GetAuthorBooks(c *gin.Context) {
	authorID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid author ID")
		return
	}
	booksCore, err := h.store.GetBooksByAuthorIDCore(authorID)
	if err != nil {
		httputil.InternalError(c, "failed to get author books", err)
		return
	}
	// h.enrichBooks (injected from package server, see wire_handlers.go) is
	// shared with full-fidelity Book sources elsewhere, so its signature
	// stays []database.Book — convert back via BookCore.ToBook() rather than
	// widening that shared response-building code (out of scope for
	// STOREFID P3-W2). The heavy fields it would enrich with were already
	// absent from this SLIM getter before this change; no behavior change.
	books := visibleBooks(c, booksCore)

	enriched := h.enrichBooks(books)
	httputil.RespondWithOK(c, gin.H{"items": enriched, "count": len(enriched)})
}

// GetAuthorAliases implements GET /authors/:id/aliases.
func (h *Handler) GetAuthorAliases(c *gin.Context) {
	authorID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid author ID")
		return
	}
	aliases, err := h.store.GetAuthorAliases(authorID)
	if err != nil {
		httputil.InternalError(c, "failed to get author aliases", err)
		return
	}
	httputil.RespondWithOK(c, gin.H{"aliases": aliases})
}

// CreateAuthorAlias implements POST /authors/:id/aliases.
func (h *Handler) CreateAuthorAlias(c *gin.Context) {
	authorID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid author ID")
		return
	}
	var req struct {
		AliasName string `json:"alias_name"`
		AliasType string `json:"alias_type"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if req.AliasName == "" {
		httputil.RespondWithBadRequest(c, "alias_name is required")
		return
	}
	if req.AliasType == "" {
		req.AliasType = "alias"
	}
	alias, err := h.store.CreateAuthorAlias(authorID, req.AliasName, req.AliasType)
	if err != nil {
		httputil.InternalError(c, "failed to create author alias", err)
		return
	}
	h.authorsCache.InvalidateAll()
	httputil.RespondWithCreated(c, alias)
}

// DeleteAuthorAlias implements DELETE /authors/:id/aliases/:aliasId.
func (h *Handler) DeleteAuthorAlias(c *gin.Context) {
	aliasID, err := strconv.Atoi(c.Param("aliasId"))
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid alias ID")
		return
	}
	if err := h.store.DeleteAuthorAlias(aliasID); err != nil {
		httputil.InternalError(c, "failed to delete author alias", err)
		return
	}
	h.authorsCache.InvalidateAll()
	httputil.RespondWithOK(c, gin.H{"status": "deleted"})
}

// ReclassifyAuthorAsNarrator implements POST /authors/:id/reclassify-as-narrator.
//
// It does not reclassify in the request: it checks the author exists and queues
// entities.author-reclassify, which journals every write under its own operation
// id so the reclassify can be undone, and answers 202 with that operation. The
// route used to run the move inline with no operation to journal under, so a
// button press deleted the author with no way back. The body of the move is
// ReclassifyAuthorAsNarrator (this package), which the op calls.
func (h *Handler) ReclassifyAuthorAsNarrator(c *gin.Context) {
	authorID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid author ID")
		return
	}

	// Refuse an author that is not there now rather than queue an op that fails.
	// GetAuthorByID follows the author tombstone: a merged-away id answers with the
	// author it became, whose ID differs, and reclassifying that answer would turn
	// the WRONG author into a narrator.
	author, err := h.store.GetAuthorByID(authorID)
	if err != nil || author == nil || author.ID != authorID {
		httputil.RespondWithNotFound(c, "author", "")
		return
	}

	opID, ok := h.startEntityJob(c, taskstart.Request{Kind: "books.entities.author-reclassify", Params: AuthorReclassifyOpParams{AuthorID: authorID}})
	if !ok {
		return
	}
	httputil.RespondWithSuccess(c, 202, entityOpResponse{
		ID:     opID,
		Type:   AuthorReclassifyOpID,
		Status: "queued",
	})
}

// ResolveProductionAuthor attempts to find real authors for books attributed to
// a production company by searching metadata sources by title only and optionally
// using AI cover art analysis. Implements POST /authors/:id/resolve-production.
func (h *Handler) ResolveProductionAuthor(c *gin.Context) {
	authorID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid author ID")
		return
	}

	author, err := h.store.GetAuthorByID(authorID)
	if err != nil || author == nil {
		httputil.RespondWithNotFound(c, "author", "")
		return
	}

	if !dedup.IsProductionCompany(author.Name) {
		httputil.RespondWithBadRequest(c, fmt.Sprintf("%q is not a recognized production company", author.Name))
		return
	}

	params := resolveProductionAuthorOpParams{
		AuthorID:       authorID,
		ProdAuthorName: author.Name,
	}
	opID, ok := h.startEntityJob(c, taskstart.Request{Kind: "books.entities.resolve-production-author", Params: params})
	if !ok {
		return
	}
	httputil.RespondWithSuccess(c, 202, gin.H{"operation": entityOpResponse{
		ID:     opID,
		Type:   "entities.resolve-production-author",
		Status: "queued",
	}})
}

// --- Series ---

// CountSeries implements GET /series/count.
func (h *Handler) CountSeries(c *gin.Context) {
	count, err := h.store.CountSeries()
	if err != nil {
		httputil.InternalError(c, "failed to count series", err)
		return
	}
	if audience.FromContext(c.Request.Context()) != audience.Everything {
		built, err := h.authorSeriesService.ListSeriesWithCounts()
		if err != nil {
			httputil.InternalError(c, "failed to count series", err)
			return
		}
		narrowed, ok := h.narrowSeries(c, built)
		if !ok {
			return
		}
		count -= len(built.Items) - len(narrowed.Items)
	}
	httputil.RespondWithOK(c, gin.H{"count": count})
}

// ListSeries implements GET /series with the same optional parameters as
// ListAuthors, over the series list (WEB-02):
//
//	limit, offset  window over the matches
//	q              case-insensitive substring of the series or author name
//	filter         with_books | empty | all (default all)
//	sort, order    name | author_name | book_count | id, asc | desc
//
// `count` is the number of matches across every page, `total` the whole table.
// A request with none of these parameters still returns every series in the
// cached order; the Library page's series filter reads the list that way.
func (h *Handler) ListSeries(c *gin.Context) {
	q, ok := parseListQuery(c)
	if !ok {
		return
	}
	if err := q.ValidateSeries(); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	resp, err := h.SeriesList(c.Request.Context())
	if err != nil {
		httputil.InternalError(c, "failed to list series", err)
		return
	}
	if resp == nil || !q.Narrows() {
		httputil.RespondWithOK(c, resp)
		return
	}
	httputil.RespondWithOK(c, resp.Apply(q))
}

// GetSeriesBooks implements GET /series/:id/books.
func (h *Handler) GetSeriesBooks(c *gin.Context) {
	seriesID, err := strconv.Atoi(c.Param("id"))
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid series ID")
		return
	}
	booksCore, err := h.store.GetBooksBySeriesIDCore(seriesID)
	if err != nil {
		httputil.InternalError(c, "failed to get series books", err)
		return
	}
	// h.enrichBooks (injected from package server, see wire_handlers.go) is
	// shared with full-fidelity Book sources elsewhere, so its signature
	// stays []database.Book — convert back via BookCore.ToBook() rather than
	// widening that shared response-building code (out of scope for
	// STOREFID W4, matching the GetAuthorBooks convention above). The heavy
	// fields it would enrich with were already absent from this SLIM getter
	// before this change; no behavior change.
	books := visibleBooks(c, booksCore)

	enriched := h.enrichBooks(books)
	httputil.RespondWithOK(c, gin.H{"items": enriched, "count": len(enriched)})
}

// RenameSeries implements PUT /series/:id/name.
func (h *Handler) RenameSeries(c *gin.Context) {
	seriesID, err := strconv.Atoi(c.Param("id"))
	if err != nil || seriesID <= 0 {
		httputil.RespondWithBadRequest(c, "invalid series ID")
		return
	}
	var req struct {
		Name string `json:"name" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		httputil.RespondWithBadRequest(c, "name must not be empty")
		return
	}
	h.enqueueSeriesRename(c, seriesID, name)
}

// enqueueSeriesRename is the shared tail of RenameSeries and UpdateSeriesName:
// 404 for an unknown series, then enqueue entities.series-rename and answer 202
// with the v2 op id. The op does the rename and journals the undo row; the
// caches are invalidated there, after the write.
//
// There is no 409: the synchronous handlers never refused a name another
// series already holds (PebbleStore.UpdateSeriesName overwrites the name-index
// key) and the op keeps that behaviour.
func (h *Handler) enqueueSeriesRename(c *gin.Context, seriesID int, name string) {
	series, err := h.store.GetSeriesByID(seriesID)
	if err != nil {
		httputil.InternalError(c, "failed to look up series", err)
		return
	}
	if series == nil {
		httputil.RespondWithNotFound(c, "series", strconv.Itoa(seriesID))
		return
	}
	params := seriesRenameOpParams{SeriesID: seriesID, Name: name}
	opID, ok := h.startEntityJob(c, taskstart.Request{Kind: "books.entities.series-rename", Params: params})
	if !ok {
		return
	}
	httputil.RespondWithSuccess(c, 202, entityOpResponse{
		ID:     opID,
		Type:   seriesRenameOpID,
		Status: "queued",
	})
}

// startEntityJob starts r and answers 500 itself when it cannot. It returns the
// run id and true on success.
func (h *Handler) startEntityJob(c *gin.Context, r taskstart.Request) (string, bool) {
	opID, err := h.start.Start(c.Request.Context(), r)
	if err != nil {
		httputil.InternalError(c, "failed to enqueue operation", err)
		return "", false
	}
	return opID, true
}

// SplitSeries implements POST /series/:id/split.
func (h *Handler) SplitSeries(c *gin.Context) {
	seriesID, err := strconv.Atoi(c.Param("id"))
	if err != nil || seriesID <= 0 {
		httputil.RespondWithBadRequest(c, "invalid series ID")
		return
	}
	var req struct {
		BookIDs []string `json:"book_ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if len(req.BookIDs) == 0 {
		httputil.RespondWithBadRequest(c, "book_ids must not be empty")
		return
	}
	oldSeries, err := h.store.GetSeriesByID(seriesID)
	if err != nil || oldSeries == nil {
		httputil.RespondWithNotFound(c, "series", "")
		return
	}
	newSeries, err := h.store.CreateSeries(oldSeries.Name+" (Split)", oldSeries.AuthorID)
	if err != nil {
		httputil.InternalError(c, "failed to create new series", err)
		return
	}
	moved := 0
	for _, bookID := range req.BookIDs {
		// ModifyBook sets SeriesID alone on the stored row; the old
		// GetBookByID -> UpdateBook(book) wrote the whole stale row back. A
		// book that is not (or no longer) in the old series is left alone.
		inSeries := false
		updated, err := h.store.ModifyBook(bookID, func(b *database.Book) error {
			if b.SeriesID == nil || *b.SeriesID != seriesID {
				return database.ErrSkipBookWrite
			}
			inSeries = true
			b.SeriesID = &newSeries.ID
			return nil
		})
		if err != nil || updated == nil || !inSeries {
			continue
		}
		moved++
	}
	if h.dedupCache != nil {
		h.dedupCache.Invalidate("series-duplicates")
	}
	h.seriesCache.InvalidateAll()
	httputil.RespondWithOK(c, gin.H{"new_series": newSeries, "books_moved": moved})
}

// DeleteEmptySeries implements DELETE /series/:id.
func (h *Handler) DeleteEmptySeries(c *gin.Context) {
	seriesID, err := strconv.Atoi(c.Param("id"))
	if err != nil || seriesID <= 0 {
		httputil.RespondWithBadRequest(c, "invalid series ID")
		return
	}
	// "Is anything still pointing at this series?" is NOT the question
	// GetBooksBySeriesIDCore answers — it skips trashed and non-primary books,
	// which still hold the series_id. Deleting on its zero is what stranded
	// 13,322 books behind 6,893 series that no longer exist; see
	// internal/books/store/series_bookref.go and executeSeriesPrune.
	refCounts, err := seriesRefCounts(h.store)
	if err != nil {
		httputil.InternalError(c, "failed to count series references", err)
		return
	}
	if refCounts[seriesID] > 0 {
		httputil.RespondWithConflict(c, "cannot delete series with books")
		return
	}
	if err := h.store.DeleteSeries(seriesID); errors.Is(err, database.ErrSeriesReferenced) {
		// A book joined the series after the count above.
		httputil.RespondWithConflict(c, "cannot delete series with books")
		return
	} else if err != nil {
		httputil.InternalError(c, "failed to delete series", err)
		return
	}
	h.seriesCache.InvalidateAll()
	httputil.RespondWithOK(c, gin.H{"message": "series deleted"})
}

// BulkDeleteSeries deletes multiple empty series at once.
// Implements POST /series/bulk-delete.
func (h *Handler) BulkDeleteSeries(c *gin.Context) {
	var req struct {
		IDs []int `json:"ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	deleted := 0
	skipped := 0
	var failures []string
	// Counted ONCE for the whole library rather than per series. That is both the
	// only form in which "referenced by nothing" is answerable — the per-series
	// getter skips trashed and non-primary books that still hold the series_id —
	// and cheaper than one scan per requested ID.
	refCounts, err := seriesRefCounts(h.store)
	if err != nil {
		httputil.InternalError(c, "failed to count series references", err)
		return
	}
	for _, id := range req.IDs {
		if refCounts[id] > 0 {
			skipped++
			continue
		}
		if err := h.store.DeleteSeries(id); errors.Is(err, database.ErrSeriesReferenced) {
			skipped++ // a book joined the series after the count above
			continue
		} else if err != nil {
			failures = append(failures, fmt.Sprintf("series %d: %v", id, err))
			continue
		}
		deleted++
	}
	if deleted > 0 {
		h.seriesCache.InvalidateAll()
	}
	httputil.RespondWithOK(c, gin.H{
		"deleted": deleted,
		"skipped": skipped,
		"errors":  failures,
		"total":   len(req.IDs),
	})
}

// UpdateSeriesName implements PATCH /series/:id.
//
// The request body has only a name: there is no other series field this
// endpoint writes (unknown JSON keys are ignored, as before). So the whole
// PATCH is the queued entities.series-rename op, and it stays atomic.
func (h *Handler) UpdateSeriesName(c *gin.Context) {
	idStr := c.Param("id")
	id := 0
	if _, err := fmt.Sscanf(idStr, "%d", &id); err != nil || id <= 0 {
		httputil.RespondWithBadRequest(c, "invalid series id")
		return
	}
	var req struct {
		Name string `json:"name" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	name := strings.TrimSpace(req.Name)
	if name == "" {
		httputil.RespondWithBadRequest(c, "name cannot be empty")
		return
	}
	h.enqueueSeriesRename(c, id, name)
}

// --- Narrators ---

// ListNarrators implements GET /narrators.
func (h *Handler) ListNarrators(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	narrators, err := h.NarratorList(c.Request.Context())
	if err != nil {
		httputil.InternalError(c, "failed to list narrators", err)
		return
	}
	httputil.RespondWithOK(c, narrators)
}

// CountNarrators implements GET /narrators/count.
func (h *Handler) CountNarrators(c *gin.Context) {
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	narrators, err := h.NarratorList(c.Request.Context())
	if err != nil {
		httputil.InternalError(c, "failed to count narrators", err)
		return
	}
	httputil.RespondWithOK(c, gin.H{"count": len(narrators)})
}

// refuseDeleteWhileLinked runs database.VerifyAuthorUnlinked before a split or
// reclassify deletes the author, and writes the response when it refuses: 409
// when a book still credits the author, 500 when the re-check itself failed.
// It returns true when the caller must stop without deleting.
func (h *Handler) refuseDeleteWhileLinked(c *gin.Context, authorID int) bool {
	err := database.VerifyAuthorUnlinked(h.store, authorID)
	if err == nil {
		return false
	}
	if errors.Is(err, database.ErrAuthorStillLinked) {
		httputil.RespondWithConflict(c, err.Error())
		return true
	}
	httputil.InternalError(c, "failed to re-check author links before delete", err)
	return true
}

// visibleBooks converts rows to books, keeping only those the caller's
// audience may see (internal/audience).
func visibleBooks(c *gin.Context, rows []database.BookCore) []database.Book {
	aud := audience.FromContext(c.Request.Context())
	books := make([]database.Book, 0, len(rows))
	for i := range rows {
		b := rows[i].ToBook()
		if aud.Allows(&b) {
			books = append(books, b)
		}
	}
	return books
}

// allowedBooks is books without those the caller's audience may not see, never
// nil.
func allowedBooks(c *gin.Context, books []database.Book) []database.Book {
	aud := audience.FromContext(c.Request.Context())
	out := make([]database.Book, 0, len(books))
	for i := range books {
		if aud.Allows(&books[i]) {
			out = append(out, books[i])
		}
	}
	return out
}

// hiddenCredits is what the books hidden from the caller add to the work and
// narrator lists, nil for the owner. On false the 500 is written.
func (h *Handler) hiddenCredits(c *gin.Context) (*audiobooks.HiddenCredits, bool) {
	hidden, err := audiobooks.HiddenCreditsFrom(c.Request.Context(), h.store)
	if err != nil {
		httputil.InternalError(c, "failed to apply book visibility", err)
		return nil, false
	}
	return hidden, true
}

func visibleWorks(hidden *audiobooks.HiddenCredits, works []database.Work) []database.Work {
	if hidden == nil {
		return works
	}
	out := make([]database.Work, 0, len(works))
	for _, w := range works {
		if !hidden.HidesWork(w.ID) {
			out = append(out, w)
		}
	}
	return out
}

func visibleNarrators(hidden *audiobooks.HiddenCredits, narrators []database.Narrator) []database.Narrator {
	if hidden == nil {
		return narrators
	}
	out := make([]database.Narrator, 0, len(narrators))
	for _, n := range narrators {
		if !hidden.HidesNarrator(n.ID) {
			out = append(out, n)
		}
	}
	return out
}

// excludedFor is what the caller's audience may not see (internal/audience),
// nil for the owner. It answers 500 and reports false when that cannot be
// worked out: an owner's list is never served in place of a narrowed one.
func (h *Handler) excludedFor(c *gin.Context) (*audiobooks.Excluded, bool) {
	ex, err := audiobooks.ExcludedFrom(h.store, audience.FromContext(c.Request.Context()))
	if err != nil {
		httputil.InternalError(c, "failed to apply book visibility", err)
		return nil, false
	}
	return ex, true
}

// narrowAuthors is the author list as the caller's audience sees it: book
// counts without the books it may not see, and authors left with none dropped.
func (h *Handler) narrowAuthors(c *gin.Context, resp *audiobooks.AuthorWithCountListResponse) (*audiobooks.AuthorWithCountListResponse, bool) {
	ex, ok := h.excludedFor(c)
	if !ok {
		return nil, false
	}
	return ex.NarrowAuthors(resp), true
}

// AuthorList is every author with counts, as the audience of ctx sees them.
// The answer may be the shared cached list: never change it in place.
func (h *Handler) AuthorList(ctx context.Context) (*audiobooks.AuthorWithCountListResponse, error) {
	resp, ok := h.authorsCache.Get("all")
	if !ok {
		var err error
		if resp, err = h.authorSeriesService.ListAuthorsWithCounts(); err != nil {
			return nil, err
		}
		h.authorsCache.Set("all", resp)
	}
	if resp == nil {
		return nil, nil
	}
	ex, err := audiobooks.ExcludedFrom(h.store, audience.FromContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("apply book visibility: %w", err)
	}
	return ex.NarrowAuthors(resp), nil
}

// SeriesList is AuthorList for series.
func (h *Handler) SeriesList(ctx context.Context) (*audiobooks.SeriesWithCountsResponse, error) {
	resp, ok := h.seriesCache.Get("all")
	if !ok {
		var err error
		if resp, err = h.authorSeriesService.ListSeriesWithCounts(); err != nil {
			return nil, err
		}
		h.seriesCache.Set("all", resp)
	}
	if resp == nil {
		return nil, nil
	}
	ex, err := audiobooks.ExcludedFrom(h.store, audience.FromContext(ctx))
	if err != nil {
		return nil, fmt.Errorf("apply book visibility: %w", err)
	}
	return ex.NarrowSeries(resp), nil
}

// NarratorList is AuthorList for narrators, which carry no counts.
func (h *Handler) NarratorList(ctx context.Context) ([]database.Narrator, error) {
	narrators, err := h.store.ListNarrators()
	if err != nil {
		return nil, err
	}
	hidden, err := audiobooks.HiddenCreditsFrom(ctx, h.store)
	if err != nil {
		return nil, fmt.Errorf("apply book visibility: %w", err)
	}
	return visibleNarrators(hidden, narrators), nil
}

// narrowSeries is narrowAuthors for series.
func (h *Handler) narrowSeries(c *gin.Context, resp *audiobooks.SeriesWithCountsResponse) (*audiobooks.SeriesWithCountsResponse, bool) {
	ex, ok := h.excludedFor(c)
	if !ok {
		return nil, false
	}
	return ex.NarrowSeries(resp), true
}

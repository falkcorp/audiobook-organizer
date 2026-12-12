// file: internal/server/handlers/dedup/handler.go
// version: 1.35.0
// guid: d1b9e024-d28c-4d62-8f90-96d7064559c4
// last-edited: 2026-12-07

// Package deduphandler hosts the dedup-domain HTTP handlers extracted from the
// server package: dedup candidate / cluster / series listing, link / reject /
// remove, bulk link, stats, CSV/JSON export, and the dedup / embed / acoustid
// scan triggers, plus the per-segment acoustid compare endpoint.
//
// Dependencies that lived on the *Server receiver are reached through narrow
// interfaces (DedupStore, OperationsRegistry, MergeService, DedupEngine) plus
// the concrete *database.EmbeddingStore (heavy multi-method use of a clean db
// type) and books' publisher seam (topics.Publisher) and an injected func
// (markDuplicatesFlaggedDirty) that wraps a *Server method which stays in
// package server (it is shared with other domains). As a result package deduphandler never imports package server.
//
// The store and the embedding store are WIRE-TIME SNAPSHOTS (assigned once in
// New, never swapped after that). opRegistry / mergeService / dedupEngine are
// also interface snapshots taken at wire time (assigned once in registry_wire,
// before setupRoutes, and never swapped), each guarded against typed-nil boxing
// by the controller.
//
// NAME NOTE: this package is `deduphandler` (dir internal/server/handlers/dedup/)
// to avoid clashing with the dedup ENGINE package internal/dedup, imported here
// under its normal `dedup` name.

package deduphandler

import (
	"context"
	"encoding/csv"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applycap"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/gin-gonic/gin"
)

// bothUnmatchedScanLimit is the ceiling ≥ the max candidate population;
// ListCandidates treats limit <= 0 as 50, so this must never be removed or
// set below the population — see spec §C4. The both_unmatched triage view
// filters on the Book side (which book has matched metadata), a signal the
// store cannot pre-filter on, so the handler must fetch the whole
// status/layer-filtered candidate set and filter + paginate in-handler
// (see the both_unmatched handling below); 1_000_000 comfortably exceeds
// the ~387k pending pre-drain candidate population.
const bothUnmatchedScanLimit = 1_000_000

// exportRowCap bounds one export file. A var so a test can lower it.
var exportRowCap = 100000

// Handler hosts the dedup-domain HTTP endpoints.
type Handler struct {
	// store is the wire-time snapshot of the database store. All handlers read
	// from this field directly (no lazy provider needed).
	store DedupStore

	// seriesBooks backs the list's series_id filter (see SeriesBooksStore).
	// Same wire-time snapshot as store, held separately so DedupStore stays
	// within the interface-width limit.
	seriesBooks SeriesBooksStore

	// embeddingStore is the wire-time snapshot of the concrete
	// *database.EmbeddingStore. Concrete pointer (not interface) because
	// EmbeddingStore is a clean db type under heavy multi-method use.
	embeddingStore *database.EmbeddingStore

	// opRegistry backs the scan-trigger endpoints. Interface snapshot guarded by
	// the controller against typed-nil boxing so the in-method `== nil` guards
	// (mirroring the old `s.opRegistry == nil` checks) hold.
	opRegistry OperationsRegistry

	// mergeService backs the merge / bulk-merge / cluster / series endpoints.
	// Interface snapshot, typed-nil guarded by the controller.
	mergeService MergeService

	// dedupEngine backs mergeDedupCandidate's post-merge orphan sweep. Interface
	// snapshot, typed-nil guarded by the controller.
	dedupEngine DedupEngine

	// events is books' publisher seam (topics.Publisher), shared with the
	// audiobooks / metadata domains: the plugin bus until the F7-09 flip. nil
	// publishes nothing.
	events topics.Publisher

	// markDuplicatesFlaggedDirty wraps *Server.markDuplicatesFlaggedDirty, which
	// stays in package server (shared elsewhere). The controller passes
	// s.markDuplicatesFlaggedDirty.
	markDuplicatesFlaggedDirty func(reason string)

	// restoreBulkLabel overrides embeddingStore.RestoreLabelAfterBulkRevert,
	// held as a field only so a test can make the restore fail after the
	// status step (export_test.go). nil = the store's own method.
	restoreBulkLabel func(candidateID int64) (bool, error)

	// setCandidateStatus overrides embeddingStore.UpdateCandidateStatus for the
	// cluster verbs' per-pair writes, held as a field only so a test can make
	// individual writes fail (export_test.go). nil = the store's own method.
	setCandidateStatus func(id int64, status string) error

	// getCandidate overrides embeddingStore.GetCandidateByID for the named-pair
	// reject's per-pair read, held as a field only so a test can make a read
	// fail (export_test.go). nil = the store's own method.
	getCandidate func(id int64) (*database.DedupCandidate, error)

	// bulkApplyMax reads the configured bulk-apply cap at request time, so a
	// config change takes effect without re-wiring. Nil means applycap's default.
	bulkApplyMax func() int
}

// SetBulkApplyMax injects the bulk-apply cap accessor (BulkApplyMaxItems).
func (h *Handler) SetBulkApplyMax(f func() int) { h.bulkApplyMax = f }

// bulkApplyCap is the configured cap, or 0 (applycap's default) when unset.
func (h *Handler) bulkApplyCap() int {
	if h.bulkApplyMax == nil {
		return 0
	}
	return h.bulkApplyMax()
}

// readCandidate is the named-pair reject's per-pair read.
func (h *Handler) readCandidate(es *database.EmbeddingStore, id int64) (*database.DedupCandidate, error) {
	if h.getCandidate != nil {
		return h.getCandidate(id)
	}
	return es.GetCandidateByID(id)
}

// writeCandidateStatus is the cluster verbs' per-pair status write.
func (h *Handler) writeCandidateStatus(es *database.EmbeddingStore, id int64, status string) error {
	if h.setCandidateStatus != nil {
		return h.setCandidateStatus(id, status)
	}
	return es.UpdateCandidateStatus(id, status)
}

// New constructs a dedup Handler from its dependencies.
func New(
	store DedupStore,
	seriesBooks SeriesBooksStore,
	embeddingStore *database.EmbeddingStore,
	opRegistry OperationsRegistry,
	mergeService MergeService,
	dedupEngine DedupEngine,
	events topics.Publisher,
	markDuplicatesFlaggedDirty func(reason string),
) *Handler {
	return &Handler{
		store:                      store,
		seriesBooks:                seriesBooks,
		embeddingStore:             embeddingStore,
		opRegistry:                 opRegistry,
		mergeService:               mergeService,
		dedupEngine:                dedupEngine,
		events:                     events,
		markDuplicatesFlaggedDirty: markDuplicatesFlaggedDirty,
	}
}

// candidateFilterFromQuery turns the list endpoint's query string into a
// store filter (everything except paging). ListDedupCandidates and
// ExportDedupCandidates both call it, so an export of the same query is the same
// set of rows the lane shows: a filter parsed in only one of them is the bug
// where the export silently ignored band, q and entity_id. It writes the error
// response itself and returns false when the request is refused.
func (h *Handler) candidateFilterFromQuery(c *gin.Context) (database.CandidateFilter, bool) {
	return h.candidateFilterFromParams(c, c.Query)
}

// candidateFilterFromParams is candidateFilterFromQuery over any source of the
// same named parameters: the list and export read them from the query string,
// book-pair-counts from its JSON body, so a count and the list it describes
// cannot disagree about what a parameter means.
func (h *Handler) candidateFilterFromParams(c *gin.Context, param func(string) string) (database.CandidateFilter, bool) {
	filter := database.CandidateFilter{}
	if v := param("entity_type"); v != "" {
		filter.EntityType = v
	}
	if v := param("status"); v != "" {
		filter.Status = v
	}
	if v := param("layer"); v != "" {
		filter.Layer = v
	}
	if v := param("min_similarity"); v != "" {
		f, err := strconv.ParseFloat(v, 64)
		if err != nil {
			httputil.RespondWithBadRequest(c, "invalid min_similarity")
			return filter, false
		}
		filter.MinSimilarity = &f
	}
	// T016: band filter — evaluated at the store scan level so pagination
	// totals are accurate even on large datasets.
	if v := param("band"); v != "" {
		filter.Band = v
	}
	// entity_id backs the ?book= deep link. Before this existed the frontend
	// filtered the loaded page client-side, so arriving for a book whose
	// candidate sat on page 2 showed an empty list under a banner naming it.
	if v := param("entity_id"); v != "" {
		filter.EntityID = v
	}
	// series_id lists the pairs whose BOTH books belong to that series -- the
	// rows the By-series view's counts are made of. The series' book ids are
	// resolved first (one read of the series' books) and the pair predicate runs at
	// scan level, so paging and `total` cover the whole series.
	if v := param("series_id"); v != "" {
		sid, perr := strconv.Atoi(v)
		if perr != nil || sid <= 0 {
			httputil.RespondWithBadRequest(c, "invalid series_id")
			return filter, false
		}
		// Every version, not only primaries: a pair can name a non-primary
		// version. The store answers from its series index when that is complete;
		// on a Pebble-only store it falls back to a scan of the library, so this
		// is one read per request, not a free one.
		books, berr := h.seriesBooks.GetBooksBySeriesIDAllVersions(sid)
		if berr != nil {
			httputil.InternalError(c, "failed to resolve series books", berr)
			return filter, false
		}
		filter.SeriesScoped = true
		filter.SeriesBookIDs = make(map[string]struct{}, len(books))
		for _, b := range books {
			filter.SeriesBookIDs[b.ID] = struct{}{}
		}
	}
	// source=manual lists the hand-enqueued candidates, including scanner
	// rows a human pinned (those keep their scanner layer, so layer=manual
	// alone would miss them).
	if v := param("source"); v != "" {
		filter.Source = v
	}
	// q is the panel's free-text search. Until this existed the search box
	// filtered only the rows already fetched -- 50 of 40,251 candidates in
	// production -- so typing a title that sat on any other page returned
	// nothing, with no error to distinguish "not in the queue" from "not on
	// this page".
	//
	// The needle is applied in two places because it has two possible homes:
	// filter.Search matches the candidate row's own layer/band/entity IDs,
	// while the book-derived fields (title, author, path) are resolved to a
	// book-ID set FIRST and matched via SearchEntityIDs. Both are scan-level,
	// so `total` stays consistent with the rows returned.
	if v := strings.TrimSpace(param("q")); v != "" {
		filter.Search = v
		ids, rerr := resolveBookIDsMatching(h.store, v)
		if rerr != nil {
			// Fail the request rather than falling back to a row-only match:
			// a partial search returns a SHORT result set under a 200, which
			// reads as "nothing matched" and is indistinguishable from a
			// correct empty result.
			httputil.InternalError(c, "failed to resolve dedup search", rerr)
			return filter, false
		}
		filter.SearchEntityIDs = ids
	}
	return filter, true
}

// ListDedupCandidates handles GET /api/v1/dedup/candidates.
//
// Query params:
//
//	entity_type — filter by entity type (e.g. "book")
//	status      — filter by status (e.g. "pending")
//	layer       — filter by detection layer (e.g. "embedding")
//	min_similarity (float) — lower-bound on raw similarity score
//	band        — filter by unified scoring band: CERTAIN|HIGH|MEDIUM|REVIEW
//	             (T016 extension; empty = no filter; pre-T015 rows without
//	             a stored band will not match any non-empty band filter)
//	series_id   — only pairs whose BOTH books are in this series
//	entity_id   — restrict to candidates where EITHER side of the pair is this
//	             entity ("this book's duplicates"). Filtered at scan level, so
//	             "total" reflects the whole matching set, not one page.
//	source      — "manual" lists hand-enqueued candidates (POST /dedup/candidates),
//	             including pinned scanner rows
//	include_breakdown=true — include score_breakdown (full signal array)
//	                         in each row; default false (payload savings)
//	limit (int, default 50), offset (int) — pagination
//
// Response shape (T016 contract, frozen for T017):
//
//	{ "candidates": [ candidateListItem, ... ], "total": N }
//
// Each candidateListItem extends DedupCandidate with a top-level "score"
// field (the composite 0–100 value). "band" is already part of
// DedupCandidate. "score_breakdown" is omitted unless include_breakdown=true.
func (h *Handler) ListDedupCandidates(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}

	filter, ok := h.candidateFilterFromQuery(c)
	if !ok {
		return
	}
	includeBreakdown := c.Query("include_breakdown") == "true"
	// include_books surfaces the full book objects (title/author/path/metadata)
	// inline on each candidate row so the unified dedup UI can render rich cards
	// without an N+2 per-book getBook() fan-out. The book lookups already happen
	// below for the dead-row existence filter, so this is nearly free.
	includeBooks := c.Query("include_books") == "true"
	// both_unmatched surfaces only pairs where NEITHER book has matched
	// metadata — the "both low-quality, need manual matching" triage view.
	// The match signal lives on the Book, not the candidate, so the store
	// cannot pre-filter it: when set, we fetch the full status/layer-filtered
	// candidate set and filter + paginate in-handler below.
	bothUnmatched := c.Query("both_unmatched") == "true"

	p := httputil.ParsePaginationParams(c)
	limit, offset := p.Limit, p.Offset
	if bothUnmatched {
		// Fetch everything matching the base filter; the store scans the whole
		// candidate table regardless, so this only widens the returned slice.
		filter.Limit = bothUnmatchedScanLimit
		filter.Offset = 0
	} else {
		filter.Limit = limit
		filter.Offset = offset
	}

	candidates, total, err := es.ListCandidates(filter)
	if err != nil {
		httputil.InternalError(c, "failed to list dedup candidates", err)
		return
	}

	// MAYDEPLOY-B4: defensive filter — drop candidate rows whose
	// referenced book IDs no longer exist in the book table. This is
	// the safety net to B3's proactive cleanup: even if a stale row
	// slips through (race, missed delete, crash between cleanup runs),
	// the UI never shows a candidate that would 404 when clicked.
	// Non-book entities (e.g. author) skip the existence check.
	//
	// The memoised lookup's *database.Book doubles as the include_books
	// enrichment payload below — no second fetch. A read ERROR is not a
	// missing book: it refuses the request instead of silently hiding the row.
	lookupBook := newBookLookup(h.store, len(candidates)*2)
	dropped := 0
	items := make([]gin.H, 0, len(candidates))
	for _, cand := range candidates {
		if cand.EntityType == "book" {
			dead, derr := isDeadBookRow(cand, lookupBook.get)
			if derr != nil {
				httputil.InternalError(c, "failed to read a candidate's book", derr)
				return
			}
			if dead {
				dropped++
				continue
			}
			// both_unmatched: keep only pairs where NEITHER side is matched.
			if bothUnmatched {
				keep, kerr := isBothUnmatchedPair(cand, lookupBook.get)
				if kerr != nil {
					httputil.InternalError(c, "failed to read a candidate's book", kerr)
					return
				}
				if !keep {
					continue
				}
			}
		} else if bothUnmatched {
			// Non-book entities carry no book metadata; exclude from this view.
			continue
		}
		// Build the response item: always include band + top-level score;
		// conditionally include score_breakdown.
		row := gin.H{
			"id":              cand.ID,
			"entity_type":     cand.EntityType,
			"entity_a_id":     cand.EntityAID,
			"entity_b_id":     cand.EntityBID,
			"layer":           cand.Layer,
			"similarity":      cand.Similarity,
			"llm_verdict":     cand.LLMVerdict,
			"llm_reason":      cand.LLMReason,
			"status":          cand.Status,
			"created_at":      cand.CreatedAt,
			"updated_at":      cand.UpdatedAt,
			"band":            cand.Band,
			"formula_version": cand.FormulaVersion,
			"source":          cand.Source,
			"source_note":     cand.SourceNote,
			// LLM advice on a pinned (manual) row: shown to the reviewer,
			// never acted on. Empty on every other row.
			"ai_advice_verdict": cand.AIAdviceVerdict,
			"ai_advice_reason":  cand.AIAdviceReason,
			"ai_advice_at":      cand.AIAdviceAt,
		}
		// Surface top-level score (avoids T017 having to unpack score_breakdown).
		// A provenance-only breakdown (an exact rule's record of why the row
		// exists) has no score; surfacing its 0 would show "0" beside a pair
		// the exact layer calls 100% similar.
		if cand.ScoreBreakdown != nil && !cand.ScoreBreakdown.IsProvenanceOnly() {
			row["score"] = cand.ScoreBreakdown.Score
		}
		if includeBreakdown {
			row["score_breakdown"] = cand.ScoreBreakdown
		}
		// Attach the cached book objects so the unified UI can render rich
		// cards (title/author/path/metadata-quality) inline. nil when the
		// entity is a non-book type or the lookup missed.
		if includeBooks {
			ba, aerr := lookupBook.get(cand.EntityAID)
			bb, berr := lookupBook.get(cand.EntityBID)
			if err := errors.Join(aerr, berr); err != nil {
				httputil.InternalError(c, "failed to read a candidate's book", err)
				return
			}
			row["book_a"] = ba
			row["book_b"] = bb
		}
		items = append(items, row)
	}
	if dropped > 0 {
		slog.Warn("dedup.list_candidates: filtered dead-book candidate rows",
			"dropped", dropped,
			"returned", len(items),
			"page_size", len(candidates),
			"note", "B3 cleanup may be lagging")
		// Reflect the filtered count in the total so pagination
		// hints stay roughly accurate from the client's view.
		if total >= dropped {
			total -= dropped
		}
	}

	// both_unmatched fetched the full candidate set and filtered in-handler, so
	// `items` holds every qualifying pair. Report the filtered total and slice
	// the requested page here.
	if bothUnmatched {
		total = len(items)
		start := min(offset, len(items))
		end := len(items)
		if limit > 0 {
			end = min(start+limit, len(items))
		}
		items = items[start:end]
	}

	// is_itunes is computed for the page being returned, not for the
	// both_unmatched scan's whole population: that view fetches every
	// qualifying pair and slices a page out of it, and a filesystem-resolving
	// guard per book of the unsliced set would be paid for rows nobody sees.
	if includeBooks {
		if err := attachBookViews(c.Request.Context(), h.store, items); err != nil {
			httputil.InternalError(c, "failed to build a candidate's book view", err)
			return
		}
	}

	httputil.RespondWithOK(c, gin.H{
		"candidates": items,
		"total":      total,
	})
}

// nameCache memoises author and series lookups for one response, so a page that
// names the same author on many pairs reads it once. It satisfies
// database.BookNameReader, which is how the candidate endpoints reuse the
// resolution the audiobooks endpoints use rather than re-deriving it.
type nameCache struct {
	store   database.BookNameReader
	authors map[int]*database.Author
	series  map[int]*database.Series
}

func newNameCache(store database.BookNameReader) *nameCache {
	return &nameCache{
		store:   store,
		authors: map[int]*database.Author{},
		series:  map[int]*database.Series{},
	}
}

func (n *nameCache) GetAuthorByID(id int) (*database.Author, error) {
	if a, ok := n.authors[id]; ok {
		return a, nil
	}
	a, err := n.store.GetAuthorByID(id)
	if err != nil {
		return nil, err // not cached: a transient error must not stick
	}
	n.authors[id] = a
	return a, nil
}

func (n *nameCache) GetSeriesByID(id int) (*database.Series, error) {
	if s, ok := n.series[id]; ok {
		return s, nil
	}
	s, err := n.store.GetSeriesByID(id)
	if err != nil {
		return nil, err
	}
	n.series[id] = s
	return s, nil
}

// attachBookViews replaces each row's book_a / book_b (*database.Book as
// stored) with a candidateBook carrying author_name, series_name and is_itunes,
// in place. A nil side (the entity is not a book, or the lookup missed) stays
// nil so it still serialises as null.
func attachBookViews(ctx context.Context, store DedupStore, items []gin.H) error {
	var books []*database.Book
	for _, row := range items {
		for _, k := range [...]string{"book_a", "book_b"} {
			if b, ok := row[k].(*database.Book); ok && b != nil {
				books = append(books, b)
			}
		}
	}
	flags, err := iTunesFlags(ctx, store, books)
	if err != nil {
		return err
	}
	names := newNameCache(store)
	for _, row := range items {
		for _, k := range [...]string{"book_a", "book_b"} {
			if b, ok := row[k].(*database.Book); ok && b != nil {
				w := candidateBook{Book: b}
				w.AuthorName, w.SeriesName = nonEmptyNames(names, b)
				if v, settled := flags[b.ID]; settled {
					w.IsITunes = &v
				}
				row[k] = w
			}
		}
	}
	return nil
}

// nonEmptyNames is database.ResolveBookNames with each empty name turned into
// a nil pointer, so omitempty drops the key exactly as enrichedBookResponse
// does.
func nonEmptyNames(r database.BookNameReader, b *database.Book) (author, series *string) {
	a, s := database.ResolveBookNames(r, b)
	if a != "" {
		author = &a
	}
	if s != "" {
		series = &s
	}
	return author, series
}

// GetDedupCandidateBreakdown handles GET /api/v1/dedup/candidates/:id/breakdown.
//
// Returns a single candidate's full comparison payload: the candidate row
// (including the full score_breakdown with all signals), plus both books'
// details (title, author, files) so the UI can render a side-by-side
// comparison without issuing additional requests.
//
// T016 contract (frozen for T017):
//
//	{
//	  "candidate": { ...DedupCandidate with score_breakdown... },
//	  "book_a":    { id, title, author_id, author_name, series_id, series_name, files: [...] },
//	  "book_b":    { id, title, author_id, author_name, series_id, series_name, files: [...] }
//	}
//
// Returns 404 when the candidate ID is not found.
// Returns 503 when the embedding store is unavailable.
func (h *Handler) GetDedupCandidateBreakdown(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}

	idStr := c.Param("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid candidate id")
		return
	}

	candidate, err := es.GetCandidateByID(id)
	if err != nil {
		httputil.InternalError(c, "failed to get candidate", err)
		return
	}
	if candidate == nil {
		httputil.RespondWithNotFound(c, "candidate", idStr)
		return
	}

	// Fetch both books and their files for the side-by-side comparison view.
	store := h.store
	type bookDetail struct {
		*database.Book
		// AuthorName / SeriesName are the audiobooks endpoints' display names
		// (database.ResolveBookNames); the drawer's author line reads them.
		AuthorName *string             `json:"author_name,omitempty"`
		SeriesName *string             `json:"series_name,omitempty"`
		Files      []database.BookFile `json:"files"`
		// Runtime is the canonical runtime (database.ComputeBookRuntime) the
		// dedup duration signals compare, with its coverage, so the drawer
		// shows "at least 40m (2 of 30 files)" instead of Book.Duration's
		// partial sum as the book's length.
		Runtime *database.BookRuntime `json:"runtime,omitempty"`
	}
	fetchBook := func(bookID string) *bookDetail {
		book, err := store.GetBookByID(bookID)
		if err != nil || book == nil {
			return nil
		}
		files, ferr := store.GetBookFiles(bookID)
		d := &bookDetail{Book: book, Files: files}
		d.AuthorName, d.SeriesName = nonEmptyNames(store, book)
		if ferr == nil {
			rt := database.ComputeBookRuntime(book, files)
			d.Runtime = &rt
		}
		return d
	}

	bookA := fetchBook(candidate.EntityAID)
	bookB := fetchBook(candidate.EntityBID)

	httputil.RespondWithOK(c, gin.H{
		"candidate": candidate,
		"book_a":    bookA,
		"book_b":    bookB,
	})
}

// RescoreDedupCandidates handles POST /api/v1/dedup/rescore.
//
// Re-runs unified.ComposeScore over the stored signal sets of all pending
// candidates and returns a per-band delta summary. Signals are read from the
// stored ScoreBreakdown — no re-collection or re-embedding is performed.
// Pre-T015 candidates with no stored signals are counted as "skipped".
//
// Request body (JSON, optional):
//
//	{ "apply": true }   // persist new scores+bands (default: false = dry-run)
//
// Response:
//
//	{
//	  "inspected":    N,   // total pending candidates examined
//	  "skipped":      N,   // pre-T015 rows with no stored signals
//	  "changed":      N,   // rows whose band or score changed
//	  "written":      N,   // changed rows the store confirmed it wrote
//	  "write_errors": N,   // changed rows it could NOT write (see below)
//	  "applied":      bool,
//	  "band_deltas":  { "HIGH→CERTAIN": 3, ... }
//	}
//
// Returns 500 when any changed row could not be written back: a re-band that
// only partly landed leaves the rest on the previous ladder's band, and this
// endpoint is the remedy other failures point at, so it must not report that
// as success.
//
// Returns 503 when the dedup engine is unavailable.
func (h *Handler) RescoreDedupCandidates(c *gin.Context) {
	if h.dedupEngine == nil {
		httputil.RespondWithServiceUnavailable(c, "dedup engine not available")
		return
	}

	var body struct {
		Apply bool `json:"apply"`
	}
	// Ignore parse errors; missing body → dry-run (apply=false).
	_ = c.ShouldBindJSON(&body)

	result, err := h.dedupEngine.Rescore(c.Request.Context(), body.Apply)
	if err != nil {
		httputil.InternalError(c, "rescore failed", err)
		return
	}
	// A partial write-back is a FAILURE, not a 200 with a footnote. Rescore
	// returns a nil error when some rows could not be re-banded (see
	// RescoreResult.WriteErrors), and those rows still carry the previous
	// ladder's band — which AutoResolveCertain then acts on. This endpoint is
	// what every partial-re-band message tells the operator to run, so
	// answering 200 here is the difference between "the remedy worked" and
	// "the remedy silently did half the job".
	if result.WriteErrors > 0 {
		// The message carries the counts, not just the log line: this is the
		// endpoint an operator reaches for AFTER something else already told
		// them the re-band did not finish, so "500 rescore incomplete" with
		// the numbers only in journalctl would restart the same guessing game.
		httputil.RespondWithInternalError(c, fmt.Sprintf(
			"rescore incomplete: %d of %d changed candidate rows could not be re-banded (%d written); they still carry the previous ladder's band",
			result.WriteErrors, result.Changed, result.Written))
		return
	}

	httputil.RespondWithOK(c, result)
}

// ExportDedupCandidates handles GET /api/v1/dedup/candidates/export.
//
// Query params:
//
//	format = "csv" (default) or "json"
//	every filter of the list endpoint (entity_type, status, layer,
//	min_similarity, band, entity_id, source, q), parsed by the same
//	candidateFilterFromQuery, so the export is the rows the list shows
//
// Unlike the list endpoint, export doesn't paginate — it walks every
// matching row up to an internal hard cap (100K) to prevent runaway
// downloads. Each row is enriched with the book titles and author names
// of both sides so the CSV is readable in a spreadsheet without needing
// to cross-reference IDs.
//
// Columns (CSV): candidate_id, status, layer, similarity,
// entity_a_id, entity_a_title, entity_a_author,
// entity_b_id, entity_b_title, entity_b_author,
// llm_verdict, llm_reason, created_at, updated_at.
func (h *Handler) ExportDedupCandidates(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}

	format := c.DefaultQuery("format", "csv")
	if format != "csv" && format != "json" {
		httputil.RespondWithBadRequest(c, "format must be csv or json")
		return
	}

	filter, ok := h.candidateFilterFromQuery(c)
	if !ok {
		return
	}
	bothUnmatched := c.Query("both_unmatched") == "true"
	// both_unmatched is decided on the Book, after the store scan, so that view
	// scans everything and is capped below; every other view lets the store cap.
	if bothUnmatched {
		filter.Limit = bothUnmatchedScanLimit
	} else {
		filter.Limit = exportRowCap
	}

	candidates, total, err := es.ListCandidates(filter)
	if err != nil {
		httputil.InternalError(c, "failed to list candidates for export", err)
		return
	}

	// Drop the rows the list endpoint drops (a book pair whose book is gone) and
	// apply both_unmatched the way it does, so the file has the row count the
	// lane shows. One lookup serves the filters AND the enrichment below: each
	// book is read once, and a read error fails the request in both.
	books := newBookLookup(h.store, len(candidates)*2)
	live := candidates[:0:0]
	dropped := 0
	for _, cand := range candidates {
		dead, derr := isDeadBookRow(cand, books.get)
		if derr != nil {
			httputil.InternalError(c, "failed to read a candidate's book", derr)
			return
		}
		if dead {
			dropped++
			continue
		}
		if bothUnmatched {
			keep, kerr := isBothUnmatchedPair(cand, books.get)
			if kerr != nil {
				httputil.InternalError(c, "failed to read a candidate's book", kerr)
				return
			}
			if !keep {
				continue
			}
		}
		live = append(live, cand)
	}
	candidates = live

	// The file is capped; say so in headers rather than truncating silently.
	// X-Total-Count is the number of rows the filter matches (the store's
	// count, less dead-book pairs), so a reader can compare it to the rows in
	// the file.
	truncated := false
	if bothUnmatched {
		total = len(candidates)
		if len(candidates) > exportRowCap {
			candidates = candidates[:exportRowCap]
			truncated = true
		}
	} else {
		if total >= dropped {
			total -= dropped
		}
		truncated = total > len(candidates)
	}
	c.Header("X-Total-Count", strconv.Itoa(total))
	if truncated {
		c.Header("X-Export-Truncated", "true")
	}

	// Enrich with titles and author names, from the same memoized book reads.
	// Books-only for now — an authors export would need the author table.
	type enriched struct {
		title  string
		author string
	}
	cache := make(map[string]enriched, len(candidates)*2)
	lookup := func(cand database.DedupCandidate, id string) enriched {
		if e, ok := cache[id]; ok {
			return e
		}
		e := enriched{}
		// Every book id of a book pair was read (and cached) by the filters
		// above, so this cannot fail for one; other entity types have no book.
		var book *database.Book
		if cand.EntityType == "book" {
			book, _ = books.get(id)
		}
		if book != nil {
			e.title = book.Title
			if book.AuthorID != nil {
				if a, aerr := h.store.GetAuthorByID(*book.AuthorID); aerr == nil && a != nil {
					e.author = a.Name
				}
			}
		}
		cache[id] = e
		return e
	}

	filename := fmt.Sprintf("dedup-candidates-%s.%s", time.Now().Format("20060102-150405"), format)

	if format == "json" {
		type row struct {
			CandidateID   int64   `json:"candidate_id"`
			Status        string  `json:"status"`
			Layer         string  `json:"layer"`
			Similarity    float64 `json:"similarity"`
			EntityType    string  `json:"entity_type"`
			EntityAID     string  `json:"entity_a_id"`
			EntityATitle  string  `json:"entity_a_title"`
			EntityAAuthor string  `json:"entity_a_author"`
			EntityBID     string  `json:"entity_b_id"`
			EntityBTitle  string  `json:"entity_b_title"`
			EntityBAuthor string  `json:"entity_b_author"`
			LLMVerdict    string  `json:"llm_verdict,omitempty"`
			LLMReason     string  `json:"llm_reason,omitempty"`
			CreatedAt     string  `json:"created_at"`
			UpdatedAt     string  `json:"updated_at"`
		}
		rows := make([]row, 0, len(candidates))
		for _, cand := range candidates {
			a := lookup(cand, cand.EntityAID)
			b := lookup(cand, cand.EntityBID)
			sim := 0.0
			if cand.Similarity != nil {
				sim = *cand.Similarity
			}
			rows = append(rows, row{
				CandidateID:   cand.ID,
				Status:        cand.Status,
				Layer:         cand.Layer,
				Similarity:    sim,
				EntityType:    cand.EntityType,
				EntityAID:     cand.EntityAID,
				EntityATitle:  a.title,
				EntityAAuthor: a.author,
				EntityBID:     cand.EntityBID,
				EntityBTitle:  b.title,
				EntityBAuthor: b.author,
				LLMVerdict:    cand.LLMVerdict,
				LLMReason:     cand.LLMReason,
				CreatedAt:     cand.CreatedAt.Format(time.RFC3339),
				UpdatedAt:     cand.UpdatedAt.Format(time.RFC3339),
			})
		}
		c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
		c.Header("Content-Type", "application/json")
		enc := json.NewEncoder(c.Writer)
		enc.SetIndent("", "  ")
		if err := enc.Encode(gin.H{"count": len(rows), "candidates": rows}); err != nil {
			slog.Info("dedup export json encode", "err", err)
		}
		return
	}

	// CSV path.
	c.Header("Content-Disposition", fmt.Sprintf(`attachment; filename="%s"`, filename))
	c.Header("Content-Type", "text/csv")
	w := csv.NewWriter(c.Writer)
	defer w.Flush()
	_ = w.Write([]string{
		"candidate_id", "status", "layer", "similarity",
		"entity_type",
		"entity_a_id", "entity_a_title", "entity_a_author",
		"entity_b_id", "entity_b_title", "entity_b_author",
		"llm_verdict", "llm_reason",
		"created_at", "updated_at",
	})
	for _, cand := range candidates {
		a := lookup(cand, cand.EntityAID)
		b := lookup(cand, cand.EntityBID)
		simStr := ""
		if cand.Similarity != nil {
			simStr = strconv.FormatFloat(*cand.Similarity, 'f', 4, 64)
		}
		_ = w.Write([]string{
			strconv.FormatInt(cand.ID, 10),
			cand.Status,
			cand.Layer,
			simStr,
			cand.EntityType,
			cand.EntityAID,
			a.title,
			a.author,
			cand.EntityBID,
			b.title,
			b.author,
			cand.LLMVerdict,
			cand.LLMReason,
			cand.CreatedAt.Format(time.RFC3339),
			cand.UpdatedAt.Format(time.RFC3339),
		})
	}
	slog.Info("dedup export wrote candidate rows as", "candidates_count", len(candidates), "format", logger.SanitizeLogValue(format))
}

// series-aware dedup helpers below. These exist to support "merge
// every cluster in this series" — a common workflow after rescanning
// a whole collection where every book in a series produces its own
// cluster and the user wants to commit all of them with one action
// instead of N clicks.

// dedupSeriesSummary is one entry in the response of
// ListDedupCandidateSeries — one row per series that has pending
// candidates, with counts so the user can pick a series to merge
// without having to drill into each one.
type dedupSeriesSummary struct {
	SeriesID       int    `json:"series_id"`
	SeriesName     string `json:"series_name"`
	ClusterCount   int    `json:"cluster_count"`
	BookCount      int    `json:"book_count"`
	CandidateCount int    `json:"candidate_count"`
}

// ListDedupCandidateSeries handles
// GET /api/v1/dedup/candidates/series-summary.
//
// Walks every pending book candidate, looks up both sides' series_id,
// and returns one row per series where BOTH sides of at least one
// candidate pair belong to that series. Clusters are computed via
// union-find per-series so the count reflects what "merge every
// cluster in this series" would actually touch.
//
// Candidates whose two sides belong to different series are excluded
// from every summary — they're cross-series and don't fit the
// "series-aware bulk merge" workflow.
func (h *Handler) ListDedupCandidateSeries(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}

	cands, _, err := es.ListCandidates(database.CandidateFilter{
		EntityType: "book",
		Status:     "pending",
		Limit:      100000,
	})
	if err != nil {
		httputil.InternalError(c, "failed to list pending candidates", err)
		return
	}

	// Memoize book → series_id lookups across candidates.
	store := h.store
	bookSeries := make(map[string]int, len(cands)*2)
	lookup := func(id string) int {
		if v, ok := bookSeries[id]; ok {
			return v
		}
		book, err := store.GetBookByID(id)
		if err != nil || book == nil || book.SeriesID == nil {
			bookSeries[id] = 0
			return 0
		}
		bookSeries[id] = *book.SeriesID
		return *book.SeriesID
	}

	// Group candidate pairs by series. candsBySeries[seriesID] holds
	// every (a_id, b_id) that's entirely within that series.
	type pair struct{ a, b string }
	candsBySeries := make(map[int][]pair)
	for _, cand := range cands {
		sa := lookup(cand.EntityAID)
		sb := lookup(cand.EntityBID)
		if sa == 0 || sb == 0 || sa != sb {
			continue
		}
		candsBySeries[sa] = append(candsBySeries[sa], pair{cand.EntityAID, cand.EntityBID})
	}

	// For each series, cluster via union-find to compute how many
	// merge operations would actually run.
	summary := make([]dedupSeriesSummary, 0, len(candsBySeries))
	for seriesID, pairs := range candsBySeries {
		parent := make(map[string]string)
		var find func(string) string = func(x string) string {
			for parent[x] != x {
				parent[x] = parent[parent[x]]
				x = parent[x]
			}
			return x
		}
		union := func(a, b string) {
			for _, id := range []string{a, b} {
				if _, ok := parent[id]; !ok {
					parent[id] = id
				}
			}
			ra, rb := find(a), find(b)
			if ra != rb {
				parent[ra] = rb
			}
		}
		for _, p := range pairs {
			union(p.a, p.b)
		}
		roots := make(map[string]struct{})
		books := make(map[string]struct{})
		for id := range parent {
			roots[find(id)] = struct{}{}
			books[id] = struct{}{}
		}

		name := ""
		if series, err := store.GetSeriesByID(seriesID); err == nil && series != nil {
			name = series.Name
		}
		summary = append(summary, dedupSeriesSummary{
			SeriesID:       seriesID,
			SeriesName:     name,
			ClusterCount:   len(roots),
			BookCount:      len(books),
			CandidateCount: len(pairs),
		})
	}

	// Stable sort: highest cluster count first, then series name.
	sort.Slice(summary, func(i, j int) bool {
		if summary[i].ClusterCount != summary[j].ClusterCount {
			return summary[i].ClusterCount > summary[j].ClusterCount
		}
		return summary[i].SeriesName < summary[j].SeriesName
	})

	httputil.RespondWithOK(c, gin.H{"series": summary})
}

// LinkDedupCandidateSeries handles
// POST /api/v1/dedup/candidates/link-series.
//
// Body: {"series_id": N}
//
// Finds every pending book candidate whose both sides belong to the
// given series, builds clusters via union-find, and links each
// cluster into a version group with MergeService.MergeBooks (no files
// move). Returns a summary of how many clusters were touched and how
// many books were linked in total.
//
// Cross-series candidates (one side in this series, the other
// somewhere else) are deliberately untouched — the series filter is
// a scope, not a selector. If the user wants those pairs linked, they
// can use the regular "Merge Filtered" action (DedupEmbeddingTab.tsx's UI
// label is unchanged by this rename — only the route/handler/client-function
// names moved).
//
// Renamed from MergeDedupCandidateSeries (naming-audit class "merge vs link
// verbs", docs/audits/2026-09-25-interface-naming-consistency.md class 2).
// The old path/name is registered as a deprecated alias in wireDedupRoutes.
func (h *Handler) LinkDedupCandidateSeries(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}
	if h.mergeService == nil {
		httputil.RespondWithServiceUnavailable(c, "merge service not available")
		return
	}
	// Refuse rather than merge irreversibly, exactly as the single-candidate
	// endpoint does: without the engine there is no undo journal, and this
	// endpoint merges whole clusters at a time.
	if h.dedupEngine == nil {
		httputil.RespondWithServiceUnavailable(c,
			"dedup engine not available; refusing to merge because the undo journal cannot be written")
		return
	}

	var body struct {
		SeriesID int `json:"series_id"`
	}
	if err := c.ShouldBindJSON(&body); err != nil || body.SeriesID <= 0 {
		httputil.RespondWithBadRequest(c, "series_id must be a positive integer")
		return
	}

	cands, _, err := es.ListCandidates(database.CandidateFilter{
		EntityType: "book",
		Status:     "pending",
		Limit:      100000,
	})
	if err != nil {
		httputil.InternalError(c, "failed to list pending candidates", err)
		return
	}

	// Filter to same-series candidates only.
	store := h.store
	bookSeries := make(map[string]int, len(cands)*2)
	lookup := func(id string) int {
		if v, ok := bookSeries[id]; ok {
			return v
		}
		book, err := store.GetBookByID(id)
		if err != nil || book == nil || book.SeriesID == nil {
			bookSeries[id] = 0
			return 0
		}
		bookSeries[id] = *book.SeriesID
		return *book.SeriesID
	}
	// Same-path pairs and manual (human-pinned) candidates are
	// review-queue-only by owner decision, and this endpoint links whole
	// clusters with no per-pair human look. A guarded pair is kept out of the
	// union-find, and a cluster that would still join one through other links
	// (A–C plus B–C) is refused below. See linkGuard.
	guard, gerr := newLinkGuard(es, store)
	if gerr != nil {
		httputil.InternalError(c, "failed to load the review-queue-only guard for series link", gerr)
		return
	}
	var inScope []database.DedupCandidate
	var failures []string
	for _, cand := range cands {
		if lookup(cand.EntityAID) == body.SeriesID && lookup(cand.EntityBID) == body.SeriesID {
			if why, refused := guard.pairRefusal(cand); refused {
				failures = append(failures, fmt.Sprintf("candidate %d: %s", cand.ID, why))
				continue
			}
			inScope = append(inScope, cand)
		}
	}

	// Union-find cluster build.
	parent := make(map[string]string)
	var find func(string) string = func(x string) string {
		for parent[x] != x {
			parent[x] = parent[parent[x]]
			x = parent[x]
		}
		return x
	}
	union := func(a, b string) {
		for _, id := range []string{a, b} {
			if _, ok := parent[id]; !ok {
				parent[id] = id
			}
		}
		ra, rb := find(a), find(b)
		if ra != rb {
			parent[ra] = rb
		}
	}
	for _, cand := range inScope {
		union(cand.EntityAID, cand.EntityBID)
	}
	clusters := make(map[string][]string)
	for id := range parent {
		root := find(id)
		clusters[root] = append(clusters[root], id)
	}

	// Merge each cluster. Candidate rows contained in each cluster get
	// marked as merged inside the same loop (same membership check as
	// mergeDedupCluster) so the Merged tab reflects the action.
	mergedClusters := 0
	mergedBooks := 0
	candidatesUpdated := 0
	// Each merge's survivor, flag and user-state holder, and whether
	// Audiobookshelf lists it, as the single link endpoints report them.
	merges := []merge.FlagOutcome{}
	for _, bookIDs := range clusters {
		if len(bookIDs) < 2 {
			continue
		}
		if why, refused := guard.setRefusal(bookIDs); refused {
			failures = append(failures, fmt.Sprintf("cluster of %d: %s", len(bookIDs), why))
			continue
		}
		// Journaled (DA-02): a union-find cluster has no single candidate row
		// behind it, hence the zero candidate id — MergeBooksJournaled records
		// one undo entry per loser. The tag is journal provenance only; this
		// endpoint applies no survivor tag.
		res, _, err := h.dedupEngine.MergeBooksJournaled(0, bookIDs, "", "dedup:merge-source:bulk-series-cluster")
		if err != nil {
			failures = append(failures, fmt.Sprintf("cluster of %d: %v", len(bookIDs), err))
			continue
		}
		merges = append(merges, res.FlagOutcome())
		mergedClusters++
		mergedBooks += len(bookIDs)

		inCluster := make(map[string]struct{}, len(bookIDs))
		for _, id := range bookIDs {
			inCluster[id] = struct{}{}
		}
		for _, cand := range inScope {
			_, aIn := inCluster[cand.EntityAID]
			_, bIn := inCluster[cand.EntityBID]
			if !aIn || !bIn {
				continue
			}
			if err := es.UpdateCandidateStatus(cand.ID, "merged"); err != nil {
				slog.Info("dedup series merge status update", "cand", cand.ID, "err", err)
				continue
			}
			candidatesUpdated++
		}
	}

	slog.Info("dedup series merge series clusters_merged books_merged candidates_updated failures", "body", logger.SanitizeLogValue(fmt.Sprint(body.SeriesID)), "mergedClusters", mergedClusters, "mergedBooks", mergedBooks, "candidatesUpdated", candidatesUpdated, "failures_count", len(failures))

	httputil.RespondWithOK(c, gin.H{
		"series_id":          body.SeriesID,
		"clusters_merged":    mergedClusters,
		"books_merged":       mergedBooks,
		"candidates_updated": candidatesUpdated,
		"failures":           failures,
		"merges":             merges,
	})
}

// GetDedupStats handles GET /api/v1/dedup/stats.
func (h *Handler) GetDedupStats(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}

	stats, err := es.GetCandidateStats()
	if err != nil {
		httputil.InternalError(c, "failed to get dedup stats", err)
		return
	}

	httputil.RespondWithOK(c, gin.H{"stats": stats})
}

// BulkLinkDedupCandidates handles POST /api/v1/dedup/candidates/bulk-link.
//
// Accepts the same filter params as listDedupCandidates in the JSON body
// (entity_type, status, layer, min_similarity, max_similarity, band,
// entity_id) and links every matching candidate's books into a version
// group by calling MergeService.MergeBooks. Returns a summary with counts
// of attempted, linked (reported as "merged" in the response body — field
// names are unchanged in this pass), and failed candidates.
//
// Filter parity with the list endpoint is a SAFETY property, not a
// convenience. The UI's bulk control is labelled "Merge Filtered" (the
// button copy is unchanged by this rename — only the route/handler/
// client-function names moved), so any filter the reviewer can apply to the
// list and cannot send here silently widens a destructive action to a
// larger set than the one on screen. band was exactly that gap: the band
// bar is the dedup UI's primary filter, so narrowing to REVIEW and pressing
// the button linked every pending book candidate in the library. Anything
// added to listDedupCandidates' filters belongs here too, or the caller
// must be refused.
//
// The endpoint is intended for the "Merge Filtered" bulk action in the
// Embedding Dedup UI. It only operates on book candidates; author
// candidates are skipped (and counted as failed with a reason) since
// they're merged through a different service.
//
// Safety: caller should confirm with the user before invoking, because
// this is destructive and irreversible.
//
// Renamed from BulkMergeDedupCandidates (naming-audit class "merge vs link
// verbs", docs/audits/2026-09-25-interface-naming-consistency.md class 2):
// this links the winning side's version group, it does not move files. The
// old path/name is registered as a deprecated alias in wireDedupRoutes.
func (h *Handler) BulkLinkDedupCandidates(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}
	if h.mergeService == nil {
		httputil.RespondWithServiceUnavailable(c, "merge service not available")
		return
	}
	// Refuse rather than merge irreversibly. This endpoint can merge every
	// pending candidate in the library in one call; without the engine there is
	// no undo journal to write.
	if h.dedupEngine == nil {
		httputil.RespondWithServiceUnavailable(c,
			"dedup engine not available; refusing to merge because the undo journal cannot be written")
		return
	}

	req, ok := h.bindBulkCandidateFilter(c, "link")
	if !ok {
		return
	}

	candidates, err := h.liveBulkCandidates(req.filter)
	if err != nil {
		httputil.InternalError(c, "failed to list candidates for bulk merge", err)
		return
	}
	total := len(candidates)
	if refuseIfFilterMoved(c, req, total) {
		return
	}
	// Fail-safe cap (internal/applycap). An absent body resolves to EVERY
	// pending book candidate (Limit 100000 above) and MergeBooks each — the
	// exact "filter matched everything" shape the cap exists for, and the
	// hardest write in the system to undo. Gate on what the filter actually
	// resolved, after the list and before the first merge.
	if ex := applycap.Refuse("dedup/bulk-merge", len(candidates), h.bulkApplyCap()); ex != nil {
		httputil.RespondWithApplyCapExceeded(c, ex)
		return
	}

	type failure struct {
		CandidateID int64  `json:"candidate_id"`
		Reason      string `json:"reason"`
	}
	var failures []failure
	merged := 0

	// Same-path pairs and manual (human-pinned) candidates are
	// review-queue-only by owner decision. This endpoint links a whole
	// filtered set with no per-pair human look (an empty body links every
	// pending book candidate), so it refuses them, directly and through a
	// chain of other links (see linkGuard), and reports each refusal as a
	// failure rather than dropping it silently.
	guard, gerr := newLinkGuard(es, h.store)
	if gerr != nil {
		httputil.InternalError(c, "failed to load the review-queue-only guard for bulk link", gerr)
		return
	}
	linked := newLinkComponents()
	// Each merge's survivor, flag and user-state holder, and whether
	// Audiobookshelf lists it, as the single link endpoint reports them.
	type bulkMerge struct {
		CandidateID int64 `json:"candidate_id"`
		merge.FlagOutcome
	}
	merges := []bulkMerge{}

	for _, cand := range candidates {
		if why, refused := guard.pairRefusal(cand); refused {
			failures = append(failures, failure{CandidateID: cand.ID, Reason: why})
			continue
		}
		if why, refused := guard.setRefusal(linked.joined(cand.EntityAID, cand.EntityBID)); refused {
			failures = append(failures, failure{CandidateID: cand.ID, Reason: why})
			continue
		}
		// The list above is a snapshot; a human may have pinned or decided
		// this pair since. Re-read it right before the merge.
		if why, refused := guard.recheck(cand); refused {
			failures = append(failures, failure{CandidateID: cand.ID, Reason: why})
			continue
		}
		// Snapshot features before the merge absorbs one side (best-effort).
		labelExample := h.snapshotCandidateExample(&cand)
		// Journaled (DA-02). This lane merges one candidate PAIR at a time, so
		// it uses the pairwise wrapper and the undo entry carries the candidate
		// id. The tag is journal provenance only; this endpoint applies no
		// survivor tag.
		// keep_side picks the survivor by side (the Acoustic tab's Keep A /
		// Keep B over a cross-page selection); empty lets the merge elect it.
		mergeRes, _, mergeErr := h.dedupEngine.MergeJournaled(cand.ID, cand.EntityAID, cand.EntityBID, keepIDFor(cand, req.keepSide), "dedup:merge-source:bulk-filter")
		if mergeErr != nil {
			failures = append(failures, failure{CandidateID: cand.ID, Reason: mergeErr.Error()})
			slog.Info("dedup bulk merge candidate failed", "cand", cand.ID, "mergeErr", mergeErr)
			continue
		}
		merges = append(merges, bulkMerge{CandidateID: cand.ID, FlagOutcome: mergeRes.FlagOutcome()})
		linked.union(cand.EntityAID, cand.EntityBID)
		if err := es.UpdateCandidateStatus(cand.ID, "merged"); err != nil {
			// The books were merged on the server side, but we couldn't
			// update the candidate row — log it and count as merged
			// since the destructive action already happened.
			slog.Info("dedup bulk merge candidate merged but status update failed", "cand", cand.ID, "err", err)
		}
		merged++
		// Capture the user's bulk merge as a gold true_dup label (best-effort).
		h.recordHumanLabel(labelExample, labelTrueDup, labelReasonUserMerge)
	}

	slog.Info("dedup bulk merge complete merged, failed out of matched", "merged", merged, "failures_count", len(failures), "total", total)

	httputil.RespondWithOK(c, gin.H{
		"attempted": total,
		"merged":    merged,
		"failed":    len(failures),
		"failures":  failures,
		"merges":    merges,
	})
}

// bindBulkCandidateFilter reads the body shared by the filter-scoped bulk
// endpoints (bulk-link and bulk-reject) and resolves it into the
// CandidateFilter that BOTH must apply. It exists so the two cannot drift:
// any filter one accepted and the other dropped would widen that action to
// a larger set than the reviewer selected with "Select all N matching".
// verb ("merge", "reject") only shapes the error messages. On false the
// response has already been written.
func (h *Handler) bindBulkCandidateFilter(c *gin.Context, verb string) (bulkCandidateRequest, bool) {
	// Every field here NARROWS what gets merged. Dropping the bind error meant a
	// malformed body zeroed all of them, the defaults below filled in
	// status=pending / entity_type=book, and the filter went out with
	// Limit: 100000 — so a request to merge one narrow layer became "bulk-merge
	// every pending book candidate in the library". Merges are the hardest
	// operation in this system to undo.
	//
	// An absent body still means "all pending book candidates", which is this
	// endpoint's documented bulk behaviour and is unchanged. A body we cannot
	// read is now refused rather than silently widened to that maximum.
	var body struct {
		EntityType    string   `json:"entity_type"`
		Status        string   `json:"status"`
		Layer         string   `json:"layer"`
		MinSimilarity *float64 `json:"min_similarity"`
		MaxSimilarity *float64 `json:"max_similarity"`
		Band          string   `json:"band"`
		EntityID      string   `json:"entity_id"`
		// Q is the list endpoint's free-text search. It MUST be accepted here:
		// the reviewer searches, sees a narrow list, and presses "merge
		// everything matching this filter". Without this field the search is
		// dropped on the floor and the merge covers every pending candidate in
		// the library instead of the handful on screen -- the same failure band
		// caused, and merges are the hardest operation here to undo.
		Q string `json:"q"`
		// Source is the list endpoint's source filter (source=manual). It was
		// added to the list without being added here, so a posted
		// {"source":"manual"} was dropped by the JSON binding and the link
		// covered every pending book candidate instead. With the manual guard
		// below a source=manual link now links nothing; the filter is still
		// honoured so the set it resolves is the set the list showed.
		Source string `json:"source"`
		// BothUnmatched is the list's both_unmatched view. It is a property of
		// the two BOOKS behind a candidate, not of the candidate row, so this
		// endpoint cannot express it. The UI refuses the bulk action while it
		// is on (useDupesLane's MERGE_ALL_BLOCKED_REASON); the server refuses
		// too, rather than silently linking the wider set.
		BothUnmatched bool `json:"both_unmatched"`
		// ExpectedTotal is how many candidates the reviewer was shown as
		// matching when they confirmed ("Select all N matching"). When set, a
		// filter that now resolves to a different count is refused with 409
		// FILTER_CHANGED before anything is written, so the action never
		// covers rows the reviewer did not confirm.
		ExpectedTotal *int `json:"expected_total"`
		// KeepSide ("a" or "b") picks every pair's survivor by side. Only
		// bulk-link accepts it; empty lets the merge elect the primary.
		KeepSide string `json:"keep_side"`
	}
	if err := c.ShouldBindJSON(&body); err != nil && !errors.Is(err, io.EOF) {
		httputil.RespondWithBadRequest(c, "invalid request body: "+err.Error())
		return bulkCandidateRequest{}, false
	}
	if body.BothUnmatched {
		httputil.RespondWithBadRequest(c, "bulk "+verb+" cannot apply the both_unmatched filter; "+verb+" those pairs individually")
		return bulkCandidateRequest{}, false
	}
	switch {
	case body.KeepSide != "" && verb != "link":
		httputil.RespondWithBadRequest(c, "keep_side applies to bulk link only")
		return bulkCandidateRequest{}, false
	case body.KeepSide != "" && body.KeepSide != "a" && body.KeepSide != "b":
		httputil.RespondWithBadRequest(c, `keep_side must be "a" or "b"`)
		return bulkCandidateRequest{}, false
	}
	if body.ExpectedTotal != nil && *body.ExpectedTotal < 0 {
		httputil.RespondWithBadRequest(c, "expected_total must not be negative")
		return bulkCandidateRequest{}, false
	}

	// Pending only. A candidate that is merged or dismissed already carries a
	// human (or automated) verdict, and a bulk action over a filter must not
	// overturn it: status=dismissed + "merge everything matching" used to link
	// every pair someone had marked not-a-duplicate. An absent status means
	// pending, as it always has.
	if body.Status == "" {
		body.Status = "pending"
	}
	if body.Status != "pending" {
		httputil.RespondWithBadRequest(c, "bulk "+verb+" only applies to status=pending candidates")
		return bulkCandidateRequest{}, false
	}
	// Only book candidates are mergeable through this endpoint.
	if body.EntityType == "" {
		body.EntityType = "book"
	}
	if body.EntityType != "book" {
		httputil.RespondWithBadRequest(c, "bulk "+verb+" only supports entity_type=book")
		return bulkCandidateRequest{}, false
	}

	filter := database.CandidateFilter{
		EntityType:    body.EntityType,
		Status:        body.Status,
		Layer:         body.Layer,
		MinSimilarity: body.MinSimilarity,
		MaxSimilarity: body.MaxSimilarity,
		Band:          body.Band,
		EntityID:      body.EntityID,
		Source:        body.Source,
		Limit:         100000,
	}

	// Same two-part resolution the list endpoint does, and it must stay
	// identical: a bulk merge that resolved the needle differently would merge
	// a set the reviewer never saw. Sharing resolveBookIDsMatching is what
	// keeps the two in step.
	if v := strings.TrimSpace(body.Q); v != "" {
		filter.Search = v
		ids, rerr := resolveBookIDsMatching(h.store, v)
		if rerr != nil {
			// Refuse. Proceeding with a row-only match would merge a WIDER set
			// than the search showed, and this action cannot be undone.
			httputil.InternalError(c, "failed to resolve bulk-"+verb+" search", rerr)
			return bulkCandidateRequest{}, false
		}
		filter.SearchEntityIDs = ids
	}

	return bulkCandidateRequest{filter: filter, expectedTotal: body.ExpectedTotal, keepSide: body.KeepSide}, true
}

// bulkCandidateRequest is a bound filter-scoped bulk request.
type bulkCandidateRequest struct {
	filter        database.CandidateFilter
	expectedTotal *int
	keepSide      string
}

// bookLookup memoises GetBookByID for one request. A book that does not
// exist (GetBookByID's (nil, nil)) is cached as nil so a known-dead id is
// never re-queried. A read error is NOT a missing book -- PebbleStore returns
// one on an unmarshal or signature-hydration failure of a book that does
// exist -- so it is returned (uncached) instead of being read as "dead".
type bookLookup struct {
	store DedupStore
	cache map[string]*database.Book
}

func newBookLookup(store DedupStore, sizeHint int) *bookLookup {
	return &bookLookup{store: store, cache: make(map[string]*database.Book, sizeHint)}
}

func (l *bookLookup) get(id string) (*database.Book, error) {
	if id == "" {
		return nil, nil
	}
	if b, ok := l.cache[id]; ok {
		return b, nil
	}
	b, err := l.store.GetBookByID(id)
	if err != nil {
		return nil, fmt.Errorf("read book %q: %w", id, err)
	}
	l.cache[id] = b
	return b, nil
}

// isDeadBookRow reports whether a book candidate names a book that no longer
// exists. ONE rule for the list endpoint's dead-row filter and for every
// filter-scoped bulk count (liveBulkCandidates): when they differed, the
// count a reviewer confirmed could never equal the count the server
// re-evaluated, and expected_total turned into a permanent 409.
//
// A lookup error is returned, never read as "dead": a book that exists but
// could not be read would otherwise vanish from the list and from a bulk
// action's count and set without anyone being told.
func isDeadBookRow(cand database.DedupCandidate, lookup func(string) (*database.Book, error)) (bool, error) {
	if cand.EntityType != "book" {
		return false, nil
	}
	a, err := lookup(cand.EntityAID)
	if err != nil {
		return false, err
	}
	if a == nil {
		return true, nil
	}
	b, err := lookup(cand.EntityBID)
	if err != nil {
		return false, err
	}
	return b == nil, nil
}

// isMetadataMatched reports whether a book has authoritative metadata, so it
// does NOT need manual matching. A book counts as matched when EITHER a human
// confirmed the match (MetadataReviewStatus == "matched") OR it carries an
// external identifier (ASIN / ISBN13 / ISBN10) — having one means it was
// matched to a provider record. This is the single intended extension point;
// add further "matched" indicators here.
func isMetadataMatched(b *database.Book) bool {
	if b == nil {
		return false
	}
	if b.MetadataReviewStatus != nil && *b.MetadataReviewStatus == "matched" {
		return true
	}
	nonEmpty := func(s *string) bool { return s != nil && *s != "" }
	return nonEmpty(b.ASIN) || nonEmpty(b.ISBN13) || nonEmpty(b.ISBN10)
}

// isBothUnmatchedPair is the both_unmatched view's predicate: a BOOK pair where
// NEITHER side has matched metadata. Non-book entities carry no book metadata
// and are excluded. The match signal lives on the Book, not the candidate, so
// the store cannot pre-filter it; the list and export handlers both apply this
// after the store scan so the file holds the rows the lane shows. A lookup
// error is returned, never read as "unmatched".
func isBothUnmatchedPair(cand database.DedupCandidate, lookup func(string) (*database.Book, error)) (bool, error) {
	if cand.EntityType != "book" {
		return false, nil
	}
	a, err := lookup(cand.EntityAID)
	if err != nil {
		return false, err
	}
	b, err := lookup(cand.EntityBID)
	if err != nil {
		return false, err
	}
	return !isMetadataMatched(a) && !isMetadataMatched(b), nil
}

// liveBulkCandidates is the set a filter-scoped bulk action acts on and the
// number bulk-count reports: every candidate the bound filter matches, minus
// dead-book rows (isDeadBookRow). bulk-count, bulk-link and bulk-reject all
// go through it, so expected_total compares like with like. A book that
// cannot be read fails the call: the caller refuses the request.
func (h *Handler) liveBulkCandidates(f database.CandidateFilter) ([]database.DedupCandidate, error) {
	cands, _, err := h.embeddingStore.ListCandidates(f)
	if err != nil {
		return nil, err
	}
	lookup := newBookLookup(h.store, len(cands)*2)
	live := cands[:0]
	for _, cand := range cands {
		dead, derr := isDeadBookRow(cand, lookup.get)
		if derr != nil {
			// Refuse the whole request: skipping the row would shrink the set
			// a bulk action acts on (and the count it confirms) silently.
			return nil, derr
		}
		if !dead {
			live = append(live, cand)
		}
	}
	return live, nil
}

// BulkCountDedupCandidates handles POST /api/v1/dedup/candidates/bulk-count.
//
// The count a confirmation dialog shows and then sends back as
// expected_total: same body and binder as bulk-link / bulk-reject, same set
// (liveBulkCandidates). Writes nothing.
func (h *Handler) BulkCountDedupCandidates(c *gin.Context) {
	if h.embeddingStore == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}
	req, ok := h.bindBulkCandidateFilter(c, "count")
	if !ok {
		return
	}
	live, err := h.liveBulkCandidates(req.filter)
	if err != nil {
		httputil.InternalError(c, "failed to count candidates", err)
		return
	}
	httputil.RespondWithOK(c, gin.H{"matched": len(live)})
}

// refuseIfFilterMoved writes 409 FILTER_CHANGED and returns true when the
// request carried expected_total and the filter now resolves to a different
// count. Called after the list and before the first write.
func refuseIfFilterMoved(c *gin.Context, req bulkCandidateRequest, matched int) bool {
	if req.expectedTotal == nil || *req.expectedTotal == matched {
		return false
	}
	httputil.RespondWithErrorFields(c, http.StatusConflict,
		fmt.Sprintf("the filter now matches %d candidates, not the %d confirmed; nothing was changed", matched, *req.expectedTotal),
		"FILTER_CHANGED",
		map[string]any{"expected_total": *req.expectedTotal, "matched": matched})
	return true
}

// keepIDFor returns the survivor a keep_side picks for cand ("" = elect).
func keepIDFor(cand database.DedupCandidate, side string) string {
	switch side {
	case "a":
		return cand.EntityAID
	case "b":
		return cand.EntityBID
	}
	return ""
}

// bulkRejectMaxWorkers bounds BulkRejectDedupCandidates' worker pool. The
// status write itself serialises on the embedding store's lock; what runs in
// parallel is the per-candidate gold-label capture, which re-scores the pair
// (refreshExampleBreakdown) and is the expensive part at a few thousand rows.
// That scorer already runs at runtime.NumCPU() concurrency in production
// (plugins/dedup/breakdown_backfill.go's RunItems), so parallel calls are not new.
const bulkRejectMaxWorkers = 8

// bulkRejectLog routes through internal/logger (the log-injection barrier);
// every value it formats is an int.
var bulkRejectLog = logger.New("dedup.bulk-reject")

// clusterLog is the cluster verbs' logger (link / reject / remove-from-cluster).
var clusterLog = logger.New("dedup.cluster")

// BulkRejectDedupCandidates handles POST /api/v1/dedup/candidates/bulk-reject.
//
// The reject counterpart of BulkLinkDedupCandidates, for the review UI's
// cross-page selection ("Select all N matching", owner request 2026-10-06):
// it rejects every pending book candidate matching the same filter body,
// re-evaluated HERE rather than trusted from the client, and reports what it
// actually did. The filter is bound by bindBulkCandidateFilter, the same code
// bulk-link uses, so the two endpoints resolve one filter to one set.
//
// Only status=pending is accepted (the default): rejecting a merged or
// already-rejected row is not a review decision. Each write goes through
// ReclassifyCandidate(id, "pending", "dismissed"), which re-reads the row
// under the store's lock, so a pair a human decided or pinned (a manual
// candidate is review-queue-only, as on bulk-link) after the list was taken
// is reported as a failure and left alone instead of being overwritten.
//
// Capped by internal/applycap like bulk-link: a filter that resolved more than
// bulk_apply_max_items rows is refused with nothing written.
func (h *Handler) BulkRejectDedupCandidates(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}
	req, ok := h.bindBulkCandidateFilter(c, "reject")
	if !ok {
		return
	}

	candidates, err := h.liveBulkCandidates(req.filter)
	if err != nil {
		httputil.InternalError(c, "failed to list candidates for bulk reject", err)
		return
	}
	total := len(candidates)
	if refuseIfFilterMoved(c, req, total) {
		return
	}
	if ex := applycap.Refuse("dedup/bulk-reject", len(candidates), h.bulkApplyCap()); ex != nil {
		httputil.RespondWithApplyCapExceeded(c, ex)
		return
	}

	type failure struct {
		CandidateID int64  `json:"candidate_id"`
		Reason      string `json:"reason"`
	}
	var (
		mu          sync.Mutex
		failures    []failure
		rejectedIDs []int64
	)
	// Every candidate id is distinct, so the workers write disjoint rows; the
	// mutex guards only the two collections above. A plain WaitGroup plus a
	// semaphore: the workers have no error to return (failures are collected).
	var wg sync.WaitGroup
	sem := make(chan struct{}, min(runtime.NumCPU(), bulkRejectMaxWorkers))
	for _, cand := range candidates {
		wg.Add(1)
		sem <- struct{}{}
		go func() {
			defer func() { <-sem; wg.Done() }()
			if rerr := es.ReclassifyCandidate(cand.ID, "pending", "dismissed"); rerr != nil {
				reason := rerr.Error()
				switch {
				case errors.Is(rerr, database.ErrManualCandidateProtected):
					reason = "manual candidate: review-queue-only, reject it individually"
				case errors.Is(rerr, database.ErrCandidateStatusChanged):
					reason = "status changed since the filter was evaluated: " + rerr.Error()
				}
				mu.Lock()
				failures = append(failures, failure{CandidateID: cand.ID, Reason: reason})
				mu.Unlock()
				return
			}
			// The undo record (the label this replaces, or a "none" marker) is
			// what the revert is keyed off, so a row only counts as dismissed
			// once its record has landed. Written AFTER the guarded status
			// write on purpose: that write is what serialises two overlapping
			// bulk requests, so only the winner ever writes a record. On a
			// failed save the capture is skipped (the earlier label stays) and
			// the dismiss is rolled back, so nothing is left un-undoable.
			if perr := es.SaveLabelBeforeBulk(cand.ID); perr != nil {
				reason := "undo record not saved, dismiss rolled back: " + perr.Error()
				if berr := es.ReclassifyCandidate(cand.ID, "dismissed", "pending"); berr != nil {
					reason = "dismissed but NOT undoable (undo record not saved: " + perr.Error() +
						"; rollback failed: " + berr.Error() + ")"
				}
				mu.Lock()
				failures = append(failures, failure{CandidateID: cand.ID, Reason: reason})
				mu.Unlock()
				return
			}
			mu.Lock()
			rejectedIDs = append(rejectedIDs, cand.ID)
			mu.Unlock()
			// Capture the bulk reject as a gold not_dup label (best-effort),
			// under its own reason. The revert does not depend on it.
			h.captureHumanLabelByID(cand.ID, labelNotDup, labelReasonUserBulkDismiss)
		}()
	}
	wg.Wait()
	rejected := len(rejectedIDs)
	slices.Sort(rejectedIDs)
	if rejected > 0 {
		h.markDuplicatesFlaggedDirty("bulk_reject_candidates")
	}
	sort.Slice(failures, func(i, j int) bool { return failures[i].CandidateID < failures[j].CandidateID })

	bulkRejectLog.Info("dedup bulk reject complete: rejected=%d failed=%d matched=%d", rejected, len(failures), total)
	httputil.RespondWithOK(c, gin.H{
		"attempted": len(candidates),
		"rejected":  rejected,
		"failed":    len(failures),
		"failures":  failures,
		// The ids actually dismissed, so a mistaken bulk dismiss can be undone
		// with POST /dedup/candidates/bulk-reject/revert.
		"rejected_ids": rejectedIDs,
	})
}

// RevertBulkRejectDedupCandidates handles
// POST /api/v1/dedup/candidates/bulk-reject/revert.
//
// Body: {"candidate_ids": [..]} -- the rejected_ids a bulk-reject returned.
//
// Acts only on rows carrying the bulk dismiss's undo record
// (database.GetBulkDismissPrior), written for every row it dismissed whether
// or not the best-effort not_dup capture landed. Each goes back to pending
// through ReclassifyCandidate(dismissed -> pending), so a row someone changed
// since (re-decided, pinned, deleted) is reported and left alone, and then
// gets its earlier label back (or none). A row whose label was re-decided
// since is left alone too.
//
// A row whose status write succeeded but whose label restore failed is
// reported as failed with its record kept; sending it again finishes the
// restore (the status is already pending, so the status step is skipped).
func (h *Handler) RevertBulkRejectDedupCandidates(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}
	var body struct {
		CandidateIDs []int64 `json:"candidate_ids"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body: "+err.Error())
		return
	}
	if len(body.CandidateIDs) == 0 {
		httputil.RespondWithBadRequest(c, "candidate_ids is required")
		return
	}
	if ex := applycap.Refuse("dedup/bulk-reject-revert", len(body.CandidateIDs), h.bulkApplyCap()); ex != nil {
		httputil.RespondWithApplyCapExceeded(c, ex)
		return
	}
	type failure struct {
		CandidateID int64  `json:"candidate_id"`
		Reason      string `json:"reason"`
	}
	var failures []failure
	reverted := []int64{}
	statusChanged := false
	// Sequential: each step is one guarded status write under the store's
	// lock plus a few label reads/writes, and the list is capped above.
	for _, id := range body.CandidateIDs {
		reason, moved := h.revertOneBulkDismiss(id)
		statusChanged = statusChanged || moved
		if reason != "" {
			failures = append(failures, failure{CandidateID: id, Reason: reason})
			continue
		}
		reverted = append(reverted, id)
	}
	if statusChanged {
		h.markDuplicatesFlaggedDirty("bulk_reject_revert")
	}
	bulkRejectLog.Info("dedup bulk reject revert: reverted=%d failed=%d", len(reverted), len(failures))
	httputil.RespondWithOK(c, gin.H{
		"attempted":    len(body.CandidateIDs),
		"reverted":     len(reverted),
		"failed":       len(failures),
		"failures":     failures,
		"reverted_ids": reverted,
	})
}

// revertOneBulkDismiss undoes one bulk dismissal. It returns "" on success or
// the failure reason, and whether the candidate's status was changed (a row
// whose label restore then failed is pending again, so the dirty flag must
// still be raised).
func (h *Handler) revertOneBulkDismiss(id int64) (failReason string, statusChanged bool) {
	es := h.embeddingStore
	// Only a dismissal a bulk dismiss made: it has an undo record. A row
	// dismissed one at a time is someone else's verdict and is left alone.
	rec, err := es.GetBulkDismissPrior(id)
	if errors.Is(err, database.ErrNoBulkDismissRecord) {
		return "not dismissed by a bulk dismiss; left alone", false
	}
	if err != nil {
		return "undo record unreadable: " + err.Error(), false
	}
	cur, err := es.GetLabeledExample(id)
	if err != nil {
		return "label unreadable: " + err.Error(), false
	}
	if !rec.Owns(cur) {
		return "label re-decided since the bulk dismiss; left alone", false
	}
	cand, err := es.GetCandidateByID(id)
	if err != nil {
		return "candidate unreadable: " + err.Error(), false
	}
	// Retry of a revert whose status step already ran (its label restore
	// failed): the row is pending and its record is still there, so only the
	// restore is left to do.
	if cand == nil || cand.Status != "pending" {
		if err := es.ReclassifyCandidate(id, "dismissed", "pending"); err != nil {
			return err.Error(), false
		}
		statusChanged = true
	}
	restore := es.RestoreLabelAfterBulkRevert
	if h.restoreBulkLabel != nil {
		restore = h.restoreBulkLabel
	}
	if _, err := restore(id); err != nil {
		bulkRejectLog.Warn("bulk-reject revert: candidate %d is pending but its label was not restored: %v", id, err)
		return "pending again, but the earlier label was not restored (" + err.Error() +
			"); revert this id again to finish", statusChanged
	}
	return "", statusChanged
}

// LinkDedupCluster handles POST /api/v1/dedup/candidates/link-cluster.
//
// Body: {"book_ids": ["id1", "id2", "id3", ...]}
//
// Links the supplied book IDs into a single version group with one call to
// MergeService.MergeBooks, then marks every dedup_candidate row whose pair
// is fully contained in the set as status=merged. This is the backend for
// the Embedding tab's multi-book cluster card, where 3+ candidate books form
// a connected component in the pairwise candidate graph and should be
// linked together as one logical group rather than one pairwise link at a
// time (which would fight the version-group state mid-way).
//
// Renamed from MergeDedupCluster (naming-audit class "merge vs link verbs",
// docs/audits/2026-09-25-interface-naming-consistency.md class 2). The
// persisted candidate status value "merged" is unchanged. The old
// path/name is registered as a deprecated alias in wireDedupRoutes.
func (h *Handler) LinkDedupCluster(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}
	if h.mergeService == nil {
		httputil.RespondWithServiceUnavailable(c, "merge service not available")
		return
	}
	// Refuse rather than merge irreversibly: a cluster merge folds N books into
	// one in a single call and there is no undo journal without the engine.
	if h.dedupEngine == nil {
		httputil.RespondWithServiceUnavailable(c,
			"dedup engine not available; refusing to merge because the undo journal cannot be written")
		return
	}

	var body struct {
		BookIDs       []string `json:"book_ids"`
		PrimaryBookID string   `json:"primary_book_id,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body")
		return
	}
	if len(body.BookIDs) < 2 {
		httputil.RespondWithBadRequest(c, "book_ids must contain at least 2 entries")
		return
	}
	// If primary_book_id is set, it must be one of the books in the
	// cluster. Empty means "let bookIsBetter auto-pick".
	if body.PrimaryBookID != "" {
		found := slices.Contains(body.BookIDs, body.PrimaryBookID)
		if !found {
			httputil.RespondWithBadRequest(c, "primary_book_id must be one of book_ids")
			return
		}
	}

	// Journaled (DA-02): the caller supplies a raw book-id list, so there is no
	// candidate row behind it (hence the zero candidate id) and
	// MergeBooksJournaled records one undo entry per loser. The tag is journal
	// provenance only; this endpoint applies no survivor tag.
	mergeResult, _, err := h.dedupEngine.MergeBooksJournaled(0, body.BookIDs, body.PrimaryBookID, "dedup:merge-source:cluster")
	if err != nil {
		httputil.InternalError(c, "failed to merge books in cluster", err)
		return
	}

	// Mark every candidate whose pair is fully contained in the cluster
	// as merged. Using a set for O(1) membership so a cluster of N books
	// checks each row's pair in constant time.
	inCluster := make(map[string]struct{}, len(body.BookIDs))
	for _, id := range body.BookIDs {
		inCluster[id] = struct{}{}
	}
	candidates, _, listErr := es.ListCandidates(database.CandidateFilter{
		EntityType: "book",
		Status:     "pending",
		Limit:      100000,
	})
	updated := 0
	// The books are already linked by here, so a failure to mark the pairs
	// is reported, not turned into a 500: the caller must learn that some
	// pairs will still read pending, and which.
	failedIDs := []int64{}
	candidatesErr := ""
	if listErr != nil {
		clusterLog.Warn("dedup cluster merge: listing candidates to mark merged failed: %v", listErr)
		candidatesErr = "could not list the pairs to mark merged"
	} else {
		for _, cand := range candidates {
			_, aIn := inCluster[cand.EntityAID]
			_, bIn := inCluster[cand.EntityBID]
			if !aIn || !bIn {
				continue
			}
			if err := h.writeCandidateStatus(es, cand.ID, "merged"); err != nil {
				clusterLog.Warn("dedup cluster merge: marking pair %d merged failed: %v", cand.ID, err)
				failedIDs = append(failedIDs, cand.ID)
				continue
			}
			updated++
		}
	}
	clusterLog.Info("dedup cluster merge: linked %d books, marked %d candidate row(s) merged", len(body.BookIDs), updated)

	httputil.RespondWithOK(c, gin.H{
		"status":             "merged",
		"merged_books":       len(body.BookIDs),
		"candidates_updated": updated,
		// Pairs the books were linked for but whose status could not be
		// written (they still read pending), and the list-failure message
		// when none could be looked up. Empty / absent on a clean run.
		"failed_candidate_ids": failedIDs,
		"candidates_error":     candidatesErr,
		"result":               mergeResult,
	})
}

// RejectDedupCluster handles POST /api/v1/dedup/candidates/reject-cluster.
//
// Body: {"book_ids": ["id1", "id2", ...]}
//
// Marks every dedup_candidate row whose pair is fully contained in the set
// as status=dismissed. No books are modified — this just removes the pair
// from the pending queue.
//
// Renamed from DismissDedupCluster (naming-audit class "dismiss vs reject
// vs undo", docs/audits/2026-09-25-interface-naming-consistency.md class 3)
// to match the review-queue/metadata-candidate "reject" vocabulary. The
// persisted candidate status value "dismissed" is unchanged. The old
// path/name is registered as a deprecated alias in wireDedupRoutes.
func (h *Handler) RejectDedupCluster(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}

	var body struct {
		BookIDs []string `json:"book_ids"`
		// CandidateIDs, when present, names EXACTLY the pairs to dismiss: the
		// ones the reviewer saw on the card. Without it the endpoint dismisses
		// every pending pair among BookIDs, including ones hidden by the
		// reviewer's filter or sitting on other pages. Each named pair must
		// still be pending and lie within BookIDs, or it is skipped.
		CandidateIDs []int64 `json:"candidate_ids,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body")
		return
	}
	if len(body.BookIDs) < 2 {
		httputil.RespondWithBadRequest(c, "book_ids must contain at least 2 entries")
		return
	}

	inCluster := make(map[string]struct{}, len(body.BookIDs))
	for _, id := range body.BookIDs {
		inCluster[id] = struct{}{}
	}
	if len(body.CandidateIDs) > maxPairCountPageIDs {
		httputil.RespondWithBadRequest(c, "too many candidate_ids in one request")
		return
	}
	if body.CandidateIDs != nil {
		h.rejectNamedClusterPairs(c, es, inCluster, body.CandidateIDs)
		return
	}
	candidates, _, err := es.ListCandidates(database.CandidateFilter{
		EntityType: "book",
		Status:     "pending",
		Limit:      100000,
	})
	if err != nil {
		httputil.InternalError(c, "failed to list candidates for cluster dismiss", err)
		return
	}
	dismissed := 0
	failedIDs := []int64{}
	for _, cand := range candidates {
		_, aIn := inCluster[cand.EntityAID]
		_, bIn := inCluster[cand.EntityBID]
		if !aIn || !bIn {
			continue
		}
		if err := h.writeCandidateStatus(es, cand.ID, "dismissed"); err != nil {
			clusterLog.Warn("dedup cluster dismiss: status update of pair %d failed: %v", cand.ID, err)
			failedIDs = append(failedIDs, cand.ID)
			continue
		}
		dismissed++
		// Capture each dismissed pair as a gold not_dup label (best-effort).
		h.recordHumanLabel(h.snapshotCandidateExample(&cand), labelNotDup, labelReasonUserDismiss)
	}
	clusterLog.Info("dedup cluster dismiss: dismissed %d candidate row(s) across %d books", dismissed, len(body.BookIDs))
	h.markDuplicatesFlaggedDirty("dismiss_cluster")

	httputil.RespondWithOK(c, gin.H{
		"status":               "dismissed",
		"dismissed":            dismissed,
		"failed_candidate_ids": failedIDs,
	})
}

// rejectNamedClusterPairs dismisses exactly the named pairs of a cluster: the
// candidate_ids form of reject-cluster. A pair that is gone, no longer
// pending, is not a book pair, or is not wholly inside the cluster is skipped
// (reported in skipped_candidate_ids), never dismissed: the reviewer confirmed
// THESE pairs and nothing else. A read or status write that fails is reported
// in failed_candidate_ids, not skipped: the pair may well still be pending.
func (h *Handler) rejectNamedClusterPairs(c *gin.Context, es *database.EmbeddingStore, inCluster map[string]struct{}, ids []int64) {
	dismissed := 0
	failedIDs := []int64{}
	skippedIDs := []int64{}
	for _, id := range ids {
		cand, err := h.readCandidate(es, id)
		if err != nil {
			clusterLog.Warn("dedup cluster dismiss: reading pair %d failed: %v", id, err)
			failedIDs = append(failedIDs, id)
			continue
		}
		if cand == nil || cand.Status != "pending" || cand.EntityType != "book" {
			skippedIDs = append(skippedIDs, id)
			continue
		}
		_, aIn := inCluster[cand.EntityAID]
		_, bIn := inCluster[cand.EntityBID]
		if !aIn || !bIn {
			skippedIDs = append(skippedIDs, id)
			continue
		}
		if err := h.writeCandidateStatus(es, id, "dismissed"); err != nil {
			clusterLog.Warn("dedup cluster dismiss: status update of pair %d failed: %v", id, err)
			failedIDs = append(failedIDs, id)
			continue
		}
		dismissed++
		h.recordHumanLabel(h.snapshotCandidateExample(cand), labelNotDup, labelReasonUserDismiss)
	}
	clusterLog.Info("dedup cluster dismiss: dismissed=%d failed=%d skipped=%d of the named pairs", dismissed, len(failedIDs), len(skippedIDs))
	h.markDuplicatesFlaggedDirty("dismiss_cluster")
	httputil.RespondWithOK(c, gin.H{
		"status":                "dismissed",
		"dismissed":             dismissed,
		"failed_candidate_ids":  failedIDs,
		"skipped_candidate_ids": skippedIDs,
	})
}

// RemoveFromDedupCluster handles POST /api/v1/dedup/candidates/remove-from-cluster.
//
//	Body: {
//	  "cluster_book_ids": [...],
//	  "remove_book_id": "X"      // singular, backwards-compat
//	  "remove_book_ids": [...]   // plural, preferred
//	}
//
// Dismisses every pending candidate whose pair is one-side-in-remove-set
// and other-side in (cluster \ remove-set). In other words: "these books
// are NOT duplicates of the remaining books in this cluster". Pairs where
// both sides are in the remove set are ALSO dismissed — removing two
// wrong-books from a cluster means neither should stay paired with
// anything that was in the original cluster.
//
// Pairs involving a removed book with books OUTSIDE the cluster are
// left alone — this is a scoped split, not a global ban.
//
// Accepts both singular and plural forms for backwards compatibility.
// If both are provided, they're merged into a single set.
func (h *Handler) RemoveFromDedupCluster(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}

	var body struct {
		ClusterBookIDs []string `json:"cluster_book_ids"`
		RemoveBookID   string   `json:"remove_book_id,omitempty"`
		RemoveBookIDs  []string `json:"remove_book_ids,omitempty"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body")
		return
	}

	// Normalize into one remove set. Singular and plural both supported
	// so the existing × button (singular) keeps working while the new
	// multi-select UI sends the plural.
	removeSet := make(map[string]struct{})
	if body.RemoveBookID != "" {
		removeSet[body.RemoveBookID] = struct{}{}
	}
	for _, id := range body.RemoveBookIDs {
		if id != "" {
			removeSet[id] = struct{}{}
		}
	}
	if len(removeSet) == 0 {
		httputil.RespondWithBadRequest(c, "remove_book_id or remove_book_ids is required")
		return
	}
	if len(body.ClusterBookIDs) < 2 {
		httputil.RespondWithBadRequest(c, "cluster_book_ids must contain at least 2 entries")
		return
	}

	// Build the set of "remaining books in this cluster" — cluster
	// minus the remove set.
	remaining := make(map[string]struct{}, len(body.ClusterBookIDs))
	for _, id := range body.ClusterBookIDs {
		if _, removed := removeSet[id]; removed {
			continue
		}
		remaining[id] = struct{}{}
	}
	if len(remaining) == 0 {
		httputil.RespondWithBadRequest(c, "cluster must contain at least one book that is not in remove set")
		return
	}

	candidates, _, err := es.ListCandidates(database.CandidateFilter{
		EntityType: "book",
		Status:     "pending",
		Limit:      100000,
	})
	if err != nil {
		httputil.InternalError(c, "failed to list candidates for cluster remove", err)
		return
	}

	dismissed := 0
	failedIDs := []int64{}
	for _, cand := range candidates {
		// A pair is dismissible if at least one side is in the remove
		// set AND the other side is either also in the remove set or in
		// the remaining cluster. Pairs where a removed book touches a
		// book OUTSIDE the cluster are not touched — those are
		// different clusters.
		_, aRemoved := removeSet[cand.EntityAID]
		_, bRemoved := removeSet[cand.EntityBID]
		if !aRemoved && !bRemoved {
			continue
		}
		_, aRemaining := remaining[cand.EntityAID]
		_, bRemaining := remaining[cand.EntityBID]

		touchesCluster := false
		switch {
		case aRemoved && (bRemaining || bRemoved):
			touchesCluster = true
		case bRemoved && (aRemaining || aRemoved):
			touchesCluster = true
		}
		if !touchesCluster {
			continue
		}

		if err := h.writeCandidateStatus(es, cand.ID, "dismissed"); err != nil {
			clusterLog.Warn("dedup remove-from-cluster: status update of pair %d failed: %v", cand.ID, err)
			failedIDs = append(failedIDs, cand.ID)
			continue
		}
		dismissed++
	}
	clusterLog.Info("dedup remove-from-cluster: dismissed %d edge(s), removed %d book(s) from a cluster of %d", dismissed, len(removeSet), len(body.ClusterBookIDs))

	httputil.RespondWithOK(c, gin.H{
		"status":    "removed",
		"dismissed": dismissed,
		"removed":   len(removeSet),
		// Edges that should have been dismissed but whose write failed.
		"failed_candidate_ids": failedIDs,
	})
}

// LinkDedupCandidate handles POST /api/v1/dedup/candidates/:id/link.
//
// Renamed from MergeDedupCandidate (naming-audit class "merge vs link
// verbs", docs/audits/2026-09-25-interface-naming-consistency.md class 2):
// this routes through the journaled MergeService.MergeBooks path, which
// links the two books into a version group and soft-deletes the loser — no
// files move. The persisted candidate status value "merged" is unchanged.
// The old path/name is registered as a deprecated alias in wireDedupRoutes.
func (h *Handler) LinkDedupCandidate(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}

	idStr := c.Param("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid candidate id")
		return
	}

	candidate, err := es.GetCandidateByID(id)
	if err != nil {
		httputil.InternalError(c, "failed to get candidate", err)
		return
	}
	if candidate == nil {
		httputil.RespondWithNotFound(c, "candidate", idStr)
		return
	}

	// Optional JSON body {"keep_id": "<bookID>"} lets the caller pick
	// which side of the candidate pair becomes the merge primary. When
	// absent or empty, fall back to MergeService's auto-select (by
	// format/bitrate/size). When present, it must match one of the two
	// candidate entities — otherwise the caller is confused and we
	// refuse rather than silently auto-picking.
	var body struct {
		KeepID string `json:"keep_id"`
	}
	// Ignore parse errors: an empty/missing body is valid (back-compat).
	_ = c.ShouldBindJSON(&body)
	keepID := body.KeepID
	if keepID != "" && keepID != candidate.EntityAID && keepID != candidate.EntityBID {
		httputil.RespondWithBadRequest(c, "keep_id must match the candidate's entity_a_id or entity_b_id")
		return
	}

	// Snapshot the feature example BEFORE the merge: MergeBooks absorbs/deletes one
	// side, after which the snapshot can no longer load that book. Best-effort.
	labelExample := h.snapshotCandidateExample(candidate)

	var result any
	if candidate.EntityType == "book" && h.mergeService != nil {
		// Refuse rather than merge irreversibly. Merging through
		// MergeService.MergeBooks writes no journal entry, so there would be
		// nothing for UnmergeAuto to revert to -- and a merge a human
		// dispatched by keystroke is precisely the one most likely to be a
		// mistake. 503 matches how this handler treats every other endpoint
		// that needs the engine.
		if h.dedupEngine == nil {
			httputil.RespondWithServiceUnavailable(c,
				"dedup engine not available; refusing to merge because the undo journal cannot be written")
			return
		}
		mergeResult, journalKey, mergeErr := h.dedupEngine.MergeJournaled(
			id, candidate.EntityAID, candidate.EntityBID, keepID, "dedup:merge-survivor:manual")
		if mergeErr != nil {
			// MAYDEPLOY-B2: when one of the source books no longer exists (a previous
			// merge already absorbed it), the candidate is stale rather than the
			// request being a server error. Treat that as 409 Conflict and mark the
			// candidate merged so the UI's next refresh drops it.
			//
			// Typed match: only the merge service's own "the store has no such
			// row" is a stale candidate. A store I/O error whose text happens to
			// mention "not found" used to take this branch and mark a candidate
			// merged that never was.
			if _, ok := errors.AsType[*merge.BookNotFoundError](mergeErr); ok {
				if statusErr := es.UpdateCandidateStatus(id, "merged"); statusErr != nil {
					slog.Warn("dedup merge already-merged: failed to update candidate status", "candidate_id", id, "err", statusErr)
				}
				h.publishDedupMerged(c.Request.Context(), topics.DedupMergedV1{
					EntityAID:     candidate.EntityAID,
					EntityBID:     candidate.EntityBID,
					EntityType:    candidate.EntityType,
					CandidateID:   id,
					AlreadyMerged: true,
				})
				slog.Info("dedup merge skipped: source book already merged away",
					"candidate_id", id,
					"entity_a", candidate.EntityAID,
					"entity_b", candidate.EntityBID,
					"err", logger.SanitizeLogValue(fmt.Sprint(mergeErr)),
				)
				c.JSON(http.StatusConflict, gin.H{
					"status":       "already_merged",
					"candidate_id": id,
				})
				return
			}
			// A typed refusal of the caller's choice (file-less keep_id, a
			// soft-deleted participant, a book awaiting its deep scan) is a
			// 409 carrying the service's reason — the only place the user
			// learns why their pick lost. The candidate stays pending.
			if merge.IsRefusal(mergeErr) {
				slog.Warn("dedup merge refused", "candidate_id", id, "err", logger.SanitizeLogValue(fmt.Sprint(mergeErr)))
				httputil.RespondWithConflict(c, mergeErr.Error())
				return
			}
			httputil.InternalError(c, "failed to merge books", mergeErr)
			return
		}
		slog.Info("dedup merge journaled", "candidate_id", id, "journal", journalKey,
			"winner", mergeResult.PrimaryID)
		result = mergeResult

		// MAYDEPLOY-B3: sweep orphan candidates. Any *other* pending candidate
		// row that still references the merged-away book(s) is now stale —
		// clicking Merge on it would 500 ("book not found") absent the
		// PR #1160 409-hotfix path. Mark them merged proactively so the UI
		// drops them on the next refresh rather than the user having to
		// dismiss each by hand.
		if h.dedupEngine != nil && mergeResult != nil {
			var mergedAway []string
			for _, bid := range []string{candidate.EntityAID, candidate.EntityBID} {
				if bid != "" && bid != mergeResult.PrimaryID {
					mergedAway = append(mergedAway, bid)
				}
			}
			h.dedupEngine.CleanupCandidatesAfterMerge(mergedAway)
		}
	}

	if err := es.UpdateCandidateStatus(id, "merged"); err != nil {
		httputil.InternalError(c, "failed to update candidate status", err)
		return
	}

	h.publishDedupMerged(c.Request.Context(), topics.DedupMergedV1{
		EntityAID:   candidate.EntityAID,
		EntityBID:   candidate.EntityBID,
		EntityType:  candidate.EntityType,
		CandidateID: id,
	})

	// Capture the user's merge as a gold true_dup label (best-effort).
	h.recordHumanLabel(labelExample, labelTrueDup, labelReasonUserMerge)

	httputil.RespondWithOK(c, gin.H{"status": "merged", "result": result, "keep_id": keepID})
}

// RejectDedupCandidate handles POST /api/v1/dedup/candidates/:id/reject.
//
// Renamed from DismissDedupCandidate (naming-audit class "dismiss vs reject
// vs undo", docs/audits/2026-09-25-interface-naming-consistency.md class 3)
// to match the review-queue/metadata-candidate "reject" vocabulary. The
// persisted candidate status value "dismissed" is unchanged. The old
// path/name is registered as a deprecated alias in wireDedupRoutes.
func (h *Handler) RejectDedupCandidate(c *gin.Context) {
	es := h.embeddingStore
	if es == nil {
		httputil.RespondWithServiceUnavailable(c, "embedding store not available")
		return
	}

	idStr := c.Param("id")
	id, err := strconv.ParseInt(idStr, 10, 64)
	if err != nil {
		httputil.RespondWithBadRequest(c, "invalid candidate id")
		return
	}

	if err := es.UpdateCandidateStatus(id, "dismissed"); err != nil {
		httputil.InternalError(c, "failed to dismiss candidate", err)
		return
	}
	h.markDuplicatesFlaggedDirty("dismiss_candidate")

	// Capture the user's dismiss as a gold not_dup label (best-effort).
	h.captureHumanLabelByID(id, labelNotDup, labelReasonUserDismiss)

	httputil.RespondWithOK(c, gin.H{"status": "dismissed"})
}

// TriggerDedupScan handles POST /api/v1/dedup/scan.
// Delegates to the UOS registry (dedup.full-scan op) since UOS-09.
func (h *Handler) TriggerDedupScan(c *gin.Context) {
	if h.opRegistry == nil {
		httputil.RespondWithInternalError(c, "operation registry not initialized")
		return
	}
	opID, err := h.opRegistry.EnqueueOp(c.Request.Context(), "dedup.full-scan", nil)
	if err != nil {
		httputil.InternalError(c, "failed to enqueue dedup scan", err)
		return
	}
	httputil.RespondWithSuccess(c, http.StatusAccepted, map[string]string{"op_id": opID})
}

// TriggerDedupLLM handles POST /api/v1/dedup/scan-llm.
// Delegates to the UOS registry (dedup.llm-review op) since UOS-09.
func (h *Handler) TriggerDedupLLM(c *gin.Context) {
	if h.opRegistry == nil {
		httputil.RespondWithInternalError(c, "operation registry not initialized")
		return
	}
	opID, err := h.opRegistry.EnqueueOp(c.Request.Context(), "dedup.llm-review", nil)
	if err != nil {
		httputil.InternalError(c, "failed to enqueue LLM review", err)
		return
	}
	httputil.RespondWithSuccess(c, http.StatusAccepted, map[string]string{"op_id": opID})
}

// TriggerDedupAcoustID handles POST /api/v1/dedup/scan-acoustid.
// Delegates to the UOS registry (acoustid.scan op) since UOS-09.
func (h *Handler) TriggerDedupAcoustID(c *gin.Context) {
	if h.opRegistry == nil {
		httputil.RespondWithInternalError(c, "operation registry not initialized")
		return
	}
	opID, err := h.opRegistry.EnqueueOp(c.Request.Context(), "acoustid.scan", nil)
	if err != nil {
		httputil.InternalError(c, "failed to enqueue acoustid scan", err)
		return
	}
	httputil.RespondWithSuccess(c, http.StatusAccepted, map[string]string{"op_id": opID})
}

// ResetAcoustIDFingerprints handles POST /api/v1/dedup/reset-acoustid.
// Enqueues acoustid.reset-all (clears every stored fingerprint + drops
// acoustid-layer dedup candidates) immediately followed by a forced
// fingerprint rescan over the whole library. Both ops share the
// "acoustid.fingerprint" concurrency key so the rescan queues behind the
// reset and runs sequentially.
func (h *Handler) ResetAcoustIDFingerprints(c *gin.Context) {
	if h.opRegistry == nil {
		httputil.RespondWithInternalError(c, "operation registry not initialized")
		return
	}
	resetID, err := h.opRegistry.EnqueueOp(c.Request.Context(), "acoustid.reset-all", nil)
	if err != nil {
		httputil.InternalError(c, "failed to enqueue acoustid reset", err)
		return
	}
	rescanParams := map[string]any{"scope": "all", "force": true}
	rescanID, err := h.opRegistry.EnqueueOp(c.Request.Context(), "acoustid.fingerprint-rescan", rescanParams)
	if err != nil {
		// Reset already enqueued; rescan failure is non-fatal — surface it
		// in the response so the operator can re-run rescan manually.
		httputil.RespondWithSuccess(c, http.StatusAccepted, map[string]any{
			"op_id":          resetID,
			"reset_op_id":    resetID,
			"rescan_op_id":   "",
			"rescan_warning": err.Error(),
		})
		return
	}
	httputil.RespondWithSuccess(c, http.StatusAccepted, map[string]any{
		"op_id":        resetID,
		"reset_op_id":  resetID,
		"rescan_op_id": rescanID,
	})
}

// PurgeStaleCandidates handles POST /api/v1/dedup/purge-stale.
// Enqueues the dedup.purge-stale UOS op so the cleanup shows up in the
// bell with proper start/end log lines, instead of silently running and
// returning a count. Engine.PurgeStaleCandidates still does the actual
// work — see internal/plugins/dedup/purge_stale.go.
func (h *Handler) PurgeStaleCandidates(c *gin.Context) {
	if h.opRegistry == nil {
		httputil.RespondWithInternalError(c, "operation registry not initialized")
		return
	}
	opID, err := h.opRegistry.EnqueueOp(c.Request.Context(), "dedup.purge-stale", nil)
	if err != nil {
		httputil.InternalError(c, "failed to enqueue dedup purge-stale", err)
		return
	}
	httputil.RespondWithSuccess(c, http.StatusAccepted, map[string]string{"op_id": opID})
}

// TriggerEmbedScan handles POST /api/v1/dedup/embed.
// Delegates to the UOS registry (dedup.embed-scan op) since UOS-07.
func (h *Handler) TriggerEmbedScan(c *gin.Context) {
	if h.opRegistry == nil {
		httputil.RespondWithInternalError(c, "operation registry not initialized")
		return
	}
	opID, err := h.opRegistry.EnqueueOp(c.Request.Context(), "dedup.embed-scan", nil)
	if err != nil {
		httputil.InternalError(c, "failed to enqueue embed scan", err)
		return
	}
	httputil.RespondWithSuccess(c, http.StatusAccepted, map[string]string{"op_id": opID})
}

// AcoustIDSegmentComparison holds comparison data for one fingerprint segment.
type AcoustIDSegmentComparison struct {
	Segment string `json:"segment"` // "seg0" … "seg6"
	HashA   string `json:"hash_a"`  // fingerprint hex or ""
	HashB   string `json:"hash_b"`
	Match   bool   `json:"match"`
}

// AcoustIDCompareResponse is the response body for the compare-acoustid endpoint.
type AcoustIDCompareResponse struct {
	BookA         database.Book               `json:"book_a"`
	BookB         database.Book               `json:"book_b"`
	OverallScore  float64                     `json:"overall_score"`  // 0.0–1.0
	SegmentScores []AcoustIDSegmentComparison `json:"segment_scores"` // 7 entries
}

// HandleCompareAcoustID handles POST /api/v1/audiobooks/:id/compare-acoustid?other=<bookID2>.
// Computes per-segment fingerprint comparison between two books' primary files.
func (h *Handler) HandleCompareAcoustID(c *gin.Context) {
	store := h.store
	idA := c.Param("id")
	idB := c.Query("other")
	if idB == "" {
		httputil.RespondWithBadRequest(c, "missing ?other= query parameter")
		return
	}

	bookA, err := store.GetBookByID(idA)
	if err != nil || bookA == nil {
		httputil.RespondWithNotFound(c, "book", idA)
		return
	}
	bookB, err := store.GetBookByID(idB)
	if err != nil || bookB == nil {
		httputil.RespondWithNotFound(c, "book", idB)
		return
	}

	filesA, _ := store.GetBookFiles(idA)
	filesB, _ := store.GetBookFiles(idB)

	primary := func(files []database.BookFile) *database.BookFile {
		for i := range files {
			if files[i].AcoustIDSeg0 != "" {
				return &files[i]
			}
		}
		if len(files) > 0 {
			return &files[0]
		}
		return nil
	}

	fa := primary(filesA)
	fb := primary(filesB)

	segNames := []string{"seg0", "seg1", "seg2", "seg3", "seg4", "seg5", "seg6"}

	segsA := []string{"", "", "", "", "", "", ""}
	segsB := []string{"", "", "", "", "", "", ""}
	if fa != nil {
		segsA = []string{fa.AcoustIDSeg0, fa.AcoustIDSeg1, fa.AcoustIDSeg2, fa.AcoustIDSeg3, fa.AcoustIDSeg4, fa.AcoustIDSeg5, fa.AcoustIDSeg6}
	}
	if fb != nil {
		segsB = []string{fb.AcoustIDSeg0, fb.AcoustIDSeg1, fb.AcoustIDSeg2, fb.AcoustIDSeg3, fb.AcoustIDSeg4, fb.AcoustIDSeg5, fb.AcoustIDSeg6}
	}

	var comparisons []AcoustIDSegmentComparison
	var matching, total int
	for i, name := range segNames {
		a, b := segsA[i], segsB[i]
		comp := AcoustIDSegmentComparison{Segment: name, HashA: a, HashB: b}
		if a != "" && b != "" {
			total++
			comp.Match = a == b
			if comp.Match {
				matching++
			}
		}
		comparisons = append(comparisons, comp)
	}

	overall := 0.0
	if total > 0 {
		overall = float64(matching) / float64(total)
	}

	httputil.RespondWithOK(c, AcoustIDCompareResponse{
		BookA:         *bookA,
		BookB:         *bookB,
		OverallScore:  overall,
		SegmentScores: comparisons,
	})
}

// publishDedupMerged announces books.dedup.merged.v1 through the publisher
// seam; a handler built without one publishes nothing.
func (h *Handler) publishDedupMerged(ctx context.Context, p topics.DedupMergedV1) {
	if h.events != nil {
		h.events.DedupMerged(ctx, p)
	}
}

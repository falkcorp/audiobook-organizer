// file: internal/audiobooks/service_query.go
// guid: c5f9d4e3-f6a7-8b90-ac1d-2e3f4a5b6c7d

package audiobooks

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	blevequery "github.com/blevesearch/bleve/v2/search/query"

	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/querygrammar"
	"github.com/falkcorp/audiobook-organizer/internal/search"
	"github.com/falkcorp/audiobook-organizer/internal/util"
)

// GetAudiobooks retrieves audiobooks with optional filtering.
// Supports search, author_id, series_id, is_primary_version, and library_state filters.
// search, author_id and series_id are ANDed: any of them that accompanies
// another narrows the result rather than being ignored.
func (svc *AudiobookService) GetAudiobooks(ctx context.Context, limit int, offset int, search string, authorID *int, seriesID *int, filters ...ListFilters) ([]database.Book, error) {
	books, _, err := svc.GetAudiobooksWithTotal(ctx, limit, offset, search, authorID, seriesID, filters...)
	return books, err
}

// GetAudiobooksWithTotal is GetAudiobooks plus the number of MATCHES for the
// request, which is not the same thing as the length of the page returned.
//
// The int is -1 when this layer cannot establish a true total (the generic
// unfiltered list path, where the caller already has cheaper dedicated count
// queries, and the non-Bleve substring fallback which exposes no count).
// Callers must treat -1 as "unknown" and fall back to their previous
// behaviour rather than rendering it.
//
// A caveat worth stating rather than burying: when a search is combined with
// post-filters, the total is exact only while the match set fits inside
// searchPostFilterWindow. Past that it is a lower bound and a warning is
// logged. It is not silently capped. A search scoped by author_id or
// series_id is NOT windowed: it is evaluated against the scoped book set
// itself (see searchWithinIDs), so its total is always exact.
//
// Any request carrying author_id or series_id — with or without a search or
// other filters — pages with limit/offset and returns the exact size of the
// scoped set. Until 2026-09-12 a BARE ?author_id=N or ?series_id=N (no other
// filter) ignored limit/offset and returned the whole set with total -1.
// limit follows the same contract as every other path: <=0 (or >100000)
// means the default 50, never "all".
func (svc *AudiobookService) GetAudiobooksWithTotal(ctx context.Context, limit int, offset int, search string, authorID *int, seriesID *int, filters ...ListFilters) ([]database.Book, int, error) {
	books, total, _, err := svc.GetAudiobooksPage(ctx, limit, offset, search, authorID, seriesID, filters...)
	return books, total, err
}

// queryAudiobooks is the uncached pipeline behind GetAudiobooksPage: every
// branch described on GetAudiobooksWithTotal. limit and offset arrive already
// normalized (the search result cache passes searchFullLimit to take the whole
// match set in one call).
//
// restrict, when non-nil, confines a SEARCH to those book IDs, intersected
// with any author_id/series_id membership. The search result cache uses it to
// re-evaluate only the books that changed since an entry was built, through
// exactly the DSL, filters and ordering an unrestricted request applies.
//
// build is true for the search result cache's full-list builds and
// re-evaluations. It lifts the searchPostFilterWindow over-fetch cap (a cached
// list is served as the COMPLETE match set with an exact count, and a patch
// re-evaluates changed books with no window, so a capped build would disagree
// with its own patches), and it hydrates hits fail-closed (see hydrateBuild):
// a list that silently lost rows to a read error must not be cached.
//
// A query whose field filters hold a regex or glob takes one pattern slot
// (querygrammar.AcquirePatternSlot; a *BusyError when none frees within its
// wait) and a Budget of libraryPatternBudget for its pattern matches, or
// shares the request's (WithSharedSearchAllowance, search_allowance.go). A spent
// budget returns its *TooSlowError (or, for a match that cannot be trusted on a
// field cut at the pattern input limit, its *InexactError) and nothing else: the walk's predicate can
// only answer false once the budget is spent, so any rows it produced are
// incomplete and are dropped. Every list path (GetAudiobooksPage, the search
// result cache's builds, MatchingBookIDs) runs through here, so the slot is
// taken at this ONE level and never nested (CountAudiobooksFiltered, the
// other scan, is never called from inside this one).
func (svc *AudiobookService) queryAudiobooks(ctx context.Context, limit int, offset int, search string, authorID *int, seriesID *int, f ListFilters, restrict map[string]struct{}, build bool) ([]database.Book, int, error) {
	// The public entry points resolve ident: before keying any cache on f;
	// this catches a caller that reaches the pipeline another way.
	f, err := svc.resolveIdentFilters(f)
	if err != nil {
		return nil, 0, err
	}
	if !fieldFiltersCostly(f.FieldFilters) {
		return svc.queryAudiobooksBudgeted(ctx, limit, offset, search, authorID, seriesID, f, restrict, build, nil)
	}
	budget, end, err := patternAllowance(ctx)
	if err != nil {
		return nil, 0, err
	}
	defer end()
	books, total, err := svc.queryAudiobooksBudgeted(ctx, limit, offset, search, authorID, seriesID, f, restrict, build, budget)
	if berr := budget.Err(); berr != nil {
		return nil, 0, berr
	}
	return books, total, err
}

// libraryPatternBudget is the regex/glob matching time one Library list or
// count scan may spend (querygrammar.Budget). It times only the pattern
// matches, not the scan: a cold memdb or a slow Pebble read must not turn a
// plain search into "simplify your pattern". A var so tests can shrink it.
var libraryPatternBudget = querygrammar.DefaultPatternBudget

// queryAudiobooksBudgeted is queryAudiobooks with the pattern budget its
// field-filter matches are timed against (nil: untimed).
func (svc *AudiobookService) queryAudiobooksBudgeted(ctx context.Context, limit int, offset int, search string, authorID *int, seriesID *int, f ListFilters, restrict map[string]struct{}, build bool, budget *querygrammar.Budget) ([]database.Book, int, error) {

	// A bare series listing with no sort defaults to reading order. Set here,
	// before hasSorting/heavySorting below read SortBy, so the default takes
	// the same materialise-sort-paginate route an explicit request does.
	// Not applied to a search: with no sort, a search keeps relevance order.
	if seriesID != nil && search == "" && f.SortBy == "" {
		f.SortBy = SortBySeriesPosition
	}
	// series_position without an author_id or series_id is dropped here, before
	// anything below routes on SortBy; see ScopedSort for why. This must stay
	// after the default above (which only fires with a seriesID, so it is never
	// dropped). The debug line is the service's record of the drop. Callers see
	// it through the handler, which leaves sort_by out of applied_filters.
	if sb, so := ScopedSort(f.SortBy, f.SortOrder, authorID, seriesID); sb != f.SortBy {
		slog.Debug("GetAudiobooksWithTotal: series_position needs author_id or series_id; using the default order",
			"sort_by", f.SortBy, "sort_order", f.SortOrder, "has_search", search != "")
		f.SortBy, f.SortOrder = sb, so
	}
	// An unrecognised sort_by is NOT a sort. sort_by reaches here straight
	// from the query string (see server/audiobooks_helpers.go), and testing
	// only `!= ""` made a typo expensive: it set heavySorting, which zeroes
	// the store's limit/offset and pulls the WHOLE filtered library back, and
	// then applySorting did nothing at all because SortBooks has no comparator
	// for the field. A full-corpus fetch to produce the same rows the cheap
	// path returns.
	//
	// Requiring a real comparator changes no response: the order was already
	// whatever the store handed back, and it still is — the page is just
	// chosen by the store instead of after materialising everything. This is
	// deliberately NOT a rejection: sort_by has always accepted anything, and
	// turning an accepted request into an error is a caller-visible change
	// that belongs to whoever owns the API contract.
	hasSorting := f.SortBy != "" && CanSortBy(f.SortBy)

	// Sorts backed by a memdb sorted index are pushed down and streamed;
	// everything else materialises the match set in the store and sorts it
	// there (see MemStore.GetBookSummaries).
	//
	// This used to be hardcoded as `f.SortBy == "title"`. It now asks the
	// database package, because that is where the indexes are declared —
	// with the hardcoded string, adding an index would have silently built a
	// structure that nothing ever queried.
	//
	// Do NOT re-add author/series to the list of what qualifies: this comment
	// named them until 2026-08-25, by which point they had been removed from
	// sortIndexForField precisely because no indexer can see the name (see
	// hydrateSortNames). The count and the list are left out here on purpose —
	// they were stale within one commit of being written, and the map is one
	// jump away.
	sortPushdownable := database.CanPushDownSort(f.SortBy)
	heavySorting := hasSorting && !sortPushdownable
	hasPerUser := len(f.PerUserFilters) > 0 && f.UserID != ""
	hasFingerprintingFilters := f.FingerprintStatus != "" || f.CoveragePercentMin != nil || f.CoveragePercentMax != nil
	// "Heavy" post-filters require fetching all rows to apply in Go.
	// IsPrimaryVersion is intentionally NOT in this set because the store
	// (memdb-backed) can push it down via an indexed iteration — fetching
	// all 68K rows to satisfy ?is_primary_version=true was the prod
	// "library spins forever" bug.
	// RestrictToIDs has to make a query "heavy", not merely post-filtered.
	// The light branch below calls summariesPushdown, whose filter carries only
	// IsPrimaryVersion/SortBy/ExcludeQuarantined -- RestrictToIDs is not on it.
	// A request holding ONLY an ID restriction (?has_file_errors=true with no
	// other filter) would therefore push down nothing, set didPushdown=true on
	// the strength of the type assertion, and skip the post-filter on that
	// basis: the entire library, for a request that asked to narrow it.
	//
	// "Heavy" does not mean fetch-everything here. The heavy branch calls
	// summariesPushdownFiltered with the REAL limit/offset and the full
	// BookSummaryFilter, and the store walkers short-circuit on an ID set
	// (memdb_summaries.go, pebble_store.go), so the restricted query stays a
	// page-sized walk.
	hasHeavyPostFilters := f.LibraryState != "" || f.Tag != "" || len(f.Tags) > 0 || len(f.FieldFilters) > 0 || hasPerUser || heavySorting || hasFingerprintingFilters || f.RestrictToIDs != nil ||
		f.ExcludeHiddenFromOthers || f.ExcludeExplicit
	// ExcludeQuarantined is light, not heavy: the list handler sets it on every
	// default request and the store pushes it down. It is in this set for the
	// paths that cannot push it down (search hydration, a store without the
	// filtered-summary capability), which otherwise return quarantined books
	// and count them.
	hasPostFilters := hasHeavyPostFilters || f.IsPrimaryVersion != nil || f.ExcludeQuarantined || sortPushdownable

	// When heavy post-filters are active, fetch all and filter in memory.
	storeLimit := limit
	storeOffset := offset
	if hasHeavyPostFilters {
		storeLimit = 0
		storeOffset = 0
	}

	// Initialize as empty slice to ensure we return [] instead of null
	books := []database.Book{}
	var err error
	// alreadySortedAndPaginated is set true only by the didPushdown+heavySorting
	// branch below, which sorts and paginates the pushdown result itself. It
	// skips the trailing applySorting call so an already-paginated (≤limit-sized)
	// page isn't needlessly re-sorted.
	alreadySortedAndPaginated := false

	// resultTotal is the number of MATCHES for this request, as distinct from
	// the length of the page returned. It stays -1 until a branch below can
	// establish it; -1 means "not known here", and the caller substitutes the
	// page length exactly as it always did.
	resultTotal := -1

	// author_id / series_id that did NOT become the base set below are applied
	// as a post-filter. The branch chain further down picks exactly one base
	// set — search, else author, else series — and until 2026-09-12 nothing
	// re-applied the ids it passed over: ?series_id=N&search=foo answered from
	// the whole library, and author_id silently won over series_id when both
	// were sent.
	//
	// Membership is resolved through the SAME store getters the author/series
	// base branches use, so "is this book by author N / in series N" means
	// exactly what the plain ?author_id=N listing means: the book_authors
	// junction (co-authors included, not only the denormalized Book.AuthorID),
	// primary versions only, soft-deleted rows excluded.
	//
	// With a search, the membership set is also what the search runs AGAINST
	// (searchWithinIDs): Bleve gets the set as a doc-ID conjunction, and the
	// substring fallbacks match only the set's books. Cutting the GLOBAL search
	// to searchPostFilterWindow hits and then filtering by series was the first
	// cut of this fix, and it dropped every series book ranked past the window
	// — on a ~64k-book library a broad query inside a series does exactly that.
	// hasPostFilters is still set so the post-filter block below applies the
	// primary-version/tag/etc. filters and does the one and only pagination.
	// Only the getter the request actually needs is called; a single id with
	// no search is still served by its own base branch.
	var idMembership map[string]struct{}
	var memberAuthorID, memberSeriesID *int
	if search != "" {
		memberAuthorID, memberSeriesID = authorID, seriesID
	} else if authorID != nil {
		memberSeriesID = seriesID
	}
	if memberAuthorID != nil || memberSeriesID != nil {
		// FAIL CLOSED: nil means "no id restriction", so falling through with a
		// nil set on a getter error would serve the unrestricted result for a
		// request that asked to narrow it.
		idMembership, err = svc.resolveIDMembership(memberAuthorID, memberSeriesID)
		if err != nil {
			return nil, 0, err
		}
		hasPostFilters = true
	}
	if restrict != nil && search != "" {
		if idMembership == nil {
			idMembership = restrict
		} else {
			both := make(map[string]struct{}, min(len(idMembership), len(restrict)))
			for id := range restrict {
				if _, ok := idMembership[id]; ok {
					both[id] = struct{}{}
				}
			}
			idMembership = both
		}
		hasPostFilters = true
	}
	// A bare id listing (author_id and/or series_id, no search) must page too.
	// Its base branch below fetches the author's/series' WHOLE set, and before
	// 2026-09-12 a request with no other filter skipped the post-filter block
	// entirely: every row came back, limit/offset were ignored, and the total
	// was -1. Routing it through the post-filter block gives it the same
	// count-then-paginate treatment as every other filtered request, so the
	// total is the exact size of the set (the getters already apply the
	// primary-version and soft-delete rules; quarantine is applied below).
	if search == "" && (authorID != nil || seriesID != nil) {
		hasPostFilters = true
	}

	// Apply filters in order of precedence
	if search != "" {
		if idMembership != nil {
			// Scoped search: every match inside the author/series set, with no
			// window. The post-filter block below counts and paginates it.
			mode := hydratePage
			if build {
				mode = hydrateBuild
			}
			books, resultTotal, err = svc.searchWithinIDs(ctx, search, idMembership, f.UserID, mode)
		} else if svc.bleveSearchable() {
			// When post-filters will run below, the index must hand back the
			// whole candidate set, NOT one page.
			//
			// Fetching a single page here and then post-filtering it produced
			// two compounding faults, both measured against production on
			// 2026-08-12 with search=honour&is_primary_version=true&limit=5:
			// offset=0 returned 1 row instead of a full page, because the
			// filter deleted most of an already-cut page and nothing refilled
			// it; and offset=5/10/20 each returned 0 rows, because
			// paginateFilteredBooks then re-sliced that short page by the
			// ORIGINAL offset, which is out of range for a <=limit slice.
			// The same query without the filter paged correctly (5/5/5), which
			// is what made this look like a search-quality problem rather than
			// a pagination one.
			//
			// The non-search pushdown path already guards the identical hazard
			// by clearing hasPostFilters once the store has filtered AND
			// paginated (see the didPushdown branch below, and its comment
			// naming the same "page 2 returns zero rows" symptom). The search
			// path never got that guard. Over-fetching is the equivalent fix
			// for a path that cannot push the filter down: filter the full set
			// first, then let the existing post-filter block paginate it.
			// One load of the window for the fetch and the truncation check
			// below, so both agree even if a test changes the knob mid-search.
			window := searchWindow(build)
			fetchLimit, fetchOffset := limit, offset
			if hasPostFilters {
				fetchLimit, fetchOffset = window, 0
			}
			// A cache build with no post-filter keeps the hit IDs as they
			// come: the page is hydrated when it is served, exactly as the
			// per-request path hydrates its one page, and nothing here reads
			// a book field.
			mode := hydratePage
			if build {
				mode = hydrateBuild
				if !hasPostFilters {
					mode = hydrateIDsOnly
				}
			}
			books, resultTotal, err = svc.searchWithBleve(ctx, search, fetchLimit, fetchOffset, f.UserID, nil, mode)
			if hasPostFilters && !build && len(books) >= window {
				// Truncated: rows past the window were never considered, so any
				// count derived below is a lower bound. Say so rather than
				// reporting a confident wrong number.
				slog.Warn("search: post-filter over-fetch window exhausted; count is a lower bound",
					"window", window, "query", search)
			}
		} else {
			// No search index at all. store.SearchBooks is a *whole-query
			// substring* match over title/author/narrator only — it does not
			// tokenise, so a multi-word query like "jobs classes" matches
			// nothing rather than ANDing the terms. That is a large, silent
			// behaviour change from the Bleve path, so say it happened.
			if perr := substringFallbackProblem(search); perr != nil {
				return nil, 0, fmt.Errorf("search: %w", perr)
			}
			slog.Warn("search: search index is nil or rebuilding; falling back to substring SearchBooks",
				"query", search, "fallback", "store.SearchBooks")
			// Same over-fetch as the Bleve branch, for the same reason: the
			// post-filter block below paginates, so it must be handed the
			// candidate set rather than one page of it.
			window := searchWindow(build)
			fbLimit, fbOffset := limit, offset
			if hasPostFilters {
				fbLimit, fbOffset = window, 0
			}
			books, err = svc.store.SearchBooks(search, fbLimit, fbOffset)
			if hasPostFilters && !build && len(books) >= window {
				slog.Warn("search: post-filter over-fetch window exhausted; count is a lower bound",
					"window", window, "query", search, "fallback", "store.SearchBooks")
			}
		}
	} else if authorID != nil {
		// GetBooksByAuthorIDCore is Core-typed (STOREFID P3-W2); GetAudiobooks'
		// public signature ([]database.Book, shared with SearchBooks/
		// GetBooksBySeriesIDCore below and the caller's downstream filtering) is
		// out of scope to retype here, so convert back via BookCore.ToBook().
		var booksCore []database.BookCore
		booksCore, err = svc.store.GetBooksByAuthorIDCore(*authorID)
		if err == nil {
			books = make([]database.Book, len(booksCore))
			for i := range booksCore {
				books[i] = booksCore[i].ToBook()
			}
			// The memdb author getter gathers IDs into a map and returns them
			// in map-iteration order, which differs per call. That was harmless
			// while this listing was never paginated; now that it is, an
			// unordered base set would repeat and skip rows between pages. ID
			// order is the key order the Pebble fallback already returns. The
			// store getter is left alone because its other callers (ABS
			// caches, merges) do not need an order and should not pay for one.
			// The series branch is NOT re-sorted: its getter returns books in
			// series order, which is the order a series listing should keep.
			sort.Slice(books, func(i, j int) bool { return books[i].ID < books[j].ID })
		}
	} else if seriesID != nil {
		// GetBooksBySeriesIDCore is Core-typed (STOREFID W4); same rationale
		// as the authorID branch above.
		var booksCore []database.BookCore
		booksCore, err = svc.store.GetBooksBySeriesIDCore(*seriesID)
		if err == nil {
			books = make([]database.Book, len(booksCore))
			for i := range booksCore {
				books[i] = booksCore[i].ToBook()
			}
		}
	}

	// Fall back to generic list only when no filter was applied
	if search == "" && authorID == nil && seriesID == nil {
		// Pushdown path: only "light" filters (is_primary_version, title
		// sort) — let the store paginate using its index, no in-memory
		// full-scan.
		sortAsc := !strings.EqualFold(f.SortOrder, "desc")
		if !hasHeavyPostFilters {
			// primaryKey renders the *bool as a stable token. Formatting the
			// pointer itself with %v prints its memory address, which is unique
			// per request — so the cache key never matched and the list cache
			// never hit for is_primary_version queries (every library page).
			primaryKey := "nil"
			if f.IsPrimaryVersion != nil {
				primaryKey = strconv.FormatBool(*f.IsPrimaryVersion)
			}
			// Generation-scoped: a created/updated/deleted book advances
			// svc.libGen, so pages cached before that mutation can no longer be
			// addressed by any reader. Build the key through Generation.Key so
			// the read below and the Set further down cannot drift apart.
			cacheKey := svc.libGen.Key("all:", fmt.Sprintf("%d:%d:p=%s:sb=%s:asc=%v:noq=%v",
				limit, offset, primaryKey, f.SortBy, sortAsc, f.ExcludeQuarantined))
			if cached, ok := svc.listCache.Get(cacheKey); ok {
				return cached, -1, nil
			}
			summaries, didPushdown, sErr := svc.summariesPushdown(storeLimit, storeOffset, f.IsPrimaryVersion, f.SortBy, sortAsc, f.ExcludeQuarantined, hasPostFilters)
			if sErr == nil && summaries != nil {
				books = bookSummariesToBooks(summaries)
				// Normalize BEFORE caching. The cache-hit branch above returns
				// early and never reaches the tail normalization, so caching
				// the raw projection would make the same request answer
				// differently on a hit than on a miss.
				normalizeEffectivePrimaryVersion(books)
				// Cache ONLY when the store actually applied the filter.
				// cacheKey encodes p=<IsPrimaryVersion>, so a value stored
				// under it must be the result of having applied that
				// predicate. When summariesPushdown falls back
				// (didPushdown=false) it returns the UNFILTERED page from
				// GetAllBookSummaries; the post-filter further down repairs
				// the slice returned to THIS caller but not the cached copy,
				// so caching unconditionally published rows the filter
				// excludes, and every later request for the same key was
				// served them from the early return above.
				// A fallback page is a valid entry only when there was nothing
				// for the fallback to ignore. With no post-filter it is
				// GetAllBookSummaries(limit, offset), which honours the page
				// geometry but ignores all three predicates the key
				// encodes. Gating on didPushdown ALONE would disable the list
				// cache for the commonest query (the plain unfiltered library
				// list) on every store without summary pushdown, which in
				// production is the ~2 minute memdb warmup after startup.
				fallbackAnswersTheKey := f.IsPrimaryVersion == nil &&
					f.SortBy == "" && !f.ExcludeQuarantined
				// A full-match-set fetch (MatchingBookIDs passes searchFullLimit)
				// is not a page: caching it would park the whole library in
				// the list cache under a key no page request ever reads.
				isPage := limit <= 100000
				if isPage && (didPushdown || fallbackAnswersTheKey) {
					svc.listCache.Set(cacheKey, books)
				}
			}
			// When the store applied the filter AND paginated, the page is
			// final. Running the post-filter block would re-slice this
			// already-paginated page by the original offset — which is out of
			// bounds for a ≤limit slice, so every offset>0 ("page 2") returned
			// zero rows. Skip it. If the store fell back to the unfiltered path
			// (didPushdown=false), keep the post-filter so IsPrimary is applied.
			if didPushdown {
				hasPostFilters = false
				// The store ORDERED this page as well as paginating it, so the
				// trailing applySorting must not run on it either.
				//
				// This arm is reached when the sort streams from an index, so
				// it looks like the safe case — it is the opposite. The keys
				// that can be indexed but are absent from BookSummary (year,
				// bitrate, bitrate_kbps) come back correctly ordered from the
				// store and are then re-sorted here against fields
				// bookSummariesToBooks did not carry. Every pair ties, and
				// SortBooks' ID tiebreaker rewrites the store's correct answer
				// into insertion order. ENABLING an index was what broke the
				// sort: with the index off, the request takes the heavy branch
				// below, which already skips its own re-sort.
				//
				// "year" is the shipped default for enabled_sort_indexes, so
				// this was the one sort key a default install had enabled.
				// See docs/audits/2026-08-25-author-series-sort-degenerate.md.
				alreadySortedAndPaginated = true
			}
		} else {
			// Heavy-filter pushdown: build a BookSummaryFilter that
			// captures every predicate the walker can apply in-loop, then
			// call summariesPushdownFiltered with REAL limit/offset. The
			// walker stops at limit+offset matches — no full-corpus
			// materialization, no 1GB working set per query.
			//
			// Falls back to the legacy fetch-all-then-filter path when the
			// filter set contains something we can't push down. Previously
			// non-title sorts and fingerprint filters always fell back; now they
			// go through pushdown with predicates, reducing fetched rows from
			// ~68K (unfiltered) to only the filtered subset (e.g. ~38K primary).
			if bsf, pushdownOK, pebbleLookups := svc.buildBookSummaryFilterWithLookupCount(f, sortAsc, budget); pushdownOK {
				// Always ask for the PAGE. bsf carries the sort for every key
				// database.CanSortBooksBy accepts, and a store with the
				// filtered-summary capability orders the match set and
				// paginates it, so there is nothing left for this function to
				// choose rows with.
				//
				// This used to pass (0, 0) whenever heavySorting was set, to
				// fetch everything and sort here. That is expensive twice over:
				// the store materialises the matches to sort them, and then
				// bookSummariesToBooks rebuilds every one as a database.Book.
				// Book is 904 bytes against BookSummary's 240, so a 68K-row
				// library rebuilt ~61 MB of Book values to keep `limit` of them.
				//
				// That holds for every key that reaches this branch. The one
				// sortable key bsf cannot carry, the service-side
				// SortBySeriesPosition, never gets here: ScopedSort drops it at
				// the top of this function unless an author_id or series_id is
				// set, and those listings take the post-filter path instead.
				// Until 2026-09-12 it did reach this branch and fetched every
				// match unpaged to sort it here, which is exactly the per-page
				// cost described above.
				//
				// When the store lacks the capability these arguments are
				// ignored entirely (summariesPushdownFiltered calls
				// GetAllBookSummaries(0, 0)) and didPushdown is false, so the
				// post-filter path below still owns filtering and pagination.
				summaries, didPushdown, sErr := svc.summariesPushdownFiltered(limit, offset, bsf)
				if sErr == nil && summaries != nil {
					books = bookSummariesToBooks(summaries)
				}
				if pebbleLookups != nil && *pebbleLookups > 0 {
					slog.Debug("GetAudiobooks: stripped-field predicate Pebble fallback",
						"lookups", *pebbleLookups, "books_returned", len(books))
				}
				if didPushdown {
					// The memdb walker already applied every predicate carried
					// on bsf — tags (RestrictToIDs), IsPrimaryVersion,
					// LibraryState, ReviewStatus, and the closure covering
					// FieldFilters/FingerprintStatus/CoveragePercent/
					// PerUserFilters — against the real memdb *Book. Re-running
					// those same filters below would evaluate them against
					// bookSummariesToBooks(summaries) projections instead, and
					// BookSummary doesn't carry every Book field (Language,
					// Genre, Publisher, Edition, Codec, Quality,
					// FingerprintStatus, CoveragePercent are all
					// BookSummary-absent — see database.BookSummary). A
					// re-check would read those as "" / zero and drop every
					// row, so a heavy filter combined with a non-title sort
					// came back with 0 books despite CountAudiobooksFiltered
					// (which never re-filters) reporting the correct N. Skip
					// the post-filter pass unconditionally once the store has
					// pushed the filter down — never re-apply it.
					hasPostFilters = false
					// The store ordered the match set and returned THIS page
					// of it, so nothing further may touch either property.
					// Re-sorting an ordered page corrupts it (the ID
					// tiebreaker rewrites it into insertion order once the
					// comparator reads a field BookSummary dropped), and
					// re-paginating it is the "page 2 returns zero rows" bug:
					// re-slicing a ≤limit page by the original offset.
					alreadySortedAndPaginated = true
				}
			} else {
				// pushdownOK == false is only reachable when tag→ID
				// resolution (GetBooksByTag) errored inside
				// buildBookSummaryFilterWithLookupCount. The old behavior
				// silently fetched the entire corpus (zero-value filter =
				// no pushdown), which is a full-library scan hidden behind
				// an error. Make it loud so the fetch-all is visible in logs;
				// the subsequent post-filter tag pass re-calls GetBooksByTag
				// and surfaces the same error to the caller, so this branch's
				// result is discarded anyway — the warn is the observable
				// signal that the fallback fired.
				slog.Warn("GetAudiobooks: pushdown filter construction failed; falling back to full fetch",
					"tag", f.Tag, "tags", f.Tags, "library_state", f.LibraryState)
				summaries, _, sErr := svc.summariesPushdownFiltered(storeLimit, storeOffset, database.BookSummaryFilter{
					// These summaries carry no audience flags, so the store has
					// to drop those books here; the post-filter cannot.
					ExcludeHiddenFromOthers: f.ExcludeHiddenFromOthers,
					ExcludeExplicit:         f.ExcludeExplicit,
					SharedWithViewer:        f.SharedWithViewer,
				})
				if sErr == nil && summaries != nil {
					books = bookSummariesToBooks(summaries)
				}
			}
		}
	}

	if err != nil {
		return nil, 0, err
	}

	// Apply post-filters
	if hasPostFilters {
		// If tag filter is set, build a set of matching book IDs (intersection of all tags)
		var tagBookIDs map[string]struct{}
		tagsToMatch := f.Tags
		if len(tagsToMatch) == 0 && f.Tag != "" {
			tagsToMatch = []string{f.Tag}
		}
		if len(tagsToMatch) > 0 {
			for _, tag := range tagsToMatch {
				if tag == "" {
					continue
				}
				ids, tagErr := svc.store.GetBooksByTag(tag)
				if tagErr != nil {
					return nil, 0, tagErr
				}
				curSet := make(map[string]struct{}, len(ids))
				for _, id := range ids {
					curSet[id] = struct{}{}
				}
				if tagBookIDs == nil {
					tagBookIDs = curSet
				} else {
					for id := range tagBookIDs {
						if _, ok := curSet[id]; !ok {
							delete(tagBookIDs, id)
						}
					}
				}
				if len(tagBookIDs) == 0 {
					break
				}
			}
		}

		filtered := make([]database.Book, 0, len(books))
		for _, b := range books {
			if len(tagsToMatch) > 0 {
				if tagBookIDs == nil {
					continue
				}
				if _, ok := tagBookIDs[b.ID]; !ok {
					continue
				}
			}
			// ANDed independently of tags, so it is applied whether or not a
			// tag filter is present. Test the map for nil rather than for
			// emptiness: nil means "no ID restriction", while a non-nil empty
			// set legitimately excludes every book, and len()==0 cannot tell
			// those apart. Same nil/empty contract as
			// database.BookSummaryFilter.RestrictToIDs.
			if f.RestrictToIDs != nil {
				if _, ok := f.RestrictToIDs[b.ID]; !ok {
					continue
				}
			}
			// author_id / series_id membership (see idMembership above). Kept
			// separate from RestrictToIDs so a caller-supplied restriction and
			// the id filters AND together. Same nil/empty contract.
			if idMembership != nil {
				if _, ok := idMembership[b.ID]; !ok {
					continue
				}
			}
			// The store pushes ExcludeQuarantined down on the summaries paths,
			// but the author/series getters and the search hydration do not
			// read it. The handler drops quarantined rows again after this
			// returns, so without this check a page came back short and the
			// total counted books the listing never shows.
			if f.ExcludeQuarantined && b.QuarantinedAt != nil {
				continue
			}
			if f.audienceDrops(&b) {
				continue
			}
			if f.IsPrimaryVersion != nil {
				// nil counts as primary. Routed through the shared helper so
				// this post-filter, the pushdown, and the serialized DTO all
				// compute the SAME boolean from the same nil input.
				bPrimary := database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion)
				if *f.IsPrimaryVersion != bPrimary {
					continue
				}
			}
			if f.LibraryState != "" {
				bState := ""
				if b.LibraryState != nil {
					bState = *b.LibraryState
				}
				if bState != f.LibraryState {
					continue
				}
			}
			filtered = append(filtered, b)
		}

		// Apply field-specific filters (advanced search). Books here came
		// from BookSummary projections, which never carry stripped fields
		// (description / version_notes / book_sig_v1). Route those filters
		// through the Pebble fallback so they don't silently miss.
		if len(f.FieldFilters) > 0 {
			// Compile every value once for the whole loop, not per row.
			compiledFF, compiledOK := mustCompileForPredicate(f.FieldFilters)
			if !compiledOK {
				compiledFF = nil
				filtered = filtered[:0] // fail closed; see mustCompileForPredicate
			}
			withBudget(compiledFF, budget) // a spent budget is checked by queryAudiobooks
			cheapFF, strippedFF := splitCompiledFilters(compiledFF)
			var pebbleLookups int64
			var warnOnce sync.Once
			warnFn := func(id string, err error) {
				warnOnce.Do(func() {
					slog.Warn("post-filter stripped-field Pebble fallback: GetBookByID failed; dropping row",
						"book_id", id, "err", err)
				})
			}
			fetchFull := func(id string) (*database.Book, error) {
				return svc.store.GetBookByID(id)
			}
			// author/series names are never persisted on the Book row itself
			// (populated only via joins), so this fallback path needs the
			// same id→name hydration as the memdb pushdown predicate — see
			// buildAuthorSeriesNameMaps / hydrateAuthorSeriesNames in
			// service_filtering.go (TODO 16b).
			authorNames, seriesNames, credits := svc.buildAuthorSeriesNameMaps(f.FieldFilters)
			rtFn := svc.runtimeFuncFor(f.FieldFilters)
			var scratch database.Book // one per goroutine; this loop is sequential
			fieldFiltered := make([]database.Book, 0, len(filtered))
			for i := range filtered {
				b := filtered[i]
				if matchesFieldFiltersWithStrippedFallback(&b, cheapFF, strippedFF, fetchFull, &pebbleLookups, warnFn, authorNames, seriesNames, credits, rtFn, &scratch) {
					fieldFiltered = append(fieldFiltered, b)
				}
			}
			if pebbleLookups > 0 {
				slog.Debug("GetAudiobooks post-filter: stripped-field Pebble fallback",
					"lookups", pebbleLookups, "matched", len(fieldFiltered))
			}
			filtered = fieldFiltered
		}

		// Apply fingerprinting filters
		if hasFingerprintingFilters {
			fpFiltered := make([]database.Book, 0, len(filtered))
			for _, b := range filtered {
				if f.FingerprintStatus != "" {
					// Filter by fingerprint status
					if b.FingerprintStatus != f.FingerprintStatus {
						continue
					}
				}
				if f.CoveragePercentMin != nil {
					// Filter by minimum coverage percentage
					if b.CoveragePercent < *f.CoveragePercentMin {
						continue
					}
				}
				if f.CoveragePercentMax != nil {
					// Filter by maximum coverage percentage
					if b.CoveragePercent > *f.CoveragePercentMax {
						continue
					}
				}
				fpFiltered = append(fpFiltered, b)
			}
			filtered = fpFiltered
		}

		// Apply per-user filters (read_status / progress_pct / last_played).
		// Requires a caller user ID; without one we skip rather than
		// silently dropping every book.
		if hasPerUser {
			// Built once, with one "now" for every row of the pass.
			perUserM, err := newPerUserMatcher(f.PerUserFilters)
			if err != nil {
				return nil, 0, fmt.Errorf("invalid filter value: %w", err)
			}
			perUserFiltered := make([]database.Book, 0, len(filtered))
			stateOf := svc.viewerStateReader(ctx, f.UserID)
			for _, b := range filtered {
				if perUserM.matches(stateOf(b.ID)) {
					perUserFiltered = append(perUserFiltered, b)
				}
			}
			filtered = perUserFiltered
		}

		// The post-filtered set is the real match set for this request, so its
		// length is the real total — but only if `filtered` was built from the
		// full candidate set rather than from one page. That holds for the
		// search path because the branch above over-fetches when
		// hasPostFilters (which an accompanying author_id/series_id now sets),
		// and for the author/series paths because those fetch every row up
		// front. Capture it BEFORE paginating; taking it after is the bug. The
		// handler reports this figure as "count" for every request carrying a
		// search, author_id or series_id, so this is what keeps the count and
		// the listing in agreement for those requests.
		resultTotal = len(filtered)

		// Sort the WHOLE match set, then paginate. Sorting after slicing only
		// orders each page within itself, so page 2 could hold titles that
		// belong before page 1's. A bare author_id/series_id listing used to
		// dodge this by never paginating; now that it pages, sort_by has to be
		// applied here to stay globally correct.
		applySorting(filtered, f)
		books = paginateFilteredBooks(filtered, limit, offset)
		alreadySortedAndPaginated = true
	}

	// Apply sorting to whatever reached here unsorted. Skipped when a branch
	// above already sorted (and paginated): the didPushdown+heavySorting branch,
	// or the post-filter block, which sorts the full match set before slicing.
	// Re-sorting an already-paginated ≤limit-sized page would only order it
	// within itself, never fix its membership.
	if !alreadySortedAndPaginated {
		applySorting(books, f)
	}

	// Ensure we never return null - always return empty array
	if books == nil {
		books = []database.Book{}
	}

	// Serialize the SAME effective boolean the filters above used. Covers all
	// three producers feeding this return — the Bleve search branch, the
	// author/series BookCore.ToBook() branches, and the generic
	// bookSummariesToBooks pushdown — which is why it lives here at the
	// boundary rather than inside any one of them.
	normalizeEffectivePrimaryVersion(books)

	return books, resultTotal, nil
}

// resolveIDMembership returns the IDs of the books that belong to BOTH the
// given author (when authorID is non-nil) and the given series (when seriesID
// is non-nil), resolved through GetBooksByAuthorIDCore / GetBooksBySeriesIDCore
// so the semantics are exactly those of the plain ?author_id= / ?series_id=
// listings: junction-backed author membership (a co-author counts, not only
// the denormalized Book.AuthorID), primary versions only, soft-deleted rows
// excluded.
//
// The result is never nil — a nil set means "no restriction" to the caller's
// post-filter, and every call here IS a restriction — so a request whose ids
// share no books gets an empty, non-nil set that excludes everything. A getter
// error is returned rather than degraded to "no restriction".
func (svc *AudiobookService) resolveIDMembership(authorID, seriesID *int) (map[string]struct{}, error) {
	var set map[string]struct{}
	intersect := func(cores []database.BookCore) {
		cur := make(map[string]struct{}, len(cores))
		for i := range cores {
			cur[cores[i].ID] = struct{}{}
		}
		if set == nil {
			set = cur
			return
		}
		for id := range set {
			if _, ok := cur[id]; !ok {
				delete(set, id)
			}
		}
	}
	if authorID != nil {
		cores, err := svc.store.GetBooksByAuthorIDCore(*authorID)
		if err != nil {
			return nil, fmt.Errorf("resolve author_id %d membership: %w", *authorID, err)
		}
		intersect(cores)
	}
	if seriesID != nil {
		cores, err := svc.store.GetBooksBySeriesIDCore(*seriesID)
		if err != nil {
			return nil, fmt.Errorf("resolve series_id %d membership: %w", *seriesID, err)
		}
		intersect(cores)
	}
	if set == nil {
		set = map[string]struct{}{}
	}
	return set, nil
}

// searchWithinIDs runs a search confined to the given book-ID set (the
// author_id/series_id membership) and returns EVERY in-scope match, unpaged.
// The caller's post-filter block applies the remaining filters, counts, and
// paginates, so the total is exact with no window involved.
//
// With a Bleve index the scope is pushed into the query as a DocIDQuery
// conjunction, so ranking and the DSL (including per-user filters) behave as
// for an unscoped search. With no index it runs the SearchBooks substring
// predicate over just the scoped books; see substringSearchWithin.
func (svc *AudiobookService) searchWithinIDs(ctx context.Context, query string, set map[string]struct{}, userID string, mode hydrateMode) ([]database.Book, int, error) {
	if len(set) == 0 {
		return []database.Book{}, 0, nil
	}
	ids := make([]string, 0, len(set))
	for id := range set {
		ids = append(ids, id)
	}
	sort.Strings(ids)
	if !svc.bleveSearchable() {
		if perr := substringFallbackProblem(query); perr != nil {
			return nil, 0, fmt.Errorf("search: %w", perr)
		}
		slog.Warn("search: search index is nil or rebuilding; scoped search falling back to the substring predicate",
			"query", query, "scope", len(ids), "fallback", "database.SubstringSearchRank")
		return svc.substringSearchWithin(query, ids)
	}
	return svc.searchWithBleve(ctx, query, len(ids), 0, userID, ids, mode)
}

// substringSearchWithin applies the store.SearchBooks predicate
// (database.SubstringSearchRank — the same single copy the Pebble and memdb
// scans call) to the given books only, returning every match in the same
// relevance order SearchBooks returns (database.RankSubstringMatches — the
// ranking the store scans share: tier, then shorter title, then ID).
//
// Matching the scoped books directly, instead of calling SearchBooks and
// filtering its output, is what removes the window: SearchBooks walks the
// whole library, so capping it and then filtering by series drops in-scope
// matches past the cap, while not capping it materialises every library-wide
// match of a broad query to keep a handful. Both reads here are sized by the
// scope. Errors fail the request rather than silently under-matching: a lost
// author-name map would drop every author-name match with no signal.
func (svc *AudiobookService) substringSearchWithin(query string, ids []string) ([]database.Book, int, error) {
	candidates, err := svc.store.GetBooksByIDs(ids)
	if err != nil {
		return nil, 0, fmt.Errorf("scoped search: load %d books: %w", len(ids), err)
	}
	authorIDSet := make(map[int]struct{})
	for i := range candidates {
		if candidates[i].AuthorID != nil {
			authorIDSet[*candidates[i].AuthorID] = struct{}{}
		}
	}
	authorNames := make(map[int]string, len(authorIDSet))
	if len(authorIDSet) > 0 {
		authorIDs := make([]int, 0, len(authorIDSet))
		for id := range authorIDSet {
			authorIDs = append(authorIDs, id)
		}
		authors, aErr := svc.store.GetAuthorsByIDs(authorIDs)
		if aErr != nil {
			return nil, 0, fmt.Errorf("scoped search: load author names: %w", aErr)
		}
		for id, a := range authors {
			if a != nil {
				authorNames[id] = util.NormalizeAuthor(a.Name)
			}
		}
	}
	matched := database.RankSubstringMatches(candidates, authorNames, strings.ToLower(query))
	return matched, len(matched), nil
}

// CountAudiobooksFiltered returns the count of audiobooks matching the
// given filters. Uses the memdb count-only pushdown (no projection
// allocations, no full-corpus materialization) for the common filter set.
// Falls back to materialize-and-count when the filter set contains
// something we can't push down (non-title sort doesn't matter for counts;
// fingerprint filters depend on BookFile data).
func (svc *AudiobookService) CountAudiobooksFiltered(ctx context.Context, filters ListFilters) (int, error) {
	if svc.store == nil {
		return 0, fmt.Errorf("database not initialized")
	}
	// SortBy doesn't affect counts; clear it so buildBookSummaryFilter
	// doesn't reject the filter for non-title sort. Counts don't depend
	// on iteration order.
	if err := FirstInvalidFilterValue(filters.FieldFilters); err != nil {
		return 0, fmt.Errorf("invalid filter value: %w", err)
	}
	if err := FirstInvalidFilterValue(filters.PerUserFilters); err != nil {
		return 0, fmt.Errorf("invalid filter value: %w", err)
	}
	if err := CheckFilterSetSize(filters.FieldFilters, filters.PerUserFilters); err != nil {
		return 0, fmt.Errorf("invalid filter value: %w", err)
	}
	// ident: over the Library's default view is a counter read (O(1));
	// anything else resolves to an id restriction and walks.
	if n, ok, err := svc.identCounterCount(filters); err != nil || ok {
		return n, err
	}
	filters, err := svc.resolveIdentFilters(filters)
	if err != nil {
		return 0, err
	}
	filtersForCount := filters
	filtersForCount.SortBy = ""
	// The same slot and budget rule as queryAudiobooks: a count is the same
	// walk over the same predicate.
	var budget *querygrammar.Budget
	if fieldFiltersCostly(filters.FieldFilters) {
		b, end, err := patternAllowance(ctx)
		if err != nil {
			return 0, err
		}
		defer end()
		budget = b
	}
	bsf, pushdownOK := svc.buildBookSummaryFilter(filtersForCount, true, budget)
	if pushdownOK {
		n, err := svc.countSummariesPushdownFiltered(bsf)
		if berr := budget.Err(); berr != nil {
			return 0, berr // a count over a spent budget is short, never a fact
		}
		return n, err
	}

	// Unreachable in practice — buildBookSummaryFilter now returns pushdownOK=true
	// for fingerprint filters (FingerprintStatus/CoveragePercent are denormalized
	// on Book). Kept as a defensive fallback.
	books, err := svc.store.GetAllBooksCore(0, 0)
	if err != nil {
		return 0, err
	}
	tagsToMatch := filters.Tags
	if len(tagsToMatch) == 0 && filters.Tag != "" {
		tagsToMatch = []string{filters.Tag}
	}
	var tagBookIDs map[string]struct{}
	for _, tag := range tagsToMatch {
		if tag == "" {
			continue
		}
		ids, tagErr := svc.store.GetBooksByTag(tag)
		if tagErr != nil {
			return 0, tagErr
		}
		curSet := make(map[string]struct{}, len(ids))
		for _, id := range ids {
			curSet[id] = struct{}{}
		}
		if tagBookIDs == nil {
			tagBookIDs = curSet
		} else {
			for id := range tagBookIDs {
				if _, ok := curSet[id]; !ok {
					delete(tagBookIDs, id)
				}
			}
		}
		if len(tagBookIDs) == 0 {
			break
		}
	}

	count := 0
	for _, b := range books {
		if filters.IsPrimaryVersion != nil {
			// nil counts as primary — same shared helper as the GetAudiobooks
			// post-filter above, so a count and a listing can never disagree
			// about the same nil-flagged book.
			bPrimary := database.EffectiveIsPrimaryVersion(b.IsPrimaryVersion)
			if *filters.IsPrimaryVersion != bPrimary {
				continue
			}
		}
		if filters.LibraryState != "" {
			bState := ""
			if b.LibraryState != nil {
				bState = *b.LibraryState
			}
			if bState != filters.LibraryState {
				continue
			}
		}
		if len(tagsToMatch) > 0 {
			if tagBookIDs == nil {
				continue
			}
			if _, ok := tagBookIDs[b.ID]; !ok {
				continue
			}
		}
		if filters.FingerprintStatus != "" && b.FingerprintStatus != filters.FingerprintStatus {
			continue
		}
		if filters.CoveragePercentMin != nil && b.CoveragePercent < *filters.CoveragePercentMin {
			continue
		}
		if filters.CoveragePercentMax != nil && b.CoveragePercent > *filters.CoveragePercentMax {
			continue
		}
		if database.AudienceExcludesCore(&b, filters.ExcludeHiddenFromOthers, filters.ExcludeExplicit, filters.SharedWithViewer) {
			continue
		}
		count++
	}
	return count, nil
}

// EnrichAudiobooksWithNames adds author and series names to audiobook details.
// Also aggregates duration and file size from individual files.
// Batch-fetches authors and series by unique IDs to avoid N+1 DB lookups.
//
// This is the fetch-then-enrich wrapper. Callers that have already fetched
// the book_files map should use EnrichAudiobooksWithNamesAndFiles to avoid
// a duplicate GetBookFilesForIDsCore call.
func (svc *AudiobookService) EnrichAudiobooksWithNames(books []database.Book) []AudiobookDetail {
	filesByBookID := svc.FetchBookFilesForBooks(books)
	return svc.EnrichAudiobooksWithNamesAndFiles(books, filesByBookID)
}

// EnrichAudiobooksWithNamesAndFiles is the variant that accepts a pre-fetched
// files map and threads it into aggregation, avoiding a duplicate
// GetBookFilesForIDsCore call when the caller already has the map (e.g. the
// list handler uses it again for fingerprint compute).
func (svc *AudiobookService) EnrichAudiobooksWithNamesAndFiles(books []database.Book, filesByBookID map[string][]database.BookFileCore) []AudiobookDetail {
	// Aggregate file metadata for all books at once (avoids N+1)
	svc.aggregateFileMetadataWithFiles(books, filesByBookID)

	// Collect unique IDs that need DB lookups (skip pre-loaded objects).
	authorIDs := make([]int, 0)
	seriesIDs := make([]int, 0)
	for i := range books {
		b := &books[i]
		if b.Author == nil && b.AuthorID != nil {
			authorIDs = append(authorIDs, *b.AuthorID)
		}
		if b.Series == nil && b.SeriesID != nil {
			seriesIDs = append(seriesIDs, *b.SeriesID)
		}
	}

	var authorsMap map[int]*database.Author
	var seriesMap map[int]*database.Series
	if len(authorIDs) > 0 && svc.store != nil {
		authorsMap, _ = svc.store.GetAuthorsByIDs(authorIDs)
	}
	if len(seriesIDs) > 0 && svc.store != nil {
		seriesMap, _ = svc.store.GetSeriesByIDs(seriesIDs)
	}

	enrichedBooks := make([]AudiobookDetail, 0, len(books))
	for i := range books {
		b := &books[i]
		detail := AudiobookDetail{Book: b}

		authorName := ""
		if b.Author != nil {
			authorName = b.Author.Name
		} else if b.AuthorID != nil && authorsMap != nil {
			if a, ok := authorsMap[*b.AuthorID]; ok {
				authorName = a.Name
			}
		}

		seriesName := ""
		if b.Series != nil {
			seriesName = b.Series.Name
		} else if b.SeriesID != nil && seriesMap != nil {
			if s, ok := seriesMap[*b.SeriesID]; ok {
				seriesName = s.Name
			}
		}

		if authorName != "" {
			detail.AuthorName = &authorName
		}
		if seriesName != "" {
			detail.SeriesName = &seriesName
		}
		enrichedBooks = append(enrichedBooks, detail)
	}
	return enrichedBooks
}

// searchPostFilterWindow bounds the Bleve over-fetch used when
// per-user DSL filters (read_status / progress_pct / last_played)
// must be applied in Go after the index returns candidates. Mirrors
// the playlist evaluator's defaultEvalPageSize precedent
// (internal/playlist/evaluator.go) — kept as a private, package-local
// constant rather than importing the playlist one.
//
// A variable rather than a const only so tests can shrink it (through
// SetSearchPostFilterWindowForTesting) to prove a code path is (or is not)
// bounded by it without indexing 10,000 documents. Nothing in production
// assigns it.
//
// It is an atomic, not a plain int, because it is read on goroutines the
// test does not own: the search result cache runs builds, and the
// drift-correcting rebuild it queues after a patch, on its own goroutines,
// and every searchWithBleve call loads the window. A plain int assigned by a
// test's restore func while such a build was still running was a data race
// (Woodpecker -race, TestSearchResultCache_BuildIsNotWindowed, 2026-09-28).
// Read it only through postFilterWindow.
var searchPostFilterWindow = func() *atomic.Int64 {
	v := new(atomic.Int64)
	v.Store(10000)
	return v
}()

// postFilterWindow is the current per-request post-filter over-fetch window.
func postFilterWindow() int { return int(searchPostFilterWindow.Load()) }

// bleveSearchable reports whether library search may be answered by the
// Bleve index. A nil index cannot; neither can one that is still being
// rebuilt (created empty, e.g. by a mapping-version bump, and not yet
// drained): answering from it would silently return only the books indexed
// so far. Both cases use the substring path, which reads the store.
func (svc *AudiobookService) bleveSearchable() bool {
	return svc.searchIndex.Searchable()
}

// searchWithBleve parses the query via the DSL, translates to a
// Bleve native query, and returns the matching books. Per-user
// filters produced by the translator (read_status / progress_pct /
// last_played) are applied here (INIT-4 T2) via
// search.MatchPerUserFilters: Bleve is over-fetched up to
// searchPostFilterWindow, each hit's per-user state is read and
// matched, then offset/limit slicing is applied to the filtered
// slice; with more hits than the window the index judges the filters
// instead (searchPerUserInIndex), so none is missed. Requires userID (the authenticated caller, plumbed in by
// GetAudiobooks via f.UserID); with no userID the filters are
// skipped and a warning is logged rather than silently
// over-suppressing results.
//
// Falls back to an empty slice (not nil) on zero matches so callers
// get consistent JSON shape.
// The int return is the number of MATCHES, not the length of the returned
// page. Bleve computes it on every query and hands it back as the second
// value of SearchNative; this function used to discard it with `_`, and the
// caller then substituted len(page) — which is always a plausible-looking
// number, which is why it survived so long. See searchTotalIsExact for when
// the figure is exact and when it is a lower bound.
//
// restrictIDs, when non-nil, confines the search to those book IDs: the
// translated query is ANDed with a Bleve DocIDQuery (Bleve doc IDs are book
// IDs, see BleveIndex.IndexBook), every in-scope hit is fetched rather than
// searchPostFilterWindow of them, and the substring fallbacks match only those
// books. Callers pass limit=len(restrictIDs), offset=0.
func (svc *AudiobookService) searchWithBleve(ctx context.Context, query string, limit, offset int, userID string, restrictIDs []string, mode hydrateMode) ([]database.Book, int, error) {
	ast, err := search.ParseQuery(query)
	if err != nil {
		// Parser failure: fall back to the substring search path so
		// users still see results for simple queries the DSL parser
		// rejects (e.g. punctuation-heavy book titles).
		//
		// This fallback was silent until 2026-08-13. It swaps a tokenised
		// full-text index for a whole-query substring match over
		// title/author/narrator, which changes results dramatically, and
		// nothing in the logs said so — an investigation into wrong search
		// results had to rule this path out by probing production instead of
		// reading a log line.
		if rerr := search.UnparsableRegexQuery(query, err, searchTextFieldIsKnown); rerr != nil {
			return nil, 0, fmt.Errorf("search: %w", rerr)
		}
		if perr := search.UnparsablePerUserQuery(query, err); perr != nil {
			return nil, 0, fmt.Errorf("search: %w", perr)
		}
		slog.Warn("search: DSL parse failed; falling back to substring SearchBooks",
			"query", query, "err", err, "fallback", "store.SearchBooks")
		if restrictIDs != nil {
			return svc.substringSearchWithin(query, restrictIDs)
		}
		books, sErr := svc.store.SearchBooks(query, limit, offset)
		// SearchBooks exposes no match count, so the only accurate figure
		// available here is the page length. Callers must not treat this as
		// a true total; it is the pre-existing behaviour for this fallback.
		return books, len(books), sErr
	}
	// One instant for this whole search: relative date terms in the Bleve query
	// and in the per-user pass below resolve against the same now.
	now := time.Now()
	// A per-user term the per-user pass cannot evaluate as written (a value that is
	// no status/number/date, a pattern) is refused, never answered as something
	// else. The HTTP list refuses it up front; this is the same check for every
	// other caller (a scoped search), and its error is a search.PerUserValueError,
	// which the handler answers with a 400.
	//
	// A tag: term is refused the same way where it cannot be applied exactly (under
	// an OR, an alternation or a NOT; search.CheckTagTerms).
	if err := search.CheckQueryTerms(ast, now); err != nil {
		return nil, 0, fmt.Errorf("search: %w", err)
	}
	tr, err := search.TranslateQuery(ast, now)
	if err != nil {
		// Same silent-degradation hazard as the parse-failure branch above:
		// the query parsed fine but could not be expressed as a Bleve query,
		// and the user silently gets substring results instead.
		slog.Warn("search: query translation failed; falling back to substring SearchBooks",
			"query", query, "err", err, "fallback", "store.SearchBooks")
		if restrictIDs != nil {
			return svc.substringSearchWithin(query, restrictIDs)
		}
		books, sErr := svc.store.SearchBooks(query, limit, offset)
		return books, len(books), sErr
	}

	bleveQ, perUser := tr.Query, tr.PerUser
	if tr.Mixed != nil {
		// A per-user term under an OR with a sibling, or under a NOT over a group:
		// the flat post-filter below would AND it. The viewer's rows turn each
		// per-user term into an index query (search.MixedQuery), so the index
		// answers the whole expression, with its own ranking, paging and match
		// count, and perUser stays empty.
		rows, rerr := svc.viewerRowsForMixedQuery(ctx, userID)
		if rerr != nil {
			return nil, 0, rerr
		}
		if bleveQ, err = tr.Mixed.Query(rows); err != nil {
			return nil, 0, fmt.Errorf("search: %w", err)
		}
	}

	// tag: terms are EXACT tag filters, not index terms: the index holds a tag as
	// words ("to-read" would match every book tagged "read"), so each is resolved
	// with GetBooksByTag, the lookup the tags[] parameter and the tag chips use,
	// and the books that carry every one of them become the scope of the rest of
	// the query, ANDed with any scope the caller already set (author, series).
	if len(tr.Tags) > 0 {
		tagIDs, tagErr := search.ResolveTagIDs(svc.store, tr.Tags)
		if tagErr != nil {
			return nil, 0, tagErr
		}
		if restrictIDs != nil {
			tagIDs = intersectSortedIDs(tagIDs, restrictIDs)
		}
		if len(tagIDs) == 0 {
			return []database.Book{}, 0, nil
		}
		restrictIDs = tagIDs
	}

	window := postFilterWindow()
	if restrictIDs != nil {
		bleveQ = blevequery.NewConjunctionQuery([]blevequery.Query{bleveQ, blevequery.NewDocIDQuery(restrictIDs)})
		// The scope bounds the hit count, so fetching len(restrictIDs) hits
		// is every in-scope match — nothing is truncated.
		window = len(restrictIDs)
	}

	if len(perUser) > 0 && userID != "" && !config.AppConfig.DisablePerUserSearchFilters {
		ids, candidates, err := svc.searchIndex.IDs(ctx, bleveQ, 0, window)
		if err != nil {
			return svc.indexSearchFailed(ctx, query, limit, offset, restrictIDs, err)
		}
		if restrictIDs == nil && candidates > uint64(len(ids)) {
			// More candidates than the window (read_status:finished alone has the
			// whole library), so the matches may lie past it: let the index judge
			// the per-user terms, which needs no window.
			page, total, err := svc.searchPerUserInIndex(ctx, bleveQ, limit, offset, userID, perUser, now)
			if err == nil {
				books, err := svc.hydrateSearchHits(page, mode)
				if err != nil {
					return nil, 0, err
				}
				if books == nil {
					books = []database.Book{}
				}
				return books, total, nil
			}
			if cerr := ctx.Err(); cerr != nil {
				return nil, 0, cerr
			}
			perUserSearchLog.Warn("search: post-filter window exhausted; results beyond it are truncated: window=%d err=%s",
				window, logger.SanitizeLogValue(err.Error()))
		}
		// Judge every candidate by id, load no book yet: a small candidate list is
		// read one state row per id, a larger one (or any on a store that can list)
		// by one scan of the viewer's rows (see perUserPointReadMax), the candidates
		// that fail the per-user filters go, and only the page that is left is
		// hydrated. A scope of tens of thousands of books (a system tag, an author)
		// therefore costs one row scan and one page of books, not a book and a state
		// row per candidate.
		ids, err = svc.idsMatchingPerUser(ctx, userID, ids, perUser, now)
		if err != nil {
			return nil, 0, err
		}
		// The match count is taken BEFORE the page is cut from it. Taking it
		// afterwards is exactly the bug this change fixes.
		perUserTotal := len(ids)
		// Apply pagination after filtering: an offset beyond the matches yields an
		// empty page, not an error (mirrors GetAudiobooks' heavy post-filter
		// slicing above).
		if offset > 0 && offset < len(ids) {
			ids = ids[offset:]
		} else if offset >= len(ids) {
			ids = nil
		}
		if limit > 0 && limit < len(ids) {
			ids = ids[:limit]
		}
		// Batch-hydrate (INIT-4 T3): one store call for the page. FAIL-OPEN at the
		// call site (spec §C3): hydrateSearchHits warns and serves the rows it got
		// when GetBooksByIDs errors, rather than failing the whole page.
		filtered, hydrateErr := svc.hydrateSearchHits(ids, mode)
		if hydrateErr != nil {
			return nil, 0, hydrateErr
		}
		if filtered == nil {
			filtered = []database.Book{}
		}
		// perUserTotal is counted BEFORE the offset/limit slice above, so it is
		// the number of matches, not the page length. It is exact unless the
		// over-fetch window was exhausted and the index could not judge the
		// filters (warned about above), in which case it is a lower bound — Bleve's own total cannot be used here because
		// the per-user predicate is evaluated in Go, outside the index.
		return filtered, perUserTotal, nil
	}

	if len(perUser) > 0 {
		reason := "no_user_context"
		if config.AppConfig.DisablePerUserSearchFilters {
			reason = "disabled_by_config"
		}
		slog.Warn("search: per-user filters dropped, no user context",
			"filters", len(perUser), "reason", reason)
	}

	// bleveTotal is the match count for the whole query, independent of the
	// offset/limit page requested. This value was previously discarded with
	// `_`, and the HTTP layer reported len(page) in its place.
	ids, bleveTotal, err := svc.searchIndex.IDs(ctx, bleveQ, offset, limit)
	if err != nil {
		return svc.indexSearchFailed(ctx, query, limit, offset, restrictIDs, err)
	}
	// Batch-hydrate (INIT-4 T3): one store call instead of one per hit.
	// FAIL-OPEN at the call site (spec §C3): a non-nil error from
	// GetBooksByIDs must not fail the whole search page — warn and keep
	// serving the rows hydrated so far, mirroring the old per-hit loop's
	// silent-skip-on-error semantics.
	books, hydrateErr := svc.hydrateSearchHits(ids, mode)
	if hydrateErr != nil {
		return nil, 0, hydrateErr
	}
	if books == nil {
		books = []database.Book{}
	}
	return books, int(bleveTotal), nil
}

// indexSearchFailed answers a search the full-text index refused or failed
// (searchindex.Dispose): a query that expands past the engine's term cap is
// the caller's to narrow (a 400 through respondSearchLimit, never a fallback
// that would run the same scan); an index that cannot answer (degraded) or a
// shape the index contract cannot express is served by the substring path,
// as a translation failure is, with a warning; anything else is a failure.
func (svc *AudiobookService) indexSearchFailed(ctx context.Context, query string, limit, offset int, restrictIDs []string, err error) ([]database.Book, int, error) {
	disp := searchindex.Dispose(err)
	switch {
	case disp == searchindex.Narrow:
		return nil, 0, fmt.Errorf("search: %w", err)
	case disp == searchindex.Fallback || errors.Is(err, searchindex.ErrNotExpressible):
		perUserSearchLog.Warn("search: the index cannot answer this search; falling back to substring SearchBooks: query=%q err=%s fallback=store.SearchBooks",
			logger.SanitizeLogValue(query), logger.SanitizeLogValue(err.Error()))
		if restrictIDs != nil {
			return svc.substringSearchWithin(query, restrictIDs)
		}
		books, sErr := svc.store.SearchBooks(query, limit, offset)
		return books, len(books), sErr
	}
	return nil, 0, fmt.Errorf("search index: %w", err)
}

// perUserSearchLog is the logger for the per-user state reads of a search. It goes
// through internal/logger so the user id and the error, which can carry a book id or
// text from the store, pass the log-injection barrier (see logger.SanitizeLogValue).
var perUserSearchLog = logger.New("audiobooks.search")

// perUserPointReadMax is the most candidate ids idsMatchingPerUser reads one state
// row at a time. Above it the viewer's rows are listed in one scan instead.
//
// The scan costs the viewer's whole row count whatever the candidate count; a point
// read costs a fixed few microseconds. Measured on a real Pebble store (2 niced
// cores, PR #4181 review): listing 1,000 rows took 1.6 ms, 20,000 rows 30 ms
// (7 MB) and 100,000 rows 186 ms (35 MB), while 50 point reads took 0.11 ms with a
// small store and 0.45 ms with a large one, that is 2 to 9 microseconds each. A
// narrow search (title:hush read_status:finished has one candidate) therefore should
// not pay 30 ms for 20,000 rows it will not look at. 256 point reads cost at most
// about 2.3 ms (9 microseconds each, the large-store figure), the same order as the
// scan at 1,000 rows (1.6 ms) and far below it at 20,000 (30 ms): so at or below 256
// ids the point reads are close to the cheaper choice for a small viewer and clearly
// the cheaper one for a viewer with thousands of rows, and the extra cost they can
// ever add is a millisecond or two. A broad scope (a system tag, an author, the whole
// library) is far above 256 and takes the one scan, which is what the bulk read was
// added for.
const perUserPointReadMax = 256

// idsMatchingPerUser keeps, in order, the ids whose per-user state for userID
// satisfies every filter. With perUserPointReadMax ids or fewer, or on a store that
// cannot list a viewer's rows, it reads one state row per id; with more, it reads the
// viewer's rows in ONE scan (database.UserBookStateLister, the capability the
// per-viewer collection evaluator reads through playlist.LoadViewerStates). A scan
// that fails falls back to the point reads for the same ids.
//
// A row that cannot be read or decoded is evaluated as the zero-value state (an
// unstarted book), with a warning: FAIL-OPEN (Decision 5). The collection evaluator
// is the opposite on purpose and fails closed (playlist.LoadViewerStates returns an
// error, the collection reads as members_unavailable). A collection is a saved
// definition other screens and the Audiobookshelf endpoints read as the truth about
// its members, so a list built on a row nobody could read is a wrong fact that stays
// until someone looks. A library search is an interactive filter the viewer reads at
// once and can change: failing it would break every per-user search that viewer runs
// until the row is repaired, while the damage of an unreadable row is one book
// judged as unstarted, and the warning names the book.
//
// The scan is all-or-nothing: one undecodable row fails it. The point reads it falls
// back to are affordable only for a bounded candidate list. At 2 to 9 microseconds a
// read, up to postFilterWindow() ids (10,000 by default, the cap on an unscoped
// search's candidates) is 20 to 90 ms, the order of a scan. A scoped search has no
// such cap (its window is every id of the scope), so 100,000 ids would be about 0.9 s
// of reads on every request, against 30 ms for a scan of 20,000 rows, for as long as
// one row stays undecodable. So the fallback runs only up to postFilterWindow() ids;
// above it the scan's error is returned (wrapping database.ErrUserBookStateUndecodable,
// which names the user and the book) and logged, never a wrong or partial answer. The
// alternative, skipping the bad row inside the scan, would change
// UserBookStateLister, whose contract (never skip a row) the collection evaluator
// depends on to fail closed.
//
// Only a request that has gone away is an error, and it is checked before the scan
// and between point reads, so a cancelled request stops reading.
func (svc *AudiobookService) idsMatchingPerUser(ctx context.Context, userID string, ids []string, filters []search.PerUserFilter, now time.Time) ([]string, error) {
	var rows map[string]*database.UserBookState
	bulk := false
	if len(ids) > perUserPointReadMax {
		if lister, ok := database.AsCapability[database.UserBookStateLister](svc.store); ok {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var err error
			rows, err = lister.ListUserBookStates(ctx, userID)
			if err != nil {
				if cerr := ctx.Err(); cerr != nil {
					return nil, cerr
				}
				if len(ids) > postFilterWindow() {
					// Too many ids to read one at a time on every request (see the
					// doc comment): answer the error, and say why.
					// err names the book when one row was undecodable.
					perUserSearchLog.Error("bulk per-user state read failed and the candidate list is too long to read one row per book: user_id=%s candidates=%d limit=%d err=%s",
						logger.SanitizeLogValue(userID), len(ids), postFilterWindow(), logger.SanitizeLogValue(err.Error()))
					return nil, fmt.Errorf("read the viewer's book states: %w", err)
				}
				// A cancelled request fails the scan too; the point-read loop below
				// returns the cancellation before it reads anything.
				perUserSearchLog.Warn("bulk per-user state read failed; reading one row per book: user_id=%s err=%s",
					logger.SanitizeLogValue(userID), logger.SanitizeLogValue(err.Error()))
			} else {
				bulk = true
			}
		}
	}
	kept := make([]string, 0, len(ids))
	for _, id := range ids {
		var state *database.UserBookState
		if bulk {
			state = rows[id]
		} else {
			if err := ctx.Err(); err != nil {
				return nil, err
			}
			var stateErr error
			state, stateErr = svc.store.GetUserBookState(userID, id)
			if stateErr != nil {
				slog.Warn("search: per-user state read failed; evaluating zero-value state",
					"book_id", id, "err", stateErr)
				state = nil
			}
		}
		if search.MatchPerUserFilters(state, filters, now) {
			kept = append(kept, id)
		}
	}
	return kept, nil
}

// searchTextFieldIsKnown says whether name is a field a search term can name: one the
// index holds, one the library filter layer knows, or one a /regex/ value is refused
// on (search.IsRegexField: tag, and any capitalisation).
func searchTextFieldIsKnown(name string) bool {
	return search.IsRegexField(name) || FieldIsKnown(name)
}

// SearchPerUserProblem reports why a search string's per-user terms (read_status,
// progress_pct, last_played) or tag: terms cannot be evaluated as written, or nil.
// (A tag: term is exact and top-level only; see search.SplitTagTerms. The name is
// the older, narrower one.) The library
// search applies them as one flat AND after the index answers, so an OR with a
// sibling or a negated group would be answered as an AND, and a value that is not
// a status, a number or a date (or a pattern) would match nothing, or, negated,
// every book. Each used to be answered silently; a collection or playlist refuses
// the same queries when they are saved (search.CheckPerUserTerms).
//
// It is the one check every entry to the search runs, the index path
// (searchWithBleve) and the two substring fallbacks that take over while the
// index is nil or rebuilding (which add substringFallbackProblem's shape refusal). A string with no field term at all is not a problem;
// one the DSL parser rejects is a problem only when it writes a per-user term
// (search.UnparsablePerUserQuery), and otherwise keeps the substring fallback.
func SearchPerUserProblem(q string) error {
	return searchPerUserProblem(q, false)
}

// substringFallbackProblem is SearchPerUserProblem for the two substring fallbacks.
// They have no index to evaluate a per-user term under an OR or a NOT over a group
// with, and never evaluate a per-user term at all, so they refuse that shape
// (search.CheckPerUserNeedsIndex) instead of answering it as plain text.
func substringFallbackProblem(q string) error {
	return searchPerUserProblem(q, true)
}

func searchPerUserProblem(q string, noIndex bool) error {
	if strings.TrimSpace(q) == "" || !strings.Contains(q, ":") {
		return nil
	}
	ast, err := search.ParseQuery(q)
	if err != nil {
		// Text the parser rejects takes a substring match, which shows nothing for a
		// regex or a listening-state term and says nothing. Refuse it when it writes
		// one: a /regex/ value first, since its own parentheses and pipes are what the
		// parser choked on.
		if rerr := search.UnparsableRegexQuery(q, err, searchTextFieldIsKnown); rerr != nil {
			return rerr
		}
		return search.UnparsablePerUserQuery(q, err)
	}
	if err := search.CheckQueryTerms(ast, time.Now()); err != nil {
		return err
	}
	if noIndex {
		return search.CheckPerUserNeedsIndex(ast)
	}
	return nil
}

// intersectSortedIDs returns the ids of a that are also in b, in a's order. It is
// how a tag: scope and a caller's own scope (author, series) are ANDed.
func intersectSortedIDs(a, b []string) []string {
	in := make(map[string]struct{}, len(b))
	for _, id := range b {
		in[id] = struct{}{}
	}
	out := make([]string, 0, min(len(a), len(b)))
	for _, id := range a {
		if _, ok := in[id]; ok {
			out = append(out, id)
		}
	}
	return out
}

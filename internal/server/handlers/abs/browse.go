// file: internal/server/handlers/abs/browse.go
// guid: 5e0b83c7-2a41-4d96-b7e8-1c53fd90a2b4

package abs

import (
	"cmp"
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode/utf8"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	"github.com/gin-gonic/gin"
	"golang.org/x/sync/errgroup"
)

// Phase 3 — library browse.
//
// Two rules apply to every handler in this file and both are load-bearing:
//
//   - NEVER answer a browse endpoint with a bare 200 and no body, and never with
//     HTML. A 200 carrying HTML passes the clients' status guard and then fails the
//     JSON cast (§1.7.3 item 11); an empty 200 is fatal for any typed endpoint
//     (§1.8.6). The SPA NoRoute catch-all is exactly how that happens by accident,
//     which is why every path is explicitly registered.
//   - A 404 means "we do not implement this". Absorb treats 404 as "unsupported,
//     degrade gracefully" at 7 endpoints (§1.7.3 item 10), so a misapplied 404
//     silently disables a working feature. Anything we DO implement answers 200 with
//     a valid (possibly empty) body — including the podcast probes.

// defaultPageLimit matches the page size the ABS web UI and both clients request.
const defaultPageLimit = 50

// maxPageLimit caps a client-supplied limit. The cap exists because every item on a
// page costs a file listing, a chapter read and two id mints; an unbounded limit
// would let one request fan out over the whole library.
const maxPageLimit = 250

// ── GET /api/libraries ──────────────────────────────────────────────────────

// libraryID is the single library this server exposes.
//
// It is the SAME value /login reports as userDefaultLibraryId. That is not a
// coincidence to be maintained by hand: §1.8.2 makes a null userDefaultLibraryId a
// hard login blocker for AudioBooth, and Absorb throws if the id it selects is not
// in this list — so both come from one config field.
func (h *Handler) libraryID() string { return h.cfg.DefaultLibraryID }

// folderID derives the library's single folder id from the library id.
//
// Deterministic rather than random so it survives a restart: clients cache
// folderId, and a value that changed on every boot would make every cached item look
// like it had moved. Built to the same 36-char canonical UUID shape as the library id
// (§1.7.1) by substituting a fixed marker into the last group.
func (h *Handler) folderID() string {
	id := h.libraryID()
	if len(id) != 36 {
		return id
	}
	return id[:24] + "f0lder00d1r"
}

func (h *Handler) libraryDTO() libraryDTO {
	created := msEpoch(h.now())
	return libraryDTO{
		CreatedAt:    created,
		DisplayOrder: 1,
		Folders: []libraryFolderDTO{{
			AddedAt:   created,
			FullPath:  h.coverRoot,
			ID:        h.folderID(),
			LibraryID: h.libraryID(),
		}},
		Icon:            "database",
		ID:              h.libraryID(),
		LastScan:        created,
		LastScanVersion: h.cfg.ServerVersion,
		LastUpdate:      created,
		// EXACTLY "book" or "podcast": AudioBooth decodes mediaType as a
		// non-tolerant enum (§1.8.5 item 9), so "audiobook" throws.
		MediaType: "book",
		Name:      h.libraryName,
		Provider:  "audible",
		Settings: librarySettingsDTO{
			CoverAspectRatio:            1,
			MarkAsFinishedTimeRemaining: 10,
			MetadataPrecedence: []string{
				"folderStructure", "audioMetatags", "nfoFile", "txtFiles", "opfFile", "absMetadata",
			},
		},
	}
}

// Libraries handles GET /api/libraries.
func (h *Handler) Libraries(c *gin.Context) {
	respondJSON(c, http.StatusOK, librariesResponse{Libraries: []libraryDTO{h.libraryDTO()}})
}

// Library handles GET /api/libraries/:libraryId.
//
// 🔴 ?include=filterdata WAS IGNORED. AudioBooth's FilterDataService fetches
// this route with include=filterdata and decodes Response{filterdata: FilterData}
// with `filterdata` REQUIRED. We answered the bare Library object, so the decode
// failed and every filter/lookup built from it (author and series name lookups)
// came up empty. Real ABS answers {filterdata, issues, numUserPlaylists, library}
// for this include; AudioBooth reads only filterdata, and `library` is kept so
// the envelope matches ABS for any client that reads it.
//
// The filterdata payload is the SAME cached document /filterdata serves, so the
// two routes cannot disagree. Without the include the bare Library object is
// returned unchanged: every other caller decodes it directly.
func (h *Handler) Library(c *gin.Context) {
	if !h.knownLibrary(c) {
		return
	}
	if !queryIncludes(c, "filterdata") {
		respondJSON(c, http.StatusOK, h.libraryDTO())
		return
	}
	fd := h.filterDataCached(c.Request.Context(), h.audienceOf(c))
	if fd == nil {
		// filterdata is REQUIRED by the client; an empty document decodes, a
		// null one fails the whole response.
		fd = emptyFilterData(msEpoch(h.now()))
	}
	respondJSON(c, http.StatusOK, libraryWithFilterDataResponse{
		Filterdata: fd,
		Issues:     fd.NumIssues,
		Library:    h.libraryDTO(),
	})
}

// queryIncludes reports whether the comma-separated ?include= list names part.
func queryIncludes(c *gin.Context, part string) bool {
	for p := range strings.SplitSeq(c.Query("include"), ",") {
		if strings.EqualFold(strings.TrimSpace(p), part) {
			return true
		}
	}
	return false
}

// knownLibrary rejects a request for a library we do not have. It writes the 404
// itself and reports false so callers can simply return.
func (h *Handler) knownLibrary(c *gin.Context) bool {
	if id := c.Param("libraryId"); id != "" && id != h.libraryID() {
		respondError(c, http.StatusNotFound, "library not found")
		return false
	}
	return true
}

// ── GET /api/libraries/:libraryId/items ─────────────────────────────────────

// pageParams is the parsed page/limit pair. Values are always sane: a garbage or
// negative limit falls back to the default rather than erroring, because a 4xx here
// reads to Absorb as "endpoint unsupported" and disables browsing entirely.
type pageParams struct {
	Page   int
	Limit  int
	Offset int
}

func parsePageParams(c *gin.Context) pageParams {
	limit := defaultPageLimit
	if raw := strings.TrimSpace(c.Query("limit")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			limit = n
		}
	}
	if limit > maxPageLimit {
		limit = maxPageLimit
	}
	page := 0
	if raw := strings.TrimSpace(c.Query("page")); raw != "" {
		if n, err := strconv.Atoi(raw); err == nil && n > 0 {
			page = n
		}
	}
	return pageParams{Page: page, Limit: limit, Offset: page * limit}
}

// absItemsCountTTL bounds how long the filtered item count is served from cache.
//
// Short on purpose. The count is cosmetic — it drives the client's "is there another
// page" decision — so a value a minute stale costs nothing, while recomputing it per
// request costs a full-library scan. Mirrors primaryCountCacheTTL rather than
// inventing a second caching style.
const absItemsCountTTL = 60 * time.Second

// absItemFilter builds the filter that defines WHAT THE LIBRARY IS on this surface.
//
// 🔴 Without it the app showed 44,888 items where the owner has ~16,000. The app's own
// counts cache reports total_books=44888, organized_books=16491,
// unorganized_books=23928 — the extra 28k are raw imports and iTunes-tree copies, plus
// alternate versions of books already present.
//
//   - IsPrimaryVersion collapses alternate versions to a single entry.
//   - LibraryState "organized" is a STATE test, not a location test: it keeps a row
//     only when its library_state is exactly "organized", wherever its file lives,
//     and drops every other row (imported, suspicious, organized_source, and a row
//     with no state at all). A book added by import/file that was never organized
//     is dropped by it however good its metadata. The library stats'
//     organized_books (LibraryStats.OrganizedBooks) is a DIFFERENT number and is
//     not expected to equal this surface's count: stats asks whether a primary
//     book's path is under rootDir, whatever its state, and counts quarantined
//     books. Nothing compares the two;
//     store.TestOrganizedCount_StatsAndABSDefinitionsDiffer pins the difference.
//   - ExcludeQuarantined: a quarantined file cannot be played, so listing it only
//     produces a failed playback attempt.
//
// Sorting is honoured here too. The client always sends sort=media.metadata.title and
// we previously IGNORED it, so the library was never actually title-sorted. SortBy
// "title" is backed by a sorted radix index — O(offset+limit), not a full sort.
//
// The three row predicates come from database.ABSLibraryFilter so that
// maintenance ops repairing "books ABS lists" select exactly this set.
//
// aud narrows the set to the books the caller may see (internal/audience).
// Every list, count, cache and search on this surface starts here, so the
// audience reaches all of them through the one filter.
func absItemFilterBase(aud audience.Audience) database.BookSummaryFilter {
	f := aud.Apply(database.ABSLibraryFilter())
	f.SortAscending = true
	return f
}

// absSortFields maps the dotted sort keys Audiobookshelf clients send to the
// store's sort field names.
//
// The previous implementation was a single substring test for "title", so
// EVERY other sort the client offered -- year, author, narrator, added date,
// duration, size -- left SortBy empty. An empty SortBy does not error: it
// falls through memdb_summaries.go's switch to the IsPrimaryVersion index,
// which iterates in book-ID order. The client asked for a sort, got 200 OK,
// got the right rows, and got them in an arbitrary order with nothing
// anywhere reporting a problem.
//
// Keys are matched on the last dotted segment, case-insensitively, so both
// `media.metadata.publishedYear` and a bare `publishedYear` resolve.
//
// authorNameLF is NOT here: it mapped to "author" until 2026-09-19, which sorts
// first-name-first, so "Last, First" returned the authorName order. It and the
// other non-Book-field sorts (progress x3, random) are ordered by the handler;
// see absHandlerSort in browse_client_sort.go.
//
// birthtimeMs and mtimeMs map to created_at and updated_at, and addedAt to
// added_at (Book.EffectiveAddedAt), because those are the values minifiedItem
// emits for an item's birthtimeMs, mtimeMs and addedAt (mapper.go), so the
// order agrees with what the client displays.
// Book.LastScanMtime is a truer file mtime, but sorting by it would disagree
// with the emitted mtimeMs and it has no store comparator.
var absSortFields = map[string]string{
	"title":               "title",
	"titleignorearticles": "title",
	"publishedyear":       "year",
	"authorname":          "author",
	"birthtimems":         "created_at",
	"mtimems":             "updated_at",
	"narratorname":        "narrator",
	"seriesname":          "series",
	"addedat":             "added_at",
	"updatedat":           "updated_at",
	"duration":            "duration",
	"size":                "file_size",
}

// absSortField resolves an ABS sort query parameter to a store sort field.
// Returns "" when the key is unrecognised.
func absSortField(sort string) string {
	sort = strings.TrimSpace(strings.ToLower(sort))
	if sort == "" {
		return ""
	}
	if i := strings.LastIndex(sort, "."); i >= 0 {
		sort = sort[i+1:]
	}
	return absSortFields[sort]
}

func absItemFilter(c *gin.Context, aud audience.Audience) database.BookSummaryFilter {
	f := absItemFilterBase(aud)
	f.SortAscending = c.Query("desc") != "1"
	// A mapped field is ORDERED whether or not its memdb sort index is enabled:
	// without an index the store materialises the match set and sorts it before
	// paginating. The index is a speed choice now, not a correctness one.
	//
	// This note said the opposite until 2026-08-25 -- that an unindexed field
	// "falls back to unordered iteration" -- and it was true when written. It
	// stopped being true without anything here changing, which is the reason
	// the store-side default no longer has to list every field this map can
	// produce. See config.EnabledSortIndexes.
	f.SortBy = absSortField(c.Query("sort"))
	warnUnindexedSort(f.SortBy, c.Query("sort"))
	warnUnsupportedSort(f.SortBy, c.Query("sort"))
	return f
}

// absUnindexedSortWarned rate-limits the warning below to once per field per
// process, so a client polling the library cannot flood the log.
var absUnindexedSortWarned sync.Map

// warnUnindexedSort reports a sort the store must materialise rather than
// stream from an index. It is a COST warning, not a correctness one.
//
// It used to say the results would be unordered, and that was true when
// written: without an index the store iterated in whatever order it walked.
// The store now materialises the match set and sorts it before paginating, so
// an unindexed sort is correct and merely more expensive.
//
// The old remediation -- "add it to enabled_sort_indexes" -- was worse than
// useless for a while: for year and bitrate, enabling the index moved the
// request onto a branch that re-sorted the store's ordered page into insertion
// order, so following the advice broke the sort it was meant to fix. That is
// fixed, but do not restore the old wording: a message that names a symptom
// the code no longer has sends operators to change config for no reason.
func warnUnindexedSort(field, raw string) {
	if field == "" || field == "title" || database.CanPushDownSort(field) {
		return
	}
	if _, seen := absUnindexedSortWarned.LoadOrStore(field, true); seen {
		return
	}
	slog.Warn("abs: sort has no memdb index; the store must materialise the match set to order it (results are correct, but this costs more per request)",
		"sort_param", logger.SanitizeLogValue(absTruncateForLog(raw, absSortRawLogMax)),
		"sort_field", field,
		"remediation", "ONLY if this sort is hot enough to justify the index's memory and insert-throughput cost: add it to enabled_sort_indexes in the config file (or the space-separated ENABLED_SORT_INDEXES environment variable) and restart; the setting is boot-only and PUT /api/v1/config refuses it")
}

// absUnsupportedSortLastWarn holds the unix second at which this warning last
// fired, and is the entire rate limiter.
//
// 🚨 It deliberately remembers NOTHING about the value the client sent. The
// first version keyed a sync.Map on the raw query parameter and capped the
// number of distinct keys at 64. The cap hid three separate defects rather
// than fixing any of them:
//
//   - It bounded key COUNT, not bytes. The key was the UNTRUNCATED raw
//     parameter and MaxHeaderBytes is 1 MB, so 64 keys could retain ~64 MB for
//     the life of the process. Truncating only the log line did nothing for
//     the map.
//   - Check-then-act. Load, then LoadOrStore, then Add let concurrent callers
//     all pass the gate before any increment landed: a burst of 5,000 measured
//     961 keys held against a cap of 64.
//   - Worst, it could be SILENCED. 64 distinct junk spellings -- or a client
//     that appends a cache-buster -- permanently exhausted the cap, after
//     which every genuine future gap was answered in exactly the silence this
//     warning exists to end.
//
// A time limiter has no key to poison, no cap to exhaust, and O(1) memory
// whatever the client sends. It cannot be permanently silenced: the next
// window always reopens.
//
// On severity: the earlier fix called this an UNAUTHENTICATED DoS. That was
// wrong. handler.go registers this route behind ABSRequireAuth, and the
// surface is Cloudflare-Access-authenticated at the edge as well. The bug was
// real -- any authenticated client, or a leaked token, reached it -- but do
// not restate the unauthenticated claim; it is false in both files that
// carried it.
var absUnsupportedSortLastWarn atomic.Int64

// absUnsupportedSortWarnEvery is the minimum gap in seconds between two of
// these warnings. A gap in sort coverage is a standing condition, not an
// event: once a minute is ample to notice it, and it bounds the log whatever
// a client does.
const absUnsupportedSortWarnEvery = 60

// absSortRawLogMax bounds what reaches a log line. Both sort warnings echo the
// client's raw parameter back, so this is the one place a 1 MB query string
// could bloat the log.
const absSortRawLogMax = 64

// warnUnsupportedSort reports a sort the client asked for that this server has
// no field for at all.
//
// absSortField returns "" for anything not in absSortFields, and "" means "no
// ordering requested" everywhere downstream -- so the request is answered in
// the store's default order, with a 200 and, until this existed, complete
// silence. warnUnindexedSort cannot cover it: its first line returns early on
// field == "", so the case it most needed to report was the one case it
// skipped.
//
// Every sort in AudioBooth's book menu now resolves: the store-backed keys via
// absSortFields (birthtimeMs and mtimeMs since 2026-09-19), and authorNameLF,
// the three progress keys and random via absHandlerSort, which this skips. So
// this now fires only for a key no known client sends -- which is exactly what
// it should report.
func warnUnsupportedSort(field, raw string) {
	if field != "" || strings.TrimSpace(raw) == "" || absHandlerSort(raw) != "" {
		return
	}
	// The zero value means "never warned": now-0 is ~1.7e9, far past the
	// window, so the first call always fires. A backwards wall-clock step
	// makes this negative and silences the warning until the clock catches
	// up -- an acceptable trade for a log limiter, and not worth a monotonic
	// redesign.
	now := time.Now().Unix()
	last := absUnsupportedSortLastWarn.Load()
	if now-last < absUnsupportedSortWarnEvery {
		return
	}
	// Exactly one concurrent caller wins the window and the losers return.
	// This is precisely what the old Load/LoadOrStore/Add sequence failed to
	// do: there, every caller that passed the first gate went on to log.
	if !absUnsupportedSortLastWarn.CompareAndSwap(last, now) {
		return
	}
	slog.Warn("abs: client requested a sort this server has no field for; the page is returned in the store's default order",
		"sort_param", logger.SanitizeLogValue(absTruncateForLog(raw, absSortRawLogMax)),
		"supported", absSupportedSortParams(),
		"remediation", "none available to an operator -- this needs a mapping in absSortFields, or a field that does not exist yet")
}

// absTruncateForLog bounds a client-supplied string before it reaches a log
// line, marking it when it has been cut so a reader does not mistake the
// truncation for the value the client actually sent.
func absTruncateForLog(s string, max int) string {
	if len(s) <= max {
		return s
	}
	// Cutting at a byte offset can land inside a multi-byte rune, which puts
	// invalid UTF-8 into the log stream -- a slog JSON handler silently
	// rewrites it to U+FFFD, so the corruption is not even visible downstream.
	// Back off to the last whole rune.
	cut := max
	for cut > 0 && !utf8.RuneStart(s[cut]) {
		cut--
	}
	return s[:cut] + "…(truncated)"
}

// absSupportedSortParams lists the sort parameters absSortFields recognises,
// so the warning names the alternatives instead of only the failure.
func absSupportedSortParams() []string {
	out := make([]string, 0, len(absSortFields))
	for k := range absSortFields {
		out = append(out, k)
	}
	sort.Strings(out)
	return out
}

// countItems returns the filtered item count, cached for absItemsCountTTL.
//
// Keyed by the filter's identity so a differently-filtered request cannot be served
// another filter's number — today only the sort varies (which does not change the
// count), but keying it now means a future filter cannot silently reuse a stale total.
func (h *Handler) countItems(f database.BookSummaryFilter) (int, error) {
	// The epoch keeps a count started before a hide from answering after it.
	key := itemsCountKey(f) + "|" + strconv.FormatUint(h.audienceEpoch.Load(), 10)
	now := h.now()

	h.itemsCountMu.Lock()
	if entry, ok := h.itemsCount[key]; ok && now.Sub(entry.at) < absItemsCountTTL {
		h.itemsCountMu.Unlock()
		return entry.count, nil
	}
	h.itemsCountMu.Unlock()

	// Computed OUTSIDE the lock: this is a full-library scan and holding the mutex
	// across it would serialize every concurrent request behind one scan — turning a
	// slow endpoint into a stalled one.
	count, err := h.library.CountBookSummariesFiltered(f)
	if err != nil {
		return 0, err
	}

	h.itemsCountMu.Lock()
	h.itemsCount[key] = itemsCountEntry{count: count, at: now}
	h.itemsCountMu.Unlock()
	return count, nil
}

// itemsCountKey identifies a filter for caching. Sort fields are deliberately
// EXCLUDED — ordering cannot change how many rows match, and including them would
// multiply the cache entries (and the scans) by the number of sort orders.
func itemsCountKey(f database.BookSummaryFilter) string {
	primary := "any"
	if f.IsPrimaryVersion != nil {
		primary = strconv.FormatBool(*f.IsPrimaryVersion)
	}
	return primary + "|" + f.LibraryState + "|" + strconv.FormatBool(f.ExcludeQuarantined) +
		"|" + strconv.FormatBool(f.ExcludeHiddenFromOthers) + "|" + strconv.FormatBool(f.ExcludeExplicit) + "|" + f.SharedWithViewer
}

// requestsPodcasts reports whether the caller is probing for podcast content.
//
// We hold no podcasts, so the correct answer is a well-formed EMPTY page: a 404 or a
// 4xx would be read as "this endpoint is unsupported" and could disable the item list
// altogether for a client that probes before it filters.
func requestsPodcasts(c *gin.Context) bool {
	return strings.EqualFold(strings.TrimSpace(c.Query("mediaType")), "podcast")
}

// LibraryItems handles GET /api/libraries/:libraryId/items.
func (h *Handler) LibraryItems(c *gin.Context) {
	if !h.knownLibrary(c) {
		return
	}
	p := parsePageParams(c)

	resp := itemsPageResponse{
		// Echoed as asked, like real ABS's payload.collapseseries, including on a
		// series filter where the collapse itself is not applied.
		CollapseSeries: wantsCollapseSeries(c),
		Include:        strings.TrimSpace(c.Query("include")),
		Limit:          p.Limit,
		MediaType:      "book",
		Offset:         p.Offset,
		Page:           p.Page,
		// Never nil: a null results array fails the decode.
		Results: []any{},
		Total:   0,
	}

	if requestsPodcasts(c) {
		resp.MediaType = "podcast"
		respondJSON(c, http.StatusOK, resp)
		return
	}

	// 🔴 THE ?filter= PARAMETER WAS READ BY NOTHING, so every drill-down returned
	// THE WHOLE LIBRARY.
	//
	// Proven on production 2026-08-13 with three requests to /items differing only
	// in the filter: no filter, a real series, and a DELIBERATELY FABRICATED series
	// id. All three answered total=34280 with the same first title. A filter naming
	// a series that cannot exist returning the entire library is only explicable by
	// the parameter never being read — which is why the fabricated id was worth
	// sending: a real id returning everything could be excused as an over-broad
	// match, a fake one cannot.
	//
	// That is the reported "shows random books for every series, and the books it
	// shows are random too": opening a series asks for its items, gets all 34,280,
	// and renders the first page under that series' name.
	//
	// FORMAT, CONFIRMED BY OBSERVATION rather than inferred. The server's own logs
	// carry a real request from the app:
	//
	//	GET /api/libraries/<id>/items?filter=series.MTQ3OTI0&page=0&limit=100
	//
	// MTQ3OTI0 is base64 "147924", the series id of 'Salem's Lot in the live series
	// list. So the shape is <group>.<base64(value)>. No fixture shows this — zero of
	// the 28 captures carry a filter — so the log was the only oracle available.
	if raw := strings.TrimSpace(c.Query("filter")); raw != "" {
		h.filteredItems(c, raw, p, &resp)
		return
	}

	// collapseseries=1 (AudioBooth's "Collapse series") needs the whole ordered
	// set before it can page, so it takes its own path; see collapse_series.go.
	if wantsCollapseSeries(c) {
		h.collapsedLibraryItems(c, p, &resp)
		return
	}

	// Sorts that are not Book fields (progress, random, authorNameLF) are ordered
	// here over the whole visible set. This is the unfiltered /items path only;
	// the ?filter= drill-down above has its own sort handling.
	if key := absHandlerSort(c.Query("sort")); key != "" {
		h.clientSortedItems(c, key, p, &resp)
		return
	}

	filter := absItemFilter(c, h.audienceOf(c))

	// 🔴 The FILTERED count, not CountAllBooks.
	//
	// Two separate reasons, and both bit us:
	//
	//  1. Correctness. CountAllBooks counts every row — 44,888 — while this endpoint
	//     now serves only primary+organized items (16,491). Reporting the unfiltered
	//     total makes the client page past the end into empty results forever.
	//  2. Cost. CountAllBooks iterates every book: key AND json.Unmarshals every book
	//     purely to count them (pebble_store.go:2509). That is a full 44,888-book
	//     decode on EVERY request, and it is why latency was a flat ~2s regardless of
	//     which page was asked for. Same hotspot class as CountPrimaryBooks, fixed in
	//     PR #2021.
	total, err := h.countItems(filter)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not count library items")
		return
	}
	resp.Total = total

	summaries, err := h.library.GetAllBookSummariesFiltered(p.Limit, p.Offset, filter)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not list library items")
		return
	}
	ids := make([]string, 0, len(summaries))
	for i := range summaries {
		ids = append(ids, summaries[i].ID)
	}
	books, err := h.library.GetBooksByIDs(ids)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not load library items")
		return
	}

	views, err := h.loadItemViews(c.Request.Context(), books)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not build library items")
		return
	}
	for i := range views {
		resp.Results = append(resp.Results, h.minifiedItem(&views[i]))
	}
	respondJSON(c, http.StatusOK, resp)
}

// RecentEpisodes handles GET /api/libraries/:libraryId/recent-episodes — the podcast
// stub. The wrapper key is required (§1.8.6) and an empty array is the honest answer.
func (h *Handler) RecentEpisodes(c *gin.Context) {
	if !h.knownLibrary(c) {
		return
	}
	respondJSON(c, http.StatusOK, episodesResponse{Episodes: []any{}})
}

// ── GET /api/libraries/:libraryId/personalized ──────────────────────────────

// personalizedShelfSize caps each shelf. Shelves are decoration; there is no reason
// for one to page the library.
const personalizedShelfSize = 10

// Personalized handles GET /api/libraries/:libraryId/personalized.
//
// The body is a BARE ARRAY of shelves. §1.8.6 is explicit: this endpoint decodes as
// an array, and an object there throws.
//
// 🔴 EACH SHELF IS CHOSEN FROM ITS OWN WHOLE SOURCE, NEVER FROM A SHARED WINDOW.
// Until 2026-10-10 all three book shelves were cut from ONE window: the first 20
// rows of GetAllBookSummaries in storage order (book-id order, i.e. the OLDEST
// books, with no visibility filter), which was then sorted by date added. So:
//
//   - "Recently Added" was the newest of the twenty oldest rows. On prod it showed
//     books added in April while a book imported and organized that evening never
//     appeared — the owner's "having to hunt for stuff".
//   - "Continue Listening" only ever considered those same twenty rows, so a book
//     the user was halfway through was on it only if it happened to be one of the
//     library's twenty oldest. On prod the shelf was absent entirely.
//
// Sorting a window afterwards yields a convincingly ordered shelf of the wrong
// books — the same failure memdb_summaries.go documents for paginated sorts.
func (h *Handler) Personalized(c *gin.Context) {
	if !h.knownLibrary(c) {
		return
	}
	user, ok := servermiddleware.CurrentUser(c)
	if !ok || user == nil {
		respondError(c, http.StatusUnauthorized, "authentication required")
		return
	}

	// Continue Listening is the shelf the whole mission turns on, so it is driven by
	// the user's stored progress records rather than by any slice of the library.
	aud := h.audienceOf(c)
	continueIDs, continueBooks, err := h.continueListeningIDs(user.ID, aud)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not build home shelves")
		return
	}
	recentIDs, err := h.recentlyAddedIDs(aud)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not build home shelves")
		return
	}
	discoverIDs, err := h.discoverIDs(continueIDs, aud)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not build home shelves")
		return
	}

	// One load for every shelf: a book on two shelves is read and rendered once.
	// Continue Listening already loaded its books to test their visibility, so
	// only the ids no shelf has loaded yet are read from the store.
	seen := map[string]struct{}{}
	books := make([]database.Book, 0, len(continueBooks)+2*personalizedShelfSize)
	for i := range continueBooks {
		seen[continueBooks[i].ID] = struct{}{}
		books = append(books, continueBooks[i])
	}
	var missing []string
	for _, shelf := range [][]string{recentIDs, discoverIDs} {
		for _, id := range shelf {
			if _, dup := seen[id]; !dup {
				seen[id] = struct{}{}
				missing = append(missing, id)
			}
		}
	}
	rendered := map[string]any{}
	if len(missing) > 0 {
		more, err := h.library.GetBooksByIDs(missing)
		if err != nil {
			respondError(c, http.StatusInternalServerError, "could not build home shelves")
			return
		}
		books = append(books, more...)
	}
	if len(books) > 0 {
		views, err := h.loadItemViews(c.Request.Context(), books)
		if err != nil {
			respondError(c, http.StatusInternalServerError, "could not build home shelves")
			return
		}
		for i := range views {
			rendered[views[i].Book.ID] = h.minifiedItem(&views[i])
		}
	}
	// GetBooksByIDs makes no ordering promise, so each shelf is rendered in its
	// own id order rather than in the order the store returned the books.
	entities := func(ids []string) []any {
		out := make([]any, 0, len(ids))
		for _, id := range ids {
			if item, ok := rendered[id]; ok {
				out = append(out, item)
			}
		}
		return out
	}

	// Newest Authors is read from the contributor index, which chose it when it
	// was built (newestAuthorsOf): no library scan and no sort per request.
	idx, err := h.contributorsCached(c.Request.Context(), aud)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not build home shelves")
		return
	}
	newestAuthors := make([]any, 0, len(idx.newestAuthors))
	for i := range idx.newestAuthors {
		newestAuthors = append(newestAuthors, idx.newestAuthors[i])
	}

	shelves := []shelfDTO{}
	addShelf := func(id, label, key, kind string, entities []any) {
		if len(entities) == 0 {
			// An empty shelf is omitted rather than emitted: real ABS omits them, and
			// a client rendering an empty carousel looks broken.
			return
		}
		if len(entities) > personalizedShelfSize {
			entities = entities[:personalizedShelfSize]
		}
		shelves = append(shelves, shelfDTO{
			Entities: entities, ID: id, Label: label, LabelStringKey: key,
			Total: len(entities), Type: kind,
		})
	}
	addShelf("continue-listening", "Continue Listening", "LabelContinueListening", "book", entities(continueIDs))
	addShelf("recently-added", "Recently Added", "LabelRecentlyAdded", "book", entities(recentIDs))
	addShelf("discover", "Discover", "LabelDiscover", "book", entities(discoverIDs))
	addShelf("newest-authors", "Newest Authors", "LabelNewestAuthors", "authors", newestAuthors)

	respondJSON(c, http.StatusOK, shelves)
}

// recentlyAddedIDs returns the newest visible books by date added, newest first,
// chosen from the WHOLE visible library.
//
// It is the same store query as the Library tab's sort=addedAt&desc=1
// (absSortFields maps addedAt to added_at): absItemFilterBase's visibility
// predicate, ordered by Book.EffectiveAddedAt over the full match set before
// the page is cut. EffectiveAddedAt is also exactly what an item emits as
// addedAt (mapper.go), so the shelf's order agrees with the dates the client
// shows.
//
// EffectiveAddedAt is when the user added the book: Book.AddedAt when the row
// carries one, else Book.CreatedAt. An import's row is stamped when it is
// imported and an in-place or move organize keeps that row. The copy-organize
// path creates a NEW primary row, stamped at organize time, and carries the
// source row's added time in AddedAt. Until 2026-12-02 this read CreatedAt, so
// an organize batch of books added months ago took over the shelf (an organize
// batch on 2026-12-01 put eight chapter-fragment rows on it). A book imported
// and organized a minute ago still lands at the top: its source was added a
// minute ago.
//
// Rows with no date at all are excluded IN THE STORE QUERY: compareSortInts puts
// a missing value after every present one ascending, so a DESCENDING walk serves
// them first, and a shelf headed by books with no date would hide the new ones
// again. Filtering with Filter.Predicate (applied before the page is cut, in the
// memdb path and in the Pebble fallback alike) keeps this to ONE store call
// whatever the number of undated rows; skipping them after the fact would need a
// full materialise-and-sort of the visible set per page of undated rows.
func (h *Handler) recentlyAddedIDs(aud audience.Audience) ([]string, error) {
	f := absItemFilterBase(aud)
	f.SortBy = "added_at"
	f.SortAscending = false
	f.Predicate = func(b *database.Book) bool {
		return b.EffectiveAddedAt() != nil
	}
	page, err := h.library.GetAllBookSummariesFiltered(personalizedShelfSize, 0, f)
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, len(page))
	for i := range page {
		if page[i].ID != "" {
			out = append(out, page[i].ID)
		}
	}
	return out, nil
}

// discoverIDs fills the Discover shelf from the visible library in the store's
// default order, skipping books already on Continue Listening. Same order the
// shelf had before 2026-10-10, but drawn from the visible set rather than from
// every stored row.
func (h *Handler) discoverIDs(continueIDs []string, aud audience.Audience) ([]string, error) {
	skip := make(map[string]struct{}, len(continueIDs))
	for _, id := range continueIDs {
		skip[id] = struct{}{}
	}
	page, err := h.library.GetAllBookSummariesFiltered(personalizedShelfSize+len(continueIDs), 0, absItemFilterBase(aud))
	if err != nil {
		return nil, err
	}
	out := make([]string, 0, personalizedShelfSize)
	for i := range page {
		if _, onShelf := skip[page[i].ID]; onShelf || page[i].ID == "" {
			continue
		}
		out = append(out, page[i].ID)
		if len(out) == personalizedShelfSize {
			break
		}
	}
	return out, nil
}

// continueListeningIDs returns the user's in-progress visible books, most
// recently listened first, at most personalizedShelfSize of them.
//
// Source: UserDataProvider.MediaProgress, the ONE user-keyed prefix scan over the
// stored positions that /api/me also serves — so the shelf costs the user's
// progress rows (tens to hundreds), never a library scan. A book is on the shelf
// when its row is started and not finished (ABS's "in-progress", the same rule as
// the progress filter) and the user has not hidden it with "remove from Continue
// Listening". Order is the row's lastUpdate, the same value the progress sort uses.
//
// Merge losers: a position stored under a book later merged away renders under
// the loser's sync id, which redirects to the survivor. The row is shelved under
// the LIVE book, unless the live book has a progress row of its own — then that
// row decides, exactly as ClientMediaProgress drops the stale row.
//
// Visibility: only books the rest of the ABS surface lists are shelved, tested
// with the same predicate (absItemFilterBase) on just the candidate rows.
//
// FAILS OPEN, logged: this shelf is decoration and feeds no client sync, and
// failing the home screen (or hiding every other book) over it would be worse.
// The rows come from MediaProgressDisplay, so a book whose row cannot be rendered
// is skipped and the rest stay; an item id that cannot be resolved skips just that
// row; only an unreadable progress list omits the whole shelf. /api/me keeps the
// all-or-nothing MediaProgress, where a short list deletes client progress. A
// book-load error is still a 5xx, as for the other shelves.
//
// The loaded books are returned with the ids so the caller does not read them a
// second time to render the shelf.
func (h *Handler) continueListeningIDs(userID string, aud audience.Audience) ([]string, []database.Book, error) {
	if h.userData == nil {
		return nil, nil, nil
	}
	raw, err := h.userData.MediaProgressDisplay(userID)
	if err != nil {
		progressLog.Warn("abs: continue-listening shelf: user progress unavailable, omitting the shelf: user_id=%s: %v",
			logger.SanitizeLogValue(userID), err)
		return nil, nil, nil
	}
	rows := make([]progressFilterRow, 0, len(raw))
	ownRow := map[string]struct{}{}
	for _, r := range raw {
		row, ok := decodeProgressRow(r)
		if !ok {
			continue
		}
		rows = append(rows, row)
		if row.storedBookID != "" {
			ownRow[row.storedBookID] = struct{}{}
		}
	}

	lastUpdate := map[string]int64{}
	for _, row := range rows {
		if !row.started() || row.HideFromContinueListening {
			continue
		}
		liveID, rerr := h.bookIDForSyncID(row.LibraryItemID)
		if rerr != nil {
			progressLog.Warn("abs: continue-listening shelf: could not resolve an item id, skipping that row: user_id=%s id=%s: %v",
				logger.SanitizeLogValue(userID), logger.SanitizeLogValue(row.LibraryItemID), rerr)
			continue
		}
		if liveID == "" {
			continue
		}
		stale := row.storedBookID != "" && row.storedBookID != liveID
		if _, liveHasRow := ownRow[liveID]; stale && liveHasRow {
			continue
		}
		if prev, seen := lastUpdate[liveID]; !seen || row.LastUpdate > prev {
			lastUpdate[liveID] = row.LastUpdate
		}
	}
	if len(lastUpdate) == 0 {
		return nil, nil, nil
	}

	ids := make([]string, 0, len(lastUpdate))
	for id := range lastUpdate {
		ids = append(ids, id)
	}
	loaded, err := h.library.GetBooksByIDs(ids)
	if err != nil {
		return nil, nil, err
	}
	visible := absItemFilterBase(aud)
	out := make([]string, 0, len(loaded))
	books := make([]database.Book, 0, len(loaded))
	for i := range loaded {
		if visible.Matches(&loaded[i]) {
			out = append(out, loaded[i].ID)
			books = append(books, loaded[i])
		}
	}
	// Newest listen first; the id breaks ties so the shelf is stable across
	// refreshes rather than following map iteration order.
	sort.Slice(out, func(a, b int) bool {
		if lastUpdate[out[a]] != lastUpdate[out[b]] {
			return lastUpdate[out[a]] > lastUpdate[out[b]]
		}
		return out[a] < out[b]
	})
	if len(out) > personalizedShelfSize {
		out = out[:personalizedShelfSize]
	}
	// Hand back only the books on the shelf, not every visible candidate.
	onShelf := make(map[string]struct{}, len(out))
	for _, id := range out {
		onShelf[id] = struct{}{}
	}
	books = slices.DeleteFunc(books, func(b database.Book) bool {
		_, keep := onShelf[b.ID]
		return !keep
	})
	return out, books, nil
}

// ── /series, /authors, /narrators ───────────────────────────────────────────

// LibrarySeries handles GET /api/libraries/:libraryId/series.
func (h *Handler) LibrarySeries(c *gin.Context) {
	if !h.knownLibrary(c) {
		return
	}
	series, err := h.library.GetAllSeries()
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not list series")
		return
	}
	counts, err := h.library.GetAllSeriesBookCounts()
	if err != nil {
		// A missing count is not worth failing the page over; report 0 books rather
		// than 500 the whole series list.
		slog.Warn("abs: series book counts unavailable, reporting 0 for all series", "err", err)
		counts = map[int]int{}
	}

	// 🔴 books AND totalDuration WERE HARDCODED EMPTY, on every series, forever.
	// Measured on production 2026-08-13 before this fix: books == [] on 14,625 of
	// 14,625 series and totalDuration == 0 on 14,625 of 14,625, while numBooks was
	// correctly populated on 14,295 of them. The app therefore showed a series
	// insisting it held no books while displaying a book count.
	//
	// ⚠️ CORRECTED 2026-08-13: this note previously finished "and the books it did
	// render came from the client filling an empty list from elsewhere". That was
	// speculation and it was wrong. The books the app rendered came from
	// /api/libraries/:id/items, which accepted a `filter` parameter and read it with
	// nothing — so a request for one series returned an arbitrary page of the whole
	// library. Fixed separately; see absFilterGroup/filteredItems below.
	bySeries, berr := h.seriesBooksCached(h.audienceOf(c))
	if berr != nil {
		// Same rule as the counts above: a series page missing its book lists is
		// worth serving; a 500 is not. But it must be VISIBLE — this is exactly the
		// silent-empty that hid the bug for so long.
		logger.WarnCtx(c.Request.Context(), "abs: series books unavailable, listing series without their books", "err", berr)
		bySeries = map[int]seriesBooksBuilt{}
	}
	series = h.seriesWithBooks(h.audienceOf(c), series, bySeries, berr)

	// ORDER FIRST, THEN SLICE. GetAllSeries makes no ordering promise, and paginating
	// an unstable order lets pages overlap and skip — the client would see some series
	// twice and others never. Every order sortSeries produces except `random`
	// falls back to nameIgnorePrefix then id, which is total (ids are unique), so
	// the pages partition the set exactly. `random` reshuffles per request, so its
	// pages do not -- the same trade real ABS makes.
	//
	// AudioBooth sends seven SortBy keys here (name, numBooks, addedAt,
	// lastBookAdded, lastBookUpdated, totalDuration, random). This comment used to
	// say name was the only sort the app sends; the other six all came back in
	// name order. An unrecognised key still keeps name order rather than erroring.
	// 🔴 ?filter= WAS NEVER READ HERE (item-6 B2, 2026-09-19): the app sends it
	// from SeriesPageModel, and the filtered response was byte-identical to the
	// unfiltered one. Upstream ABS filters the series tab by the SAME
	// <group>.<base64> tokens as /items, keeping every series that holds at least
	// one matching book. Same resolver as /items, and the same fail-empty rule for
	// anything unresolvable — the whole series list under a filter's name would be
	// a wrong answer that looks like a right one.
	if raw := strings.TrimSpace(c.Query("filter")); raw != "" {
		kept, ok := h.filterSeries(c, raw, series, bySeries)
		if !ok {
			return
		}
		series = kept
	}

	sortSeries(series, c.Query("sort"), c.Query("desc") == "1" || c.Query("sortDesc") == "1", bySeries)

	// 🔴 page/limit/sort WERE ACCEPTED AND IGNORED. Confirmed against production
	// 2026-08-13: limit=100 and limit=500 both returned all 14,625 series, and the
	// app's own `limit=50&page=2&sort=name` got page 0, unsorted, every time.
	//
	// This is not cosmetic any more. Populating `books` above takes the unpaginated
	// response from 3.36 MB to roughly 10.8 MB (31,139 book rows), which is not a
	// thing to hand a phone that asked for 50.
	//
	// A limit of 0 or an absent limit still returns everything, deliberately: every
	// observed app request carries an explicit limit, so this keeps every other
	// caller byte-identical instead of imposing a default page size nobody asked for.
	total := len(series)
	limit := queryInt(c, "limit", 0)
	page := queryInt(c, "page", 0)
	if limit > 0 {
		start := min(page*limit, total)
		end := min(start+limit, total)
		series = series[start:end]
	}

	// 🔴 THE BOOK OBJECTS WERE NOT LIBRARY ITEMS, so no series rendered at all.
	//
	// ABS defines a series' `books` as full LibraryItem objects. This route
	// emitted six ad-hoc fields instead -- id, libraryItemId, libraryId, title,
	// sequence, duration -- with no `media`, no `media.metadata`, no
	// `mediaType`, no `coverPath`. Measured against production 2026-08-16: the
	// app's own request returned HTTP 200 with 50 well-formed-looking rows, and
	// the Series tab showed "No Series Found".
	//
	// The control that identifies this as the cause is the PLAYLISTS route,
	// which the same client renders correctly on the same library with the same
	// auth: its items embed a complete libraryItem (20 fields, including
	// media.metadata and coverPath) built by minifiedItem. A typed client
	// decodes `books: [LibraryItem]` as a unit, so one undecodable entry
	// discards the whole response -- which is why 23 of the 50 having real
	// books did not put 23 series on screen. It was 0 or nothing.
	//
	// Enrichment is deliberately PAGE-SCOPED. Building library items for every
	// series would rebuild the whole library on each cache miss; the note above
	// already measured the unpaginated body at ~10.8 MB / 31,139 book rows.
	// Only the ~50 series actually being returned are hydrated.
	results := h.seriesRows(c.Request.Context(), series, bySeries, counts)
	// Total is the FULL series count, NOT len(results). The client decides whether
	// another page exists with `page*limit < total` (the same rule recorded on
	// authorDTOsCached), so reporting the slice length would tell it page 0 is the
	// whole library and it would stop at 50 of 14,625. The opposite convention in
	// playlists.go is correct THERE only because that route has no working page
	// parameter to offer.
	respondJSON(c, http.StatusOK, pageResponse{
		Results: results,
		Total:   total,
		Limit:   limit,
		Page:    page,
	})
}

// seriesWithBooks keeps the series that hold at least one book the caller can
// see, as real ABS does: a series row outlives its books here (merges, renames
// and re-matches leave it behind), and an empty one is a blank tile that opens
// an empty page. Its name can also give away a hidden book.
//
// When the grouping could not be read (err), nothing is known to be empty: the
// full list is served to a caller who may see every book, and none of it to one
// who may not.
func (h *Handler) seriesWithBooks(aud audience.Audience, series []database.Series, bySeries map[int]seriesBooksBuilt, err error) []database.Series {
	if err != nil {
		if aud == audience.Everything {
			return series
		}
		return nil
	}
	kept := make([]database.Series, 0, len(bySeries))
	for _, s := range series {
		if len(bySeries[s.ID].bookIDs) > 0 {
			kept = append(kept, s)
		}
	}
	return kept
}

// filterSeries applies a series-tab ?filter= token. It writes the response
// itself (an empty page, or a 500) and reports false when the caller must stop.
func (h *Handler) filterSeries(
	c *gin.Context,
	raw string,
	series []database.Series,
	bySeries map[int]seriesBooksBuilt,
) ([]database.Series, bool) {
	empty := func() ([]database.Series, bool) {
		respondJSON(c, http.StatusOK, pageResponse{Results: []any{}, Total: 0,
			Limit: queryInt(c, "limit", 0), Page: queryInt(c, "page", 0)})
		return nil, false
	}
	group, value, ok := absFilterGroup(raw)
	if !ok {
		slog.Warn("abs: undecodable series filter, serving empty page", "filter", logger.SanitizeLogValue(raw))
		return empty()
	}
	ids, status, err := h.filterGroupBookIDs(c, group, value)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not list series")
		return nil, false
	}
	if status != filterResolved {
		logUnresolvedFilter("series", group, value, status)
		return empty()
	}
	want := make(map[string]struct{}, len(ids))
	for _, id := range ids {
		want[id] = struct{}{}
	}
	kept := make([]database.Series, 0)
	for _, s := range series {
		for _, id := range bySeries[s.ID].bookIDs {
			if _, hit := want[id]; hit {
				kept = append(kept, s)
				break
			}
		}
	}
	return kept, true
}

// SeriesDetail handles GET /api/series/:id. The full series row is deliberately
// built through seriesRows so it remains byte-compatible with the series listing
// the client navigated from.
func (h *Handler) SeriesDetail(c *gin.Context) {
	seriesID, err := strconv.Atoi(strings.TrimSpace(c.Param("id")))
	if err != nil {
		respondError(c, http.StatusNotFound, "series not found")
		return
	}

	byID, err := h.library.GetSeriesByIDs([]int{seriesID})
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not load series")
		return
	}
	series := byID[seriesID]
	if series == nil {
		respondError(c, http.StatusNotFound, "series not found")
		return
	}

	counts, err := h.library.GetAllSeriesBookCounts()
	if err != nil {
		slog.Warn("abs: series book counts unavailable for detail, reporting 0", "err", err)
		counts = map[int]int{}
	}
	bySeries, err := h.seriesBooksCached(h.audienceOf(c))
	if err != nil {
		slog.Warn("abs: series books unavailable for detail, reporting empty list", "err", err)
		bySeries = map[int]seriesBooksBuilt{}
	}
	rows := h.seriesRows(c.Request.Context(), []database.Series{*series}, bySeries, counts)
	respondJSON(c, http.StatusOK, rows[0])
}

// seriesRows builds the client-facing projection for both the paginated list and
// an individual detail route. Keeping one renderer prevents their books, counts,
// or identity fields from drifting apart.
func (h *Handler) seriesRows(
	ctx context.Context,
	series []database.Series,
	bySeries map[int]seriesBooksBuilt,
	counts map[int]int,
) []any {
	enriched := h.seriesPageBooks(ctx, series, bySeries)
	results := make([]any, 0, len(series))
	var mismatched []string
	for _, s := range series {
		built := bySeries[s.ID]
		items, total := enriched[s.ID], built.totalDuration
		if items == nil {
			items = []any{}
		}
		results = append(results, gin.H{
			"id":               strconv.Itoa(s.ID),
			"name":             s.Name,
			"nameIgnorePrefix": ignorePrefix(s.Name),
			"libraryId":        h.libraryID(),
			// Derived from the served books (see sortSeries): a series row has no
			// timestamps of its own, and emitting now() here made every series
			// "added" on every request while the addedAt sort used a real date.
			"addedAt":       msOrNow(built.firstAddedMs, h.now()),
			"updatedAt":     msOrNow(built.lastUpdatedMs, h.now()),
			"books":         items,
			"totalDuration": total,
			"numBooks":      len(items),
		})
		if want := counts[s.ID]; want != len(items) {
			mismatched = append(mismatched, fmt.Sprintf("%d (store %d, served %d)", s.ID, want, len(items)))
		}
	}
	logSeriesBookCountMismatches(mismatched, len(series))
	return results
}

// seriesPageBooks hydrates each series' book list into real ABS LibraryItem
// objects, for the page being served only.
//
// It reuses seriesBooksCached's ordering (reading order, already sorted) and the
// same minifiedItem serializer the playlists route uses, so the two routes
// cannot drift into disagreeing about what a library item looks like -- which is
// exactly the divergence that made this route render nothing while playlists
// worked.
//
// On any failure it returns what it has rather than nothing: a series page
// missing hydration is worth serving, a 500 is not. That matches the existing
// rule for counts and seriesBooksCached above.
func (h *Handler) seriesPageBooks(
	ctx context.Context,
	series []database.Series,
	bySeries map[int]seriesBooksBuilt,
) map[int][]any {
	out := make(map[int][]any, len(series))

	// One batched load for the whole page rather than one per series.
	var ids []string
	seen := make(map[string]struct{})
	for _, s := range series {
		for _, id := range bySeries[s.ID].bookIDs {
			if _, dup := seen[id]; dup {
				continue
			}
			seen[id] = struct{}{}
			ids = append(ids, id)
		}
	}
	if len(ids) == 0 {
		return out
	}

	books, err := h.library.GetBooksByIDs(ids)
	if err != nil {
		return out
	}
	views, err := h.loadItemViews(ctx, books)
	if err != nil {
		return out
	}

	byID := make(map[string]libraryItemDTO, len(views))
	position := make(map[string]float64, len(views))
	for i := range views {
		id := views[i].Book.ID
		byID[id] = h.minifiedItem(&views[i])
		if text, at := seriesSequence(views[i].Book); text != nil {
			position[id] = at
		}
	}

	for _, s := range series {
		built := bySeries[s.ID]
		// The grouping is ordered by the summaries' whole-number position,
		// which puts 1.5 level with 1. The full rows carry the decimal.
		ordered := slices.Clone(built.bookIDs)
		slices.SortStableFunc(ordered, func(a, b string) int {
			pa, oka := position[a]
			pb, okb := position[b]
			switch {
			case oka && okb:
				return cmp.Compare(pa, pb)
			case oka:
				return -1
			case okb:
				return 1
			}
			return 0
		})
		items := make([]any, 0, len(ordered))
		for _, id := range ordered {
			dto, ok := byID[id]
			if !ok {
				// A book that vanished between the cached grouping and now.
				// Dropping it keeps the array decodable, which is the whole
				// point of this change; numBooks is computed from what survives.
				continue
			}
			items = append(items, dto)
		}
		out[s.ID] = items
	}
	return out
}

// logSeriesBookCountMismatches reports the series on one response whose store
// count disagrees with the number of books actually served. One line per
// response, naming the first few: a line per series put 14,150 warnings in the
// journal for a single full listing on 2026-12-21.
func logSeriesBookCountMismatches(mismatched []string, served int) {
	if len(mismatched) == 0 {
		return
	}
	slog.Warn("abs: series book counts disagree with the books served",
		"mismatched", len(mismatched), "series", served,
		"examples", strings.Join(mismatched[:min(len(mismatched), 5)], ", "),
		"note", "the store counts every copy; a page serves only the visible books with a resolvable sync id")
}

// absSeriesBooksCacheTTL bounds how long the series→books map is reused. Matches
// the author cache: the underlying set changes only when books are added, and the
// cost being avoided is a full pass over the visible library.
const absSeriesBooksCacheTTL = 5 * time.Minute

// seriesBooksCached returns visible books grouped by series id, rebuilt at most
// once per absSeriesBooksCacheTTL.
//
// 🔴 IT USES THE SAME VISIBLE SET AS /items, DELIBERATELY. absItemFilterBase is
// what the item list serves, and a second, narrower rule here would make the
// Series tab disagree with the Library tab about what the library contains —
// the exact failure that put ~28,000 unorganized iTunes-tree rows into the
// Authors and Narrators tabs (see visibleBookIDs).
// seriesBooksBuilt is one series' rendered book list plus its summed duration.
//
// The BUILT rows are cached, not the raw summaries, following authorDTOsCached in
// this file — "this caches the whole DOCUMENT rather than just the count". The
// expensive part here is not the grouping: it is MintOrGetSyncID, one call per
// book. Caching summaries would still mint ~16,500 ids on EVERY series request.
type seriesBooksBuilt struct {
	totalDuration int
	// firstAddedMs / lastAddedMs are the min / max EffectiveAddedAt, and lastUpdatedMs
	// the max UpdatedAt, over the SERVED books, in ms epoch (0 = unknown). They
	// back the series addedAt / lastBookAdded / lastBookUpdated sorts.
	firstAddedMs  int64
	lastAddedMs   int64
	lastUpdatedMs int64
	// bookIDs is the same set in the same order, kept so the ?filter=series.<id>
	// path on /items can reuse this grouping instead of re-deriving it. Reusing it
	// is not just cheaper: it guarantees the series tile and the series drill-down
	// agree about which books are in the series, which is the whole complaint.
	bookIDs []string
	// syncIDs[i] is bookIDs[i]'s client-visible id, resolved while the grouping
	// was built. The collapsed library list (collapse_series.go) renders a
	// series' libraryItemIds from it without one store read per member.
	syncIDs []string
}

func (h *Handler) seriesBooksCached(aud audience.Audience) (map[int]seriesBooksBuilt, error) {
	now, view := h.now(), h.viewOf(aud)

	h.seriesBooksCacheMu.Lock()
	m, at := h.seriesBooksCache[view], h.seriesBooksCacheAt[view]
	h.seriesBooksCacheMu.Unlock()
	if m != nil && now.Sub(at) < absSeriesBooksCacheTTL {
		return m, nil
	}
	// Expired: serve the previous grouping and rebuild behind it (see
	// contributorsCached). A handler with no grouping, or one older than
	// absCacheStaleMax, waits for the rebuild.
	if m != nil && h.servableStale(at) {
		h.seriesBooksRefresh.of(aud).refresh("series-books", func() error {
			_, err := h.rebuildSeriesBooks(aud)
			return err
		})
		return m, nil
	}
	return h.rebuildSeriesBooks(aud)
}

// rebuildSeriesBooks builds and publishes the series→books grouping. Concurrent
// callers share one pass through seriesBooksSF.
func (h *Handler) rebuildSeriesBooks(aud audience.Audience) (map[int]seriesBooksBuilt, error) {
	view := h.viewOf(aud)
	v, err, _ := h.seriesBooksSF.Do("series-books/"+view.String(), func() (any, error) {
		// Re-checked inside the group: a build may have published between the
		// caller's miss and this call winning.
		h.seriesBooksCacheMu.Lock()
		m, at := h.seriesBooksCache[view], h.seriesBooksCacheAt[view]
		h.seriesBooksCacheMu.Unlock()
		if m != nil && h.now().Sub(at) < absSeriesBooksCacheTTL {
			return m, nil
		}
		return h.buildSeriesBooks(view)
	})
	if err != nil {
		return nil, err
	}
	return v.(map[int]seriesBooksBuilt), nil
}

func (h *Handler) buildSeriesBooks(view cacheView) (map[int]seriesBooksBuilt, error) {
	// Built OUTSIDE the lock, for the reason contributorsCached documents: holding
	// it across a full-library pass serializes every concurrent request behind one
	// rebuild.
	books, err := h.visibleBookSummaries(absItemFilterBase(view.aud))
	if err != nil {
		return nil, err
	}
	grouped := make(map[int][]database.BookSummary, 1024)
	for i := range books {
		if books[i].SeriesID == nil {
			continue
		}
		grouped[*books[i].SeriesID] = append(grouped[*books[i].SeriesID], books[i])
	}

	syncIDByBook := h.syncIDsForSeriesBooks(grouped)

	m := make(map[int]seriesBooksBuilt, len(grouped))
	for id, list := range grouped {
		// Order within a series is the reading order, not insertion order: a
		// series listed out of sequence is barely better than one listed not at
		// all. Books with no sequence sort last, by title, rather than dropping.
		sort.SliceStable(list, func(a, b int) bool {
			sa, sb := list[a].SeriesSequence, list[b].SeriesSequence
			switch {
			case sa != nil && sb != nil && *sa != *sb:
				return *sa < *sb
			case sa != nil && sb == nil:
				return true
			case sa == nil && sb != nil:
				return false
			}
			return list[a].Title < list[b].Title
		})

		built := seriesBooksBuilt{}
		for i := range list {
			// Books with no resolvable sync id are dropped here, before they can
			// reach the response. The check must happen while the grouping is
			// built so bookIDs and the served list cannot disagree (it replaced
			// seriesBookEntry, whose ad-hoc book object no client could decode). The client splits compound ids at a fixed byte
			// offset of 36, so a 26-char ULID does not merely look wrong, it
			// mis-parses -- the rule #2366 established for playlist items.
			syncID := syncIDByBook[list[i].ID]
			if syncID == "" {
				continue
			}
			built.bookIDs = append(built.bookIDs, list[i].ID)
			built.syncIDs = append(built.syncIDs, syncID)
			// Summed over the books actually SERVED, not over every row in the
			// series: a duration counting books the client cannot see would
			// disagree with the list printed right next to it.
			if list[i].Duration != nil {
				built.totalDuration += *list[i].Duration
			}
			// When the user added the book (EffectiveAddedAt), not when its row
			// was made: an organize copy's row is made at organize time.
			if ms := msEpochPtr(list[i].EffectiveAddedAt()); ms > 0 {
				if built.firstAddedMs == 0 || ms < built.firstAddedMs {
					built.firstAddedMs = ms
				}
				built.lastAddedMs = max(built.lastAddedMs, ms)
			}
			built.lastUpdatedMs = max(built.lastUpdatedMs, msEpochPtr(list[i].UpdatedAt))
		}
		m[id] = built
	}

	h.seriesBooksCacheMu.Lock()
	// Stamped after the build, so the pass's own duration is not charged
	// against the TTL (the same fix rebuildContributors documents).
	setView(&h.seriesBooksCache, view, m)
	setView(&h.seriesBooksCacheAt, view, h.now())
	h.seriesBooksCacheMu.Unlock()
	return m, nil
}

// syncIDsForSeriesBooks resolves the client-visible id of every grouped book,
// in a bounded pool: it is a store read per book over the whole library. A book
// whose id could not be resolved is absent from the result.
func (h *Handler) syncIDsForSeriesBooks(grouped map[int][]database.BookSummary) map[string]string {
	var ids []string
	for _, list := range grouped {
		for i := range list {
			ids = append(ids, list[i].ID)
		}
	}
	resolved := make([]string, len(ids))
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	const chunk = 256
	for start := 0; start < len(ids); start += chunk {
		g.Go(func() error {
			for i := start; i < min(start+chunk, len(ids)); i++ {
				if syncID, err := h.identity.MintOrGetSyncID(ids[i]); err == nil {
					resolved[i] = syncID
				}
			}
			return nil
		})
	}
	_ = g.Wait()
	out := make(map[string]string, len(ids))
	for i, id := range ids {
		if resolved[i] != "" {
			out[id] = resolved[i]
		}
	}
	return out
}

// msOrNow returns ms, or now as a ms epoch when ms is unknown (0).
func msOrNow(ms int64, now time.Time) int64 {
	if ms > 0 {
		return ms
	}
	return msEpoch(now)
}

// absAuthorsCacheTTL bounds how long the built author list is reused.
//
// Generous on purpose: authors change only when books are added, and the owner
// explicitly accepted a slightly-stale list. The cost being avoided is large — see
// authorDTOsCached.
const absAuthorsCacheTTL = 5 * time.Minute

// authorDTOsCached returns the full, sorted author list, rebuilt at most once per
// absAuthorsCacheTTL.
//
// 🔴 THE CLIENT ASKS FOR THIS UP TO 93 TIMES IN A ROW, and each rebuild is a full
// library scan.
//
// AudioBooth pages authors 100 at a time (AuthorsPageModel: itemsPerPage = 100,
// hasMorePages = currentPage*itemsPerPage < total) and its jump-to-letter feature
// keeps loading pages until the target letter appears. With ~9,200 authors, jumping
// to "Z" is ~93 sequential requests.
//
// Each of those requests called GetAllAuthorBookCounts, which is by its own
// description a "Full Pebble book scan combined with junction table scan" — 44,888
// books walked, per page. 93 pages x ~400ms was ~37 seconds to reach the end of the
// alphabet.
//
// Building the list once turns pages 2..93 into slice arithmetic. That is why this
// caches the whole DOCUMENT rather than just the count: the count was never the
// expensive part here.
func (h *Handler) contributorsCached(ctx context.Context, aud audience.Audience) (*contributorIndex, error) {
	if idx := h.contributorsFresh(aud); idx != nil {
		return idx, nil
	}
	// 🔴 AN EXPIRED INDEX IS SERVED WHILE A NEW ONE BUILDS. Blocking here made
	// the first request after every TTL wait for a full-library rebuild: on prod
	// 2026-09-13 the first /search keystrokes after an idle spell took 20-32s
	// (12:52 and 20:39), the client gave up and showed its cached empty result.
	// A request waits only when there is no index (the cold start
	// WarmContributors covers) or the index is older than absCacheStaleMax —
	// then a store that keeps failing reaches the caller as an error instead of
	// an author list that silently stops changing.
	if stale, at := h.contributorsStale(aud); stale != nil && h.servableStale(at) {
		h.contributorsRefresh.of(aud).refresh("contributors", func() error {
			_, err := h.rebuildContributors(context.Background(), aud)
			return err
		})
		return stale, nil
	}
	return h.rebuildContributors(ctx, aud)
}

// contributorsFreshOrRebuild returns an index within its TTL, building one when
// the cached index is missing or expired. For background builds that must not
// derive from a stale index.
func (h *Handler) contributorsFreshOrRebuild(ctx context.Context, aud audience.Audience) (*contributorIndex, error) {
	if idx := h.contributorsFresh(aud); idx != nil {
		return idx, nil
	}
	return h.rebuildContributors(ctx, aud)
}

// contributorsStale returns the cached contributor index regardless of age with
// its build time, or nil when none has been built yet.
func (h *Handler) contributorsStale(aud audience.Audience) (*contributorIndex, time.Time) {
	h.authorsCacheMu.Lock()
	defer h.authorsCacheMu.Unlock()
	view := h.viewOf(aud)
	return h.authorsCache[view], h.authorsCacheAt[view]
}

// rebuildContributors builds and publishes a new contributor index. Concurrent
// callers (request or background refresh) share one scan through the group.
func (h *Handler) rebuildContributors(ctx context.Context, aud audience.Audience) (*contributorIndex, error) {

	// Built OUTSIDE authorsCacheMu. Holding it across a full-library scan would
	// serialize every concurrent page request behind one rebuild — which is
	// precisely the 93-requests-in-a-row access pattern this exists to serve.
	//
	// 🔴 THAT ALONE LET N COLD CALLERS START N FULL SCANS. The lock was released
	// before the build and reacquired after, so nothing marked a rebuild as
	// already in flight. singleflight gives BOTH properties at once: a warm
	// reader never enters the group, and concurrent cold callers share ONE scan.
	//
	// 🔴 context.WithoutCancel IS LOAD-BEARING. The shared build runs on whichever
	// caller won the race, and its result is handed to every waiter. Without this,
	// that one caller disconnecting cancels the build for all of them — a client
	// closing a tab would fail the library page for everyone else waiting on it.
	view := h.viewOf(aud)
	v, err, _ := h.authorsCacheSF.Do("contributors/"+view.String(), func() (any, error) {
		// Re-checked INSIDE the group: a build may have finished between the miss
		// above and this call winning, and a second full scan would be pure waste.
		if idx := h.contributorsFresh(aud); idx != nil {
			return idx, nil
		}
		idx, err := h.contributorDTOs(context.WithoutCancel(ctx), aud)
		if err != nil {
			return nil, err
		}
		h.authorsCacheMu.Lock()
		// Stamped AFTER the build, not before. The old code captured the time at
		// entry and stored that, which charged the scan's own duration against the
		// TTL: a 9.5s build left the entry 9.5s stale the moment it was published.
		//
		// 9.5s is a cold /authors call measured against production on 2026-08-25.
		// WarmContributors below carries an older, undated "~6s" for the same
		// build; both are plausible for a library that has grown, so neither is
		// corrected here — but do not read either as current without re-measuring.
		setView(&h.authorsCache, view, idx)
		setView(&h.authorsCacheAt, view, h.now())
		h.authorsCacheMu.Unlock()
		return idx, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*contributorIndex), nil
}

// contributorsBuiltAt reports when the cached contributor index was built.
//
// /filterdata stamps its own document with this so the two expire TOGETHER.
// Matching the TTL LENGTHS is not enough — see the comment in filterDataCached.
func (h *Handler) contributorsBuiltAt(aud audience.Audience) time.Time {
	h.authorsCacheMu.Lock()
	defer h.authorsCacheMu.Unlock()
	return h.authorsCacheAt[h.viewOf(aud)]
}

// contributorsFresh returns the cached contributor index while it is still within
// absAuthorsCacheTTL, or nil when a rebuild is due.
func (h *Handler) contributorsFresh(aud audience.Audience) *contributorIndex {
	h.authorsCacheMu.Lock()
	defer h.authorsCacheMu.Unlock()
	view := h.viewOf(aud)
	if h.authorsCache[view] != nil && h.now().Sub(h.authorsCacheAt[view]) < absAuthorsCacheTTL {
		return h.authorsCache[view]
	}
	return nil
}

// authorDTOsCached is the author-only view of the shared contributor cache.
func (h *Handler) authorDTOsCached(ctx context.Context, aud audience.Audience) ([]authorDTO, error) {
	idx, err := h.contributorsCached(ctx, aud)
	if err != nil {
		return nil, err
	}
	return idx.authors, nil
}

// authorDTOs builds the author list once, shared by /authors and /personalized.
// visibleBookIDs returns the ids of every book the library actually SHOWS —
// the same primary + organized + non-quarantined set /items serves.
//
// 🔴 WITHOUT THIS, THE TABS DISAGREE ABOUT WHAT THE LIBRARY IS. /items shows 16,491
// books while GetAllAuthors returned the authors of all 44,888, so the Authors and
// Narrators tabs were populated from ~28,000 books the app no longer lists. That is
// where the junk comes from: unorganized iTunes-tree rows whose "author" is really a
// track name ("065_Rise of the Corinari", "13_Aurora", "CD 12"), a bare year, or a
// "Read by ..." narrator credit.
//
// Read in ONE pass. It used to page 5,000 rows at a time, but a page past the
// first re-walks the rows before it, and without memdb every page is a scan and
// decode of the whole library: seven of them for 31,000 books. Pages also shift
// when a book is written between two of them, repeating one row and losing
// another.
//
// It returns the SUMMARIES, not just the ids, because the narrator list needs two
// fields that live on the book row rather than in the junction table — see
// contributorDTOs.
func (h *Handler) visibleBookSummaries(f database.BookSummaryFilter) ([]database.BookSummary, error) {
	books, err := h.library.GetAllBookSummariesFiltered(0, 0, f)
	if err != nil {
		return nil, err
	}
	return slices.DeleteFunc(books, func(b database.BookSummary) bool { return b.ID == "" }), nil
}

// contributorIndex is ONE consistent view of the library's contributors: the two
// client-visible lists, and the visible book ids behind every entry in them.
//
// The lists and the id maps exist in the same struct because the drill-down
// (?filter=authors.<id>) and the tile it was tapped from must be answered from the
// same build. Keeping them apart is what made the equivalent /items?filter=series
// bug possible, and the fix there was exactly this: serve the drill-down from the
// grouping the list itself was rendered from.
//
// authorBooks is keyed by author id (an entity); narratorBooks by narrator NAME,
// because narrators are not entities in Audiobookshelf — see narratorID.
type contributorIndex struct {
	authors       []authorDTO
	narrators     []narratorDTO
	authorBooks   map[int][]string
	narratorBooks map[string][]string
	// newestAuthors is the home page's Newest Authors shelf, chosen once per
	// build — see newestAuthorsOf. A SEPARATE slice, never a re-sort of
	// authors: every reader shares this index (see sortAuthors).
	newestAuthors []authorDTO
}

// contributorDTOs builds the author AND narrator lists from the VISIBLE books only.
//
// Both are derived from one pass so the two tabs can never disagree with each other or
// with the library, and so the expensive part — enumerating visible books — is paid
// once instead of twice.
//
// Counts are the number of VISIBLE books, not the raw junction count: an author with
// forty unorganized rows and one real book should read "1 book", not "41".
// 🔴 NARRATORS MUST USE ALL THREE TIERS. Narrator data lives in three places and
// resolveNarrators (mapper.go) reads them in order: the BookNarrator junction, then
// Book.NarratorsJSON, then the legacy Book.Narrator column. Book DETAIL has always
// done this, which is why a book page shows a narrator.
//
// Deriving this list from the junction ALONE — as the first version of this function
// did — collapsed the Narrators tab to 8 names, because for organized books the
// junction is nearly empty and the data sits in tiers 2 and 3. Measured on prod:
// 69 of 120 sampled visible books (57.5%) have a narrator stored, i.e. roughly 9,500
// of 16,491, against 8 shown.
//
// The tab and the book page must agree about who narrated a book, so this uses the
// same three-tier resolution rather than a second, narrower rule.
func (h *Handler) contributorDTOs(ctx context.Context, aud audience.Audience) (*contributorIndex, error) {
	books, err := h.visibleBookSummaries(absItemFilterBase(aud))
	if err != nil {
		return nil, err
	}
	idx := &contributorIndex{
		authors:       []authorDTO{},
		narrators:     []narratorDTO{},
		authorBooks:   map[int][]string{},
		narratorBooks: map[string][]string{},
	}
	if len(books) == 0 {
		return idx, nil
	}
	ids := make([]string, 0, len(books))
	for i := range books {
		ids = append(ids, books[i].ID)
	}

	authorsByBook, err := h.library.GetAuthorsByBookIDs(ctx, ids)
	if err != nil {
		return nil, err
	}
	narratorsByBook, err := h.library.GetNarratorsByBookIDs(ctx, ids)
	if err != nil {
		return nil, err
	}

	type authorAgg struct {
		name string
		id   int
		// firstAdded is the earliest added time (EffectiveAddedAt) among the author's VISIBLE books,
		// zero when none of them is dated. See newestAuthorsOf for why it is the
		// earliest and not the newest.
		firstAdded time.Time
	}
	authorSeen := map[int]*authorAgg{}
	// Walked in the order visibleBookSummaries returned, NOT by ranging the
	// authorsByBook map, so the id lists — and therefore the drill-down's page
	// order — are stable between rebuilds rather than reshuffling per request.
	for i := range books {
		bookID := books[i].ID
		for _, a := range authorsByBook[bookID] {
			if strings.TrimSpace(a.Name) == "" {
				continue
			}
			agg, ok := authorSeen[a.ID]
			if !ok {
				agg = &authorAgg{name: a.Name, id: a.ID}
				authorSeen[a.ID] = agg
			}
			if at := books[i].EffectiveAddedAt(); at != nil && (agg.firstAdded.IsZero() || at.Before(agg.firstAdded)) {
				agg.firstAdded = *at
			}
			// numBooks is len(authorBooks[id]) rather than its own counter, so the
			// count the tile shows and the set the drill-down pages CANNOT disagree.
			// A book credited to the same author twice must still count once.
			if list := idx.authorBooks[a.ID]; len(list) == 0 || list[len(list)-1] != bookID {
				idx.authorBooks[a.ID] = append(list, bookID)
			}
		}
	}
	// One entry per VISIBLE book, resolved through the same three tiers the book
	// page uses. Counting per book (not per junction row) keeps numBooks honest.
	//
	// 🔴 SPLIT COMPOUND CREDITS. A single stored string "Jeff Hays, Annie Ellicott"
	// is two people; left whole it became its own Narrators-tab entry reading
	// "1 book", and the real narrators' counts were short by that book. The library
	// had entries naming EIGHT narrators. This splits the presentation only — the
	// stored BookNarrator/NarratorsJSON rows still hold the compound string, and the
	// web UI still shows it, so this is not the data fix.
	narratorSeen := map[string]struct{}{}
	for i := range books {
		bookID := books[i].ID
		for _, raw := range resolveNarratorsFromSummary(&books[i], narratorsByBook[bookID]) {
			for _, name := range util.SplitCreditNames(raw) {
				if name = strings.TrimSpace(name); name == "" {
					continue
				}
				narratorSeen[name] = struct{}{}
				// Splitting can yield the same person twice for one book (tier 2 and
				// tier 3 both naming them); the book must still be listed once.
				if list := idx.narratorBooks[name]; len(list) == 0 || list[len(list)-1] != bookID {
					idx.narratorBooks[name] = append(list, bookID)
				}
			}
		}
	}

	now := msEpoch(h.now())
	idx.authors = make([]authorDTO, 0, len(authorSeen))
	for _, agg := range authorSeen {
		// 🔴 addedAt IS WHEN THE AUTHOR FIRST REACHED THE VISIBLE LIBRARY, NOT
		// "NOW". Until 2026-10-11 every author was stamped with the build time,
		// so the Newest Authors shelf showed every entry as added today and
		// ?sort=addedAt had nothing to order by. An author with no dated
		// visible book emits 0, as an undated book's addedAt does (msEpochPtr).
		var addedAt int64
		if !agg.firstAdded.IsZero() {
			addedAt = msEpoch(agg.firstAdded)
		}
		idx.authors = append(idx.authors, authorDTO{
			AddedAt:   addedAt,
			ID:        strconv.Itoa(agg.id),
			LastFirst: lastFirst(agg.name),
			LibraryID: h.libraryID(),
			Name:      agg.name,
			NumBooks:  len(idx.authorBooks[agg.id]),
			UpdatedAt: now,
		})
	}
	sort.SliceStable(idx.authors, func(i, j int) bool { return absNameLess(idx.authors[i].Name, idx.authors[j].Name) })
	idx.newestAuthors = newestAuthorsOf(idx.authors, personalizedShelfSize)

	idx.narrators = make([]narratorDTO, 0, len(narratorSeen))
	for name := range narratorSeen {
		n := len(idx.narratorBooks[name])
		idx.narrators = append(idx.narrators, narratorDTO{ID: narratorID(name), Name: name, NumBooks: &n})
	}
	sort.SliceStable(idx.narrators, func(i, j int) bool { return absNameLess(idx.narrators[i].Name, idx.narrators[j].Name) })

	return idx, nil
}

// newestAuthorsOf picks the Newest Authors shelf from a built author list: the
// `limit` authors who most recently reached the visible library, newest first.
//
// 🔴 UNTIL 2026-10-11 THE SHELF WAS THE FIRST TEN AUTHORS BY NAME. Personalized
// copied the name-sorted index and kept the first ten, with every addedAt set to
// the build time. Names starting with punctuation or a digit sort before letters,
// so the shelf on prod was "&#<code>", "(c) <year> …", "<digits> <size>] …" and
// "<n> short <plural noun>" — all "added today". Nothing about it was "newest".
//
// The order key is the author's addedAt: the EARLIEST EffectiveAddedAt among the
// author's visible books. database.Author carries no timestamp, so a book date
// is the only one available, and the earliest is the one that means "this author
// is new here":
//
//   - an author whose first book was just imported has that book's date, so they
//     lead the shelf;
//   - an established author who gained a new book today keeps their old date.
//     Keyed on the NEWEST book, every prolific author would sit on "Newest
//     Authors" whenever they published, which is Recently Added's job.
//
// Only authors in the contributor index can appear, and the index is built from
// the visible books alone (absItemFilterBase), so an author with no visible
// book never reaches the shelf, and a hidden book's date never counts. Authors
// with no dated visible book (addedAt 0) are left off: their date is unknown,
// not old, and the shelf does not guess.
//
// Ties (one import stamping many books alike) go to the higher author id. Ids
// are allocated from a monotonic counter, so that is the later-created row; a
// NAME tie-break would hand the shelf back to symbol-first names.
func newestAuthorsOf(authors []authorDTO, limit int) []authorDTO {
	out := make([]authorDTO, 0, len(authors))
	for i := range authors {
		if authors[i].AddedAt > 0 {
			out = append(out, authors[i])
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].AddedAt != out[j].AddedAt {
			return out[i].AddedAt > out[j].AddedAt
		}
		return authorIDGreater(out[i].ID, out[j].ID)
	})
	if len(out) > limit {
		out = out[:limit:limit]
	}
	return out
}

// authorIDGreater compares two author ids numerically (they are strconv.Itoa of
// the store's int id), falling back to a string compare for anything else so
// the order stays total.
func authorIDGreater(a, b string) bool {
	ai, errA := strconv.Atoi(a)
	bi, errB := strconv.Atoi(b)
	if errA == nil && errB == nil {
		return ai > bi
	}
	return a > b
}

// LibraryAuthors handles GET /api/libraries/:libraryId/authors.
//
// 🔴 TWO RESPONSE SHAPES, chosen by whether the caller paginated. Real ABS does the
// same (verified against the oracle 2026-08-02) and the shapes share no keys:
//
//	…/authors                    -> {"authors":[…]}
//	…/authors?limit=100&page=0   -> {"results":[…],"total":…,"limit":…,"page":…,…}
//
// AudioBooth always paginates and decodes into Page<Author>, which requires `total`
// and `page`. Serving the bare shape to it throws and blanks the Authors tab.
func (h *Handler) LibraryAuthors(c *gin.Context) {
	if !h.knownLibrary(c) {
		return
	}
	authors, err := h.authorDTOsCached(c.Request.Context(), h.audienceOf(c))
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not list authors")
		return
	}

	// 🔴 SORTED BEFORE THE SHAPE SPLIT, NOT INSIDE THE PAGINATED BRANCH. Both
	// shapes accept ?sort=/?desc=, and pageSlice has to window an already-sorted
	// list. Sorting only where SortBy/SortDesc are echoed would leave
	// …/authors?sort=numBooks&desc=1 (no limit/page) answered in name order.
	sortBy := strings.TrimSpace(c.Query("sort"))
	desc := c.Query("desc") == "1"
	authors, sortApplied := sortAuthors(authors, sortBy, desc)

	_, hasLimit := c.GetQuery("limit")
	_, hasPage := c.GetQuery("page")
	if !hasLimit && !hasPage {
		respondJSON(c, http.StatusOK, authorsResponse{Authors: authors})
		return
	}

	total := len(authors)
	limit := queryInt(c, "limit", total)
	page := queryInt(c, "page", 0)

	echoSort, echoDesc := sortBy, desc
	if !sortApplied {
		echoSort, echoDesc = "", false
	}
	respondJSON(c, http.StatusOK, authorsPageResponse{
		Limit:    limit,
		Minified: c.Query("minified") == "1",
		Page:     page,
		// total is the FULL count, not the size of this slice — the client uses it to
		// decide whether more pages exist.
		Results: pageSlice(authors, limit, page),
		// 🔴 THE ORDER WE ACTUALLY APPLIED, NOT THE ONE WE WERE ASKED FOR. These
		// two fields are the server telling the client how the list is ordered.
		// Echoing back a key we had no field for made the response ASSERT an
		// ordering it had not applied — the same defect, in the same handler, as
		// the sort that was parsed and then ignored.
		//
		// A 400 was the other candidate and is the wrong trade here. These are
		// third-party clients we do not control, and this package's own notes
		// record that a response a client cannot use BLANKS the Authors tab.
		// Refusing to serve a list because we do not implement someone's sort key
		// is a bigger harm than serving it in a different order and saying so.
		//
		// An unsupported key therefore reports the empty string — "the store's
		// default order" — which is exactly what the client received, and which
		// it can tell apart from the key it sent.
		SortBy:   echoSort,
		SortDesc: echoDesc,
		Total:    total,
	})
}

// authorDetailDTO is the author row plus the two optional expansions real ABS
// serves for ?include=items,series. omitzero, not omitempty: an author whose
// include was requested but who has no visible books must still get
// "libraryItems": [] — the client asked for the list, and an absent key reads
// as "this server has no such list", which is the black page this fixes.
type authorDetailDTO struct {
	authorDTO
	LibraryItems []any `json:"libraryItems,omitzero"`
	Series       []any `json:"series,omitzero"`
}

// AuthorDetail handles GET /api/authors/:id.
//
// Book items reference authors by this endpoint rather than by the library
// listing route. Resolving from the same cached projection keeps the identity
// and fields consistent across both UI paths without adding another store read.
//
// 🔴 THE APP'S AUTHOR PAGE IS BUILT FROM THE INCLUDES. Tapping an author on a
// book requests ?include=items,series and renders libraryItems; the bare
// author row was a 200 that drew nothing. The items come from the SAME
// contributor index the /authors tile count and the ?filter=authors.<id>
// drill-down read, so all three agree on which books this author has.
func (h *Handler) AuthorDetail(c *gin.Context) {
	authorID := strings.TrimSpace(c.Param("id"))
	if authorID == "" {
		respondError(c, http.StatusNotFound, "author not found")
		return
	}

	idx, err := h.contributorsCached(c.Request.Context(), h.audienceOf(c))
	if err != nil {
		slog.Warn("abs: author detail: contributor index unavailable", "author_id", logger.SanitizeLogValue(authorID), "err", err)
		respondError(c, http.StatusInternalServerError, "could not load author")
		return
	}
	var found *authorDTO
	for i := range idx.authors {
		if idx.authors[i].ID == authorID {
			found = &idx.authors[i]
			break
		}
	}
	if found == nil {
		respondError(c, http.StatusNotFound, "author not found")
		return
	}

	includeItems, includeSeries := false, false
	for part := range strings.SplitSeq(c.Query("include"), ",") {
		switch strings.TrimSpace(strings.ToLower(part)) {
		case "items":
			includeItems = true
		case "series":
			includeSeries = true
		}
	}
	resp := authorDetailDTO{authorDTO: *found}
	if !includeItems && !includeSeries {
		respondJSON(c, http.StatusOK, resp)
		return
	}

	id, err := strconv.Atoi(authorID)
	if err != nil {
		// Unreachable while ids are minted by strconv.Itoa above, and a 404
		// rather than a silent authorBooks[0] lookup if that ever changes.
		respondError(c, http.StatusNotFound, "author not found")
		return
	}
	views, err := h.itemViewsByIDs(c.Request.Context(), idx.authorBooks[id])
	if err != nil {
		// 🔴 NOT an empty list. The same body carries numBooks from the index;
		// "12 books" beside "libraryItems: []" is a contradiction the client
		// renders as an empty page with no error, which is the report this fixes.
		slog.Warn("abs: author detail: could not hydrate items", "author_id", logger.SanitizeLogValue(authorID), "err", err)
		respondError(c, http.StatusInternalServerError, "could not load author's items")
		return
	}
	if includeItems {
		resp.LibraryItems = make([]any, 0, len(views))
		for i := range views {
			resp.LibraryItems = append(resp.LibraryItems, h.minifiedItem(&views[i]))
		}
	}
	if includeSeries {
		resp.Series = h.authorSeriesGroups(views)
	}
	respondJSON(c, http.StatusOK, resp)
}

// authorSeriesGroups groups an author's hydrated books by series, in the shape
// real ABS puts under author.series: one entry per series with its items. Books
// in no series are not listed here; they are in libraryItems already.
func (h *Handler) authorSeriesGroups(views []itemView) []any {
	order := []int{}
	byID := map[int][]any{}
	for i := range views {
		sid := views[i].Book.SeriesID
		if sid == nil {
			continue
		}
		if _, seen := byID[*sid]; !seen {
			order = append(order, *sid)
		}
		byID[*sid] = append(byID[*sid], h.minifiedItem(&views[i]))
	}
	out := make([]any, 0, len(order))
	if len(order) == 0 {
		return out
	}
	names, err := h.library.GetSeriesByIDs(order)
	if err != nil {
		slog.Warn("abs: series names unavailable for author detail", "err", err)
		names = map[int]*database.Series{}
	}
	for _, sid := range order {
		name := ""
		if s := names[sid]; s != nil {
			name = s.Name
		}
		out = append(out, gin.H{
			"id":               strconv.Itoa(sid),
			"name":             name,
			"nameIgnorePrefix": ignorePrefix(name),
			"items":            byID[sid],
		})
	}
	return out
}

// itemViewsByIDs hydrates a list of book ids into item views, in the order
// given, dropping only ids that no longer resolve. A store or hydration
// failure is returned, not swallowed: the caller decides whether an empty
// list is an honest answer, and for an author whose numBooks says otherwise
// it is not.
func (h *Handler) itemViewsByIDs(ctx context.Context, ids []string) ([]itemView, error) {
	if len(ids) == 0 {
		return nil, nil
	}
	books, err := h.library.GetBooksByIDs(ids)
	if err != nil {
		return nil, fmt.Errorf("load %d books by id: %w", len(ids), err)
	}
	views, err := h.loadItemViews(ctx, books)
	if err != nil {
		return nil, fmt.Errorf("hydrate %d items: %w", len(books), err)
	}
	byID := make(map[string]int, len(views))
	for i := range views {
		byID[views[i].Book.ID] = i
	}
	out := make([]itemView, 0, len(ids))
	for _, id := range ids {
		if i, ok := byID[id]; ok {
			out = append(out, views[i])
		}
	}
	return out, nil
}

// authorLess returns the comparator for an author-list sort, or nil when this
// server has no field for the requested key.
//
// 🔴 A DIFFERENT NAMESPACE FROM absSortFields, and routing author sorts through
// that map would be worse than useless rather than merely inert. absSortField
// lowercases the key and strips the last dotted segment, so "addedAt" resolves
// to "added_at" and "updatedAt" to "updated_at" — real BOOK columns, applied
// to an authorDTO. A wrong non-empty column is a wrong ANSWER; an unresolved ""
// would at least fall through to a documented default order.
//
// These five are the fields the DTO carries that a client can meaningfully
// order by.
//
// An empty sort means "name": the index is built name-ascending
// (contributorDTOs), so ?sort=name is a no-op against the default order and
// ?desc=1 alone correctly means name-DESCENDING rather than "unsorted".
func authorLess(sortBy string) func(a, b authorDTO) bool {
	switch strings.TrimSpace(sortBy) {
	case "", "name":
		return func(a, b authorDTO) bool { return absNameLess(a.Name, b.Name) }
	case "lastFirst":
		return func(a, b authorDTO) bool { return absNameLess(a.LastFirst, b.LastFirst) }
	case "numBooks":
		return func(a, b authorDTO) bool { return a.NumBooks < b.NumBooks }
	case "addedAt":
		return func(a, b authorDTO) bool { return a.AddedAt < b.AddedAt }
	case "updatedAt":
		return func(a, b authorDTO) bool { return a.UpdatedAt < b.UpdatedAt }
	}
	return nil
}

// absNameLess orders contributor names CASE-INSENSITIVELY, as upstream ABS does
// (its name sorts compare with NOCASE collation). A byte-wise < put every
// lowercase-initial name after every capitalised one — measured on prod
// 2026-09-19 (item-6 B5): "read by a Full Cast" sorted after "read by Steven
// Weber". Byte order is kept only as the tie-break, so the order stays total and
// pagination stays stable.
//
// It is used for the contributor index's BUILD order as well as for ?sort=name:
// sortAuthors serves the no-parameter and ascending-name requests straight from
// the index, so fixing only authorLess would have left the default order wrong.
func absNameLess(a, b string) bool {
	la, lb := strings.ToLower(a), strings.ToLower(b)
	if la != lb {
		return la < lb
	}
	return a < b
}

// sortAuthors returns a sorted COPY of the author list.
//
// 🔴 IT MUST COPY, AND THE COPY IS THE WHOLE POINT. contributorsCached hands
// every caller the SAME cached *contributorIndex, so sorting idx.authors in
// place would both race with concurrent readers of that shared slice and
// permanently reorder the cache — the next request that asked for no particular
// order would be answered in whatever order the last ?desc=1 caller left behind,
// for the rest of the TTL.
//
// A stable sort over a name-ascending input gives ties a deterministic order
// (two authors with the same numBooks stay in name order) rather than an
// arbitrary one that shifts between requests and breaks pagination.
// The second return reports whether the REQUESTED order was applied. The caller
// needs it to describe the response honestly; see the echo in LibraryAuthors.
func sortAuthors(authors []authorDTO, sortBy string, desc bool) ([]authorDTO, bool) {
	// The index is ALREADY name-ascending, so the no-parameter request — by far
	// the most common, and the one the 93-page jump-to-letter burst issues — can
	// skip both the allocation and the sort. At 12,854 authors that is a fresh
	// slice plus a full stable sort per request, on a path that previously did
	// neither.
	//
	// Returning the shared slice is safe HERE for the same reason it was safe
	// before this function existed: every caller only reads it. It is the
	// SORTING that must not touch the shared slice, not the returning.
	if !desc && (sortBy == "" || sortBy == "name") {
		return authors, true
	}
	less := authorLess(sortBy)
	if less == nil {
		warnUnsupportedAuthorSort(sortBy)
		return authors, false
	}
	out := make([]authorDTO, len(authors))
	copy(out, authors)
	sort.SliceStable(out, func(i, j int) bool {
		if desc {
			return less(out[j], out[i])
		}
		return less(out[i], out[j])
	})
	return out, true
}

// absUnsupportedAuthorSortLastWarn rate-limits the author-sort warning.
//
// Deliberately NOT shared with absUnsupportedSortLastWarn: the two namespaces
// are unrelated, and one limiter would let a steady stream of unsupported book
// sorts silence the author warning entirely (and vice versa).
var absUnsupportedAuthorSortLastWarn atomic.Int64

// warnUnsupportedAuthorSort reports an author sort this server has no field for.
//
// Same reasoning as warnUnsupportedSort: the request is answered 200 in the
// index's default order, so without a log nobody finds out that ?sort= was
// ignored. The list above is what authorDTO can support, not a survey of what
// clients ask for.
//
// ⚠️ This log is a SAMPLE, not a census. The limiter is one line per 60s across
// all clients and all values, so only the first distinct bad key in each window
// is ever recorded. Do not read an absence here as "nobody asked for it".
func warnUnsupportedAuthorSort(raw string) {
	// No empty-string guard, deliberately: this is only reached when authorLess
	// returned nil, and authorLess maps "" to the name comparator. A guard here
	// could never fire, and an unreachable guard reads as load-bearing.
	now := time.Now().Unix()
	last := absUnsupportedAuthorSortLastWarn.Load()
	if now-last < absUnsupportedSortWarnEvery {
		return
	}
	if !absUnsupportedAuthorSortLastWarn.CompareAndSwap(last, now) {
		return
	}
	slog.Warn("abs: client requested an author sort this server has no field for; the page is returned in name order",
		"group", "authors", "value", logger.SanitizeLogValue(raw))
}

// pageSlice returns the requested window of items. A non-positive limit means "no
// limit" (the caller sent ?page= alone), and a page past the end yields an EMPTY
// slice rather than an error — a client scrolling past the last page should see
// nothing more, not a failure.
func pageSlice(items []authorDTO, limit, page int) []authorDTO {
	if limit <= 0 || limit >= len(items) {
		if page > 0 {
			return []authorDTO{}
		}
		return items
	}
	start := page * limit
	if start >= len(items) {
		return []authorDTO{}
	}
	end := min(start+limit, len(items))
	return items[start:end]
}

// LibraryNarrators handles GET /api/libraries/:libraryId/narrators.
//
// The wrapper key is required (§1.8.6). Names come from the authoritative narrator
// source documented on resolveNarrators — the BookNarrator junction.
func (h *Handler) LibraryNarrators(c *gin.Context) {
	if !h.knownLibrary(c) {
		return
	}
	// Derived from the VISIBLE books, exactly like the author list — ListNarrators
	// returns every narrator row in the store, including those attached only to
	// unorganized iTunes-tree books whose "narrator" is really a track name.
	idx, err := h.contributorsCached(c.Request.Context(), h.audienceOf(c))
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not list narrators")
		return
	}
	respondJSON(c, http.StatusOK, narratorsResponse{Narrators: idx.narrators})
}

// narratorID derives a narrator's client-visible id from their name, matching real
// ABS exactly (LibraryController.getNarrators):
//
//	id: encodeURIComponent(Buffer.from(name).toString('base64'))
//
// Derived rather than minted because narrators are NOT entities in Audiobookshelf —
// the name is the identity. A generated id would change on restart and rot every id
// the client had cached. url.QueryEscape is JavaScript's encodeURIComponent for this
// alphabet: standard base64 emits only [A-Za-z0-9+/=], of which + / and = are the
// only characters either function escapes, and both escape all three the same way.
func narratorID(name string) string {
	return url.QueryEscape(base64.StdEncoding.EncodeToString([]byte(name)))
}

// LibraryFilterData handles GET /api/libraries/:libraryId/filterdata.
//
// ALL EIGHT of authors, genres, tags, series, narrators, languages, publishers and
// publishedDecades are decoded non-optionally (§1.8.6), so every key is present even
// when empty. Note the asymmetry that is easy to get backwards (§1.7.3 item 8):
// authors are OBJECTS, narrators are PLAIN NAME STRINGS.
func (h *Handler) LibraryFilterData(c *gin.Context) {
	if !h.knownLibrary(c) {
		return
	}
	respondJSON(c, http.StatusOK, h.filterDataCached(c.Request.Context(), h.audienceOf(c)))
}

// absFilterDataCacheTTL bounds how long the built /filterdata document is reused.
//
// DERIVED from absAuthorsCacheTTL, not a matching literal: the two documents are
// built from the same contributor index, and a future retune of one would
// silently unmatch them while this comment went on claiming they agreed.
//
// Equal length is only half of it — filterDataCached also stamps the document
// with the INDEX's build time so the two expire together. See there.
const absFilterDataCacheTTL = absAuthorsCacheTTL

// filterDataCached builds the filter document at most once per TTL.
//
// Single-flighted for the same reason as contributorsCached, and more urgently:
// this endpoint is on the library page-load path, so every cold request that is
// not coalesced is another three full library scans.
func (h *Handler) filterDataCached(ctx context.Context, aud audience.Audience) *filterDataResponse {
	if resp := h.filterDataFresh(aud); resp != nil {
		return resp
	}
	// Expired: serve the last published document and rebuild behind it, for the
	// reason contributorsCached gives. Only a handler with no document waits.
	//
	// 🔴 NO absCacheStaleMax CAP HERE, unlike contributors and series. The cap
	// exists to turn a store that keeps failing into an error the client sees,
	// and this endpoint has no error to give: a degraded build deliberately
	// falls back to the last good document (see rebuildFilterData). Capping it
	// would only make every request past the cap wait on a failing full rebuild
	// and then receive the same old document. Each failed refresh is logged.
	if prev := h.filterDataPublished(aud); prev != nil {
		h.filterDataRefresh.of(aud).refresh("filterdata", func() error {
			if _, published := h.rebuildFilterData(context.Background(), aud); !published {
				// buildFilterData has logged which source failed; this line
				// records that the refresh as a whole published nothing.
				return errors.New("rebuild was degraded and not published")
			}
			return nil
		})
		return prev
	}
	resp, _ := h.rebuildFilterData(ctx, aud)
	return resp
}

// filterDataPublished returns the last published document regardless of age,
// or nil when none has been published.
func (h *Handler) filterDataPublished(aud audience.Audience) *filterDataResponse {
	h.filterDataMu.Lock()
	defer h.filterDataMu.Unlock()
	return h.filterDataCache[h.viewOf(aud)]
}

// filterDataResult is one filterDataSF outcome: the document to serve, and
// whether it is a published (complete) build rather than a degraded fallback.
type filterDataResult struct {
	resp      *filterDataResponse
	published bool
}

// rebuildFilterData builds the /filterdata document, publishing it only when
// complete, and reports whether this call's result was published. Concurrent
// callers share one build through filterDataSF.
//
// published is reported from the build itself, not inferred afterwards from
// filterDataFresh: the document is stamped with its contributor index's build
// time, so a complete build from an index near the end of its TTL can be
// published already expired.
func (h *Handler) rebuildFilterData(ctx context.Context, aud audience.Audience) (*filterDataResponse, bool) {
	view := h.viewOf(aud)
	v, _, _ := h.filterDataSF.Do("filterdata/"+view.String(), func() (any, error) {
		if resp := h.filterDataFresh(aud); resp != nil {
			return filterDataResult{resp: resp, published: true}, nil
		}
		resp, builtAt, complete := h.buildFilterData(context.WithoutCancel(ctx), aud)

		h.filterDataMu.Lock()
		defer h.filterDataMu.Unlock()

		// 🔴 A DEGRADED DOCUMENT IS NEVER PUBLISHED AS FRESH. buildFilterData
		// falls back to an empty list per source rather than failing the request,
		// which was the right cost when it was paid ONCE PER REQUEST. Caching
		// promoted it: stamping a degraded build would pin one transient store
		// error into a 200 for the whole TTL, silently, because filterDataFresh
		// then short-circuits and the error is never logged again.
		//
		// Worse, it would recreate the exact drift this endpoint was moved onto
		// the contributor index to remove — contributorsCached does NOT cache its
		// error, so /authors recovers on its very next request while /filterdata
		// would still be serving "this library has no authors".
		//
		// Serving the LAST GOOD document beats serving an empty one: an empty
		// list is not the absence of a filter, it is an affirmative claim that
		// the library has no authors, and LoadedAt would timestamp that claim as
		// current. A stale document is at least true of some moment, and it
		// carries the LoadedAt to say which.
		if !complete {
			if prev := h.filterDataCache[view]; prev != nil {
				return filterDataResult{resp: prev}, nil
			}
			return filterDataResult{resp: resp}, nil
		}

		// 🔴 STAMPED WITH THE CONTRIBUTOR INDEX'S BUILD TIME, NOT h.now(). Equal
		// TTL LENGTHS do not align PHASES: stamping independently lets this
		// document outlive the index it was built from by up to a full TTL, so
		// /filterdata would serve the author list /authors had already replaced.
		// Expiring with the index is what actually makes the two agree.
		setView(&h.filterDataCache, view, resp)
		setView(&h.filterDataCachedAt, view, builtAt)
		return filterDataResult{resp: resp, published: true}, nil
	})
	if r, ok := v.(filterDataResult); ok && r.resp != nil {
		return r.resp, r.published
	}
	// Unreachable today: the closure above returns a non-nil document on every
	// path. Guarded anyway because the bare assertion would panic through gin's
	// recovery the moment anyone adds a `return nil, err` to it.
	return emptyFilterData(msEpoch(h.now())), false
}

// emptyFilterData is the all-keys-present, all-lists-empty document.
//
// Every one of the eight lists is decoded non-optionally by the client
// (§1.8.6), so a document is never allowed to omit a key.
func emptyFilterData(loadedAt int64) *filterDataResponse {
	return &filterDataResponse{
		Authors:          []idNameDTO{},
		Genres:           []string{},
		Languages:        []string{},
		LoadedAt:         loadedAt,
		Narrators:        []string{},
		PublishedDecades: []string{},
		Publishers:       []string{},
		Series:           []idNameDTO{},
		Tags:             []string{},
	}
}

// filterDataFresh returns the cached document while it is within the TTL.
func (h *Handler) filterDataFresh(aud audience.Audience) *filterDataResponse {
	h.filterDataMu.Lock()
	defer h.filterDataMu.Unlock()
	view := h.viewOf(aud)
	if h.filterDataCache[view] != nil && h.now().Sub(h.filterDataCachedAt[view]) < absFilterDataCacheTTL {
		return h.filterDataCache[view]
	}
	return nil
}

// buildFilterData assembles the filter document.
//
// Returns the document, the contributor index's build time to stamp it with, and
// whether EVERY source succeeded. The caller needs that third value: a degraded
// document must not be cached as fresh (see filterDataCached).
//
// 🔴 EVERY SOURCE DEGRADES TO AN EMPTY LIST RATHER THAN FAILING THE REQUEST, and
// that is deliberate even though the sibling /authors returns 500 on the same
// error. filterdata is decoration fetched during the library page load: a 500
// here blanks the page, while a missing filter dropdown costs the user one way
// to narrow a list they can still see.
//
// The asymmetry is the point — but a degraded document is a CLAIM, not a gap:
// "authors: []" says this library has no authors, and LoadedAt dates the claim.
// So every swallow logs, AND the result is marked incomplete so it is served for
// this request only rather than pinned for the TTL. Both halves are required;
// the logging alone was what the first version of this shipped with, and a log
// line nobody is watching does not stop a wrong answer being cached.
func (h *Handler) buildFilterData(ctx context.Context, aud audience.Audience) (resp *filterDataResponse, builtAt time.Time, complete bool) {
	complete = true
	degraded := func(what string, err error) {
		complete = false
		// "err", not "error": the rest of this package keys error logs on "err"
		// (browse.go:714, browse.go:1824, stats.go), and a structured-log query
		// or alert rule on that field would not match a different key.
		slog.Warn("abs: filterdata source unavailable; serving the last good list for it, and NOT caching this build",
			"source", what, "err", err)
	}

	resp = emptyFilterData(0)
	builtAt = h.now()

	// 🔴 AUTHORS AND NARRATORS COME FROM THE CONTRIBUTOR INDEX, NOT FROM
	// GetAllAuthors/ListNarrators. Those return every row in the store, including
	// contributors attached only to books the library does not show — 4,975 of
	// 12,854 authors (38.7%) have no visible book at all. They populated this
	// dropdown, and picking one returned an empty shelf.
	//
	// PR #2512 built contributorIndex precisely so "the tile and the drill-down
	// cannot drift"; /filterdata was simply never moved onto it. Sourcing it here
	// makes the filter list exactly the list /authors and /narrators serve.
	// The CURRENT index, never the stale one contributorsCached would hand back
	// while it refreshes: this document is stamped with its index's build time,
	// so built from an expired index it would be expired on arrival and every
	// request would start another rebuild until the index caught up.
	if idx, err := h.contributorsFreshOrRebuild(ctx, aud); err != nil {
		degraded("contributor-index", err)
	} else {
		// The document expires with the index it was built from, not five
		// minutes after this request happened to arrive.
		builtAt = h.contributorsBuiltAt(aud)
		for _, a := range idx.authors {
			resp.Authors = append(resp.Authors, idNameDTO{ID: a.ID, Name: a.Name})
		}
		for _, n := range idx.narrators {
			if name := strings.TrimSpace(n.Name); name != "" {
				resp.Narrators = append(resp.Narrators, name)
			}
		}
	}

	// Series is still row-derived: it has no entry in the contributor index, so
	// moving it is a separate change with its own measurement, not a drive-by.
	//
	// Only series with a book the caller can see are listed, the same set the
	// Series tab shows (seriesWithBooks). For an audience that may not see every
	// book the genre counts below are counted over the books they can see.
	restricted := aud != audience.Everything
	seen, seenErr := h.seriesBooksCached(aud)
	if seenErr != nil {
		degraded("series", seenErr)
	}
	if series, err := h.library.GetAllSeries(); err != nil {
		degraded("series", err)
	} else {
		for _, s := range h.seriesWithBooks(aud, series, seen, seenErr) {
			resp.Series = append(resp.Series, idNameDTO{ID: strconv.Itoa(s.ID), Name: s.Name})
		}
	}
	genreCounts := h.library.GetGenreCounts
	if restricted {
		genreCounts = func() (map[string]int, error) { return h.visibleGenreCounts(aud) }
	}
	if counts, err := genreCounts(); err != nil {
		degraded("genres", err)
	} else {
		// The counts are per stored value, and a value can list several
		// genres ("Science Fiction & Fantasy; Teen & Young Adult"): offer each
		// genre once, as the items show them (genreList), with its books summed.
		resp.genreCounts = make(map[string]int, len(counts))
		for raw, n := range counts {
			for _, g := range genreList(&raw) {
				if _, seen := resp.genreCounts[g]; !seen {
					resp.Genres = append(resp.Genres, g)
				}
				resp.genreCounts[g] += n
			}
		}
		sort.Strings(resp.Genres)
	}
	if decades, err := h.publishedDecades(); err != nil {
		degraded("published-decades", err)
	} else {
		resp.PublishedDecades = decades
	}
	if langs, err := h.library.GetDistinctLanguages(); err != nil {
		degraded("languages", err)
	} else {
		for _, l := range langs {
			if l = strings.TrimSpace(l); l != "" {
				resp.Languages = append(resp.Languages, l)
			}
		}
	}
	return resp, builtAt, complete
}

// publishedDecades derives the decade buckets from the years we actually know.
//
// 🔴 IT READS THE WHOLE LIBRARY, ON PURPOSE. Until 2026-09-11 (SQ-05) this was
// GetAllBooksCore(5000, 0): the first 5,000 rows in ULID (creation) order, the
// SAME 5,000 on every call, never a sample of the rest. On a 68K-row library any
// decade whose books were all added after the first 5,000 was permanently absent
// from the client's filter dropdown, and nothing in the response or the logs
// said so — the bound was justified as "no client needs a decade list that cost
// a full scan", which confused the cost of the scan with the correctness of the
// answer. The sibling genre and language lists on this same document have
// always scanned everything.
//
// Cost: GetDistinctPublishedYears is a projection, not a row copy — on memdb it
// is one pointer walk reading two *int per book (well under 10ms at 100K rows);
// only the pre-warmup Pebble fallback pays a per-row JSON decode, the same one
// GetDistinctLanguages pays. Either way it runs once per /filterdata BUILD, not
// per request: the document is cached for absFilterDataCacheTTL and
// single-flighted (filterDataCached), so a cold build costs three library
// passes and every request inside the TTL costs none.
//
// The captured oracle returned ["NaN"] here, because real ABS ran a numeric
// conversion over the unparseable published year "800BC". We deliberately do NOT
// reproduce that: "NaN" is an ABS bug, the field is decorative, and emitting a real
// decade is both accurate and what a client can filter on. Books with no usable
// year contribute nothing rather than a junk bucket.
func (h *Handler) publishedDecades() ([]string, error) {
	out := []string{}
	// 🔴 THIS ONE USED TO SWALLOW SILENTLY, inside the very function whose
	// comment claimed every swallow logs. It returned an empty decade list with
	// no log at any level, and once /filterdata gained a cache that empty list
	// would have been served for the whole TTL with nothing in the logs at all.
	years, err := h.library.GetDistinctPublishedYears()
	if err != nil {
		return out, err
	}
	// The store already coalesced AudiobookReleaseYear over PrintYear and dropped
	// zero/absent years; this only buckets. Years arrive sorted and distinct, but
	// several map to one decade, so dedupe again and re-sort as strings — the
	// string order ("1880" < "800") is the wire order the response has always used.
	seen := map[string]bool{}
	for _, year := range years {
		decade := strconv.Itoa(year / 10 * 10)
		if !seen[decade] {
			seen[decade] = true
			out = append(out, decade)
		}
	}
	sort.Strings(out)
	return out, nil
}

// ── GET /api/libraries/:libraryId/search ────────────────────────────────────

// searchResultLimit caps a search when the caller names no limit of its own.
//
// Was 25 and hardcoded — the `limit` query parameter was parsed nowhere, so
// limit=1, limit=10 and limit=100 all returned the identical document. Real ABS
// defaults this to 12, and the default matters far more here than it does there:
// a search hit carries the EXPANDED item (see buildSearch), and the captured
// real-ABS fixture's hit is 5.5 KB because that book has one audio file. A
// 40-file audiobook renders at 105 KB, of which 100 KB is tracks + audioFiles +
// libraryFiles. Measured on prod 2026-09-08, q="H": 25 hits = 5,113,697 bytes of
// book, 90% of a 5.67 MB response that took 11.03 s to build. AudioBooth issues
// a request per keystroke, so it hit that on the FIRST character and timed out.
const searchResultLimit = 12

// searchResultLimitMax bounds what a caller may ask for, so `?limit=100000`
// cannot ask the server to expand the whole library.
//
// Raised 25 -> 50 on 2026-09-25 (owner-approved, with relevance ranking in
// SearchBooks). Clients DO send limit: prod logs over 14 days show limit=25
// (464 requests), limit=50 (250), limit=200 (24) and no limit (83), so the
// limit=50 and limit=200 callers were being clamped to 25. The cost above is
// real and was accepted: each hit still carries the expanded item, so a
// 50-hit page of large multi-file books can be roughly twice the measured
// 25-hit 5.1 MB.
const searchResultLimitMax = 50

// parseSearchLimit reads the ABS `limit` parameter. Absent, unparseable or <= 0
// means the default; anything above the ceiling is clamped rather than rejected,
// because a client asking for too much wants "as many as you'll give me".
func parseSearchLimit(raw string) int {
	n, err := strconv.Atoi(strings.TrimSpace(raw))
	if err != nil || n <= 0 {
		return searchResultLimit
	}
	return min(n, searchResultLimitMax)
}

// absSearchCacheTTL is how long a finished search document is replayed for the
// same (library, query). The user's number: "the same for the next minute ...
// or maybe 2-3 minutes". A library edit inside that window is invisible to a
// repeated search until it expires; that is the trade the user chose.
const absSearchCacheTTL = 2 * time.Minute

// absSearchCacheMax bounds the number of cached queries. The key is user input,
// so without a bound a client typing character by character grows the map
// forever; at the bound the oldest entry is dropped.
const absSearchCacheMax = 256

type searchCacheEntry struct {
	resp    *searchResponse
	builtAt time.Time
	// gen is the store change generation the document was built at. A
	// document older than the current generation is not replayed: a book
	// edit is visible to the next search instead of after the TTL.
	gen uint64
}

// searchCacheKey folds case and surrounding space so "Primal Hunter" and
// "primal hunter " share a document — the search itself is case-insensitive.
// The limit is part of the key: two callers asking for different sizes of the
// same query are asking for different documents, and without it whichever one
// arrived first would be replayed to the other for the whole TTL. The audience
// is part of it for the same reason: the owner's hits include books nobody else
// may see.
func searchCacheKey(libraryID string, aud audience.Audience, query string, limit int) string {
	return libraryID + "\x00" + aud.String() + "\x00" + strings.ToLower(strings.TrimSpace(query)) + "\x00" + strconv.Itoa(limit)
}

func (h *Handler) searchCached(key string) (*searchResponse, bool) {
	h.searchCacheMu.Lock()
	defer h.searchCacheMu.Unlock()
	e, ok := h.searchCache[key]
	if !ok || h.now().Sub(e.builtAt) >= absSearchCacheTTL || e.gen < h.searchGeneration() {
		return nil, false
	}
	return e.resp, true
}

func (h *Handler) searchStore(key string, resp *searchResponse, gen uint64) {
	h.searchCacheMu.Lock()
	defer h.searchCacheMu.Unlock()
	if h.searchCache == nil {
		h.searchCache = map[string]searchCacheEntry{}
	}
	now := h.now()
	if len(h.searchCache) >= absSearchCacheMax {
		// Expired entries first; if none, the oldest. One pass either way —
		// the map is small by construction. The oldest is tracked from the
		// first survivor, not from now: seeded at now, entries built in the
		// same instant (a frozen test clock, or a burst) are never "before"
		// it and the map would grow past the bound.
		var oldestKey string
		var oldestAt time.Time
		for k, e := range h.searchCache {
			if now.Sub(e.builtAt) >= absSearchCacheTTL {
				delete(h.searchCache, k)
				continue
			}
			if oldestKey == "" || e.builtAt.Before(oldestAt) {
				oldestKey, oldestAt = k, e.builtAt
			}
		}
		if len(h.searchCache) >= absSearchCacheMax && oldestKey != "" {
			delete(h.searchCache, oldestKey)
		}
	}
	h.searchCache[key] = searchCacheEntry{resp: resp, builtAt: now, gen: gen}
}

// stripArticle drops one leading sort article ("the ", "a ", "an ") from an
// already-lowercased string, so "the primal hunter" and "primal hunter" match
// each other the way ABS's own nameIgnorePrefix sorting treats them.
func stripArticle(lower string) string {
	for _, p := range ignorePrefixes {
		if strings.HasPrefix(lower, p) {
			return strings.TrimSpace(lower[len(p):])
		}
	}
	return lower
}

// matchSeriesNames returns every series whose name contains the lowercased
// query, in input order — no filtering, no ranking, no cap. Cheap (a string
// scan over the series list), so the caller can find out whether anything
// matched before paying for the book groupings.
func matchSeriesNames(all []database.Series, lower string) []database.Series {
	query := stripArticle(lower)
	var out []database.Series
	for _, s := range all {
		name := strings.ToLower(s.Name)
		_, byWords := database.WordSearchTier(name, query)
		if byWords || strings.Contains(name, lower) || strings.Contains(name, query) {
			out = append(out, s)
		}
	}
	return out
}

// rankSeriesMatches returns up to limit series whose name contains the
// lowercased query, best matches first.
//
// visible is the number of books the series TILE will show — the size of the
// grouping seriesRows draws from — not the store's book count. The two differ:
// the store counts every primary, untrashed book, while the tile shows only
// organized, unquarantined, sync-addressable ones, so a series can have a
// store count of 3 and a tile of nothing. Filtering on the store count would
// keep exactly the black tiles this exists to remove. Series with no visible
// books are left out when visible is known (non-nil). On 2026-09-05 "primal
// hunter" returned 25 series of which 16 had no books, all duplicates of the
// one real row, and the phone showed a wall of black tiles above it. A nil
// visible means the grouping source failed; the caller serves the unfiltered
// list as a degraded document and does not cache it.
//
// Tiers: an exact name (article-insensitive: "The Primal Hunter" is exact for
// "primal hunter"), then names that start with the query, then the rest. Inside
// a tier, more visible books first, then the input (name) order, then the id
// so equal-name duplicates order the same on every backend. Ranked BEFORE the
// cap: GetAllSeries is name-sorted, so cutting the first 25 substring matches
// of a common word could drop the series the user typed behind twenty-four
// that merely contain it.
// nameMatchTier scores a name against the lowercased query with the same tiers
// rankSeriesMatches uses — 0 exact, 1 prefix, 2 substring, -1 no match — so an
// author and a series that match a query the same way rank the same way.
func nameMatchTier(name, lower string) int {
	n := strings.ToLower(name)
	switch {
	case n == lower:
		return 0
	case strings.HasPrefix(n, lower):
		return 1
	case strings.Contains(n, lower):
		return 2
	}
	// Punctuation set aside: "o’brien" finds "O'Brien".
	if tier, ok := database.WordSearchTier(n, lower); ok {
		return tier
	}
	return -1
}

// rankNameMatches returns the best `limit` items by name relevance, keeping
// index order within a tier.
//
// Truncating an UNRANKED list is how a search quietly loses the result you were
// looking for. The author, narrator and genre lists used to be unbounded appends
// in index order; bounding them without ranking first would have dropped an
// exact match in favour of whatever happened to sit earlier in the index. ABS
// search does not paginate — there is no second page to recover a lost hit from
// — so what falls off the end has to be the least relevant, never the arbitrary.
func rankNameMatches[T any](items []T, lower string, limit int, name func(T) string) []T {
	type ranked struct {
		it   T
		tier int
		pos  int
	}
	var out []ranked
	for i := range items {
		if tier := nameMatchTier(name(items[i]), lower); tier >= 0 {
			out = append(out, ranked{it: items[i], tier: tier, pos: i})
		}
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].tier != out[j].tier {
			return out[i].tier < out[j].tier
		}
		return out[i].pos < out[j].pos
	})
	if len(out) > limit {
		out = out[:limit]
	}
	res := make([]T, 0, len(out))
	for _, r := range out {
		res = append(res, r.it)
	}
	return res
}

func rankSeriesMatches(all []database.Series, lower string, visible map[int]int, limit int) []database.Series {
	query := stripArticle(lower)
	type ranked struct {
		s    database.Series
		tier int
		pos  int
	}
	var out []ranked
	for i, s := range all {
		if visible != nil && visible[s.ID] == 0 {
			continue
		}
		name := strings.ToLower(s.Name)
		bare := stripArticle(name)
		wordTier, byWords := database.WordSearchTier(bare, query)
		var tier int
		switch {
		case name == lower || bare == query:
			tier = 0
		case strings.HasPrefix(name, lower) || strings.HasPrefix(bare, query):
			tier = 1
		case strings.Contains(name, lower) || strings.Contains(name, query):
			tier = 2
		case byWords:
			tier = wordTier
		default:
			continue
		}
		out = append(out, ranked{s: s, tier: tier, pos: i})
	}
	sort.SliceStable(out, func(i, j int) bool {
		if out[i].tier != out[j].tier {
			return out[i].tier < out[j].tier
		}
		if visible != nil && visible[out[i].s.ID] != visible[out[j].s.ID] {
			return visible[out[i].s.ID] > visible[out[j].s.ID]
		}
		if out[i].pos != out[j].pos {
			return out[i].pos < out[j].pos
		}
		return out[i].s.ID < out[j].s.ID
	})
	if limit > 0 && len(out) > limit {
		out = out[:limit]
	}
	res := make([]database.Series, 0, len(out))
	for _, r := range out {
		res = append(res, r.s)
	}
	return res
}

// LibrarySearch handles GET /api/libraries/:libraryId/search.
//
// An empty or unmatched query returns 200 with empty arrays, never a 4xx: a 4xx here
// reads as "search unsupported" and hides the feature (§1.7.3 item 10). Every one of
// the six keys is a non-nil array — a null fails the decode.
//
// The document is built once per (library, query) and replayed for
// absSearchCacheTTL. Readers only serialize the cached value, never mutate it.
func (h *Handler) LibrarySearch(c *gin.Context) {
	if !h.knownLibrary(c) {
		return
	}
	query := strings.TrimSpace(c.Query("q"))
	if query == "" {
		respondJSON(c, http.StatusOK, emptySearchResponse())
		return
	}

	limit := parseSearchLimit(c.Query("limit"))
	aud := h.audienceOf(c)
	key := searchCacheKey(h.libraryID(), aud, query, limit) + "\x00" + h.viewOf(aud).String()
	if resp, ok := h.searchCached(key); ok {
		respondJSON(c, http.StatusOK, resp)
		return
	}
	v, err, _ := h.searchSF.Do(key, func() (any, error) {
		if resp, ok := h.searchCached(key); ok {
			return resp, nil
		}
		// Read BEFORE the build: a write during it leaves the document older
		// than the generation, so it is not replayed.
		gen := h.searchGeneration()
		resp, complete, hitsGen, err := h.buildSearch(context.WithoutCancel(c.Request.Context()), aud, query, limit)
		if err != nil {
			return nil, err
		}
		// The book hits may be current only to an OLDER generation than the
		// one read above (a build this request joined started before a
		// write): stamp the document with the older one, so that write
		// invalidates it.
		if h.bookSearch != nil && hitsGen < gen {
			gen = hitsGen
		}
		// 🔴 A DEGRADED DOCUMENT IS NEVER CACHED. buildSearch serves a list
		// empty rather than failing the request when one of its optional
		// sources errors — the right cost per request, and the wrong thing to
		// pin for two minutes: the phone would retry into the same quietly
		// empty list with nothing in the log. Same rule as filterDataCached.
		if complete {
			h.searchStore(key, resp, gen)
		}
		return resp, nil
	})
	if err != nil {
		slog.Warn("abs: search failed", "query", logger.SanitizeLogValue(query), "err", err)
		respondError(c, http.StatusInternalServerError, "search failed")
		return
	}
	respondJSON(c, http.StatusOK, v.(*searchResponse))
}

func emptySearchResponse() *searchResponse {
	return &searchResponse{
		Authors: []any{}, Book: []searchBookHitDTO{}, Genres: []searchGenreDTO{},
		Narrators: []narratorDTO{}, Series: []any{}, Tags: []any{},
	}
}

// buildSearch computes one search document. Profiled on production 2026-09-05
// (7.45s per call): 4.79s was GetDistinctGenres walking the whole book keyspace
// for one field, 1.6s the book search, 0.5s sorting every series name. Genres
// now come from the /filterdata document, which already caches exactly that
// scan; the series and book work is what the result cache amortizes.
//
// complete is false when any optional source degraded to an empty list; the
// document is still served, but the caller must not cache it.
func (h *Handler) buildSearch(ctx context.Context, aud audience.Audience, query string, limit int) (resp *searchResponse, complete bool, hitsGen uint64, err error) {
	resp = emptySearchResponse()
	complete = true
	degraded := func(what string, err error) {
		complete = false
		slog.Warn("abs: search source unavailable, serving that list empty", "source", what, "query", logger.SanitizeLogValue(query), "err", err)
	}

	// 🔴 VISIBLE BOOKS ONLY, FILTERED INSIDE THE SCAN (item-6 B6, 2026-09-19).
	// This called SearchBooks, which applies no visibility filter at all, so
	// search served the rows /items deliberately hides: merge losers, non-primary
	// copies, iTunes-source rows, soft-deleted books. A merge loser's sync id is a
	// REDIRECT record, so GET /api/items/<hit id> answered a different id — 96 of
	// 652 prod search hits (14.7%), and 89% of self-resolving hits were books the
	// library tab does not show. The filter is absItemFilterBase, the exact
	// predicate /items uses, and it runs before a match counts toward limit: a
	// post-filtered limit-capped result would return fewer hits than limit, often
	// none, while visible matches exist.
	//
	// The hits come from the shared search result cache when it is wired
	// (searchBookHits); a hit list served stale or by the timeout fallback
	// marks the document incomplete so it is not pinned.
	books, booksComplete, hitsGen, err := h.searchBookHits(ctx, aud, query, limit)
	if err != nil {
		return nil, false, 0, err
	}
	if !booksComplete {
		complete = false
	}
	views, err := h.loadItemViews(ctx, books)
	if err != nil {
		return nil, false, 0, err
	}
	for i := range views {
		// Search hits carry the EXPANDED item, which is what real ABS returns and
		// what lets a client play straight from a search result.
		resp.Book = append(resp.Book, searchBookHitDTO{LibraryItem: h.expandedItem(&views[i])})
	}

	lower := strings.ToLower(query)
	idx, err := h.contributorsCached(ctx, aud)
	if err != nil {
		degraded("contributors", err)
	} else {
		// Ranked, then bounded. This was an unbounded substring append in index
		// order: q="H" returned 1,558 authors (399 KB) on prod.
		for _, a := range rankNameMatches(idx.authors, lower, limit, func(a authorDTO) string { return a.Name }) {
			resp.Authors = append(resp.Authors, a)
		}
	}
	var seriesOK bool
	resp.Series, seriesOK = h.searchSeriesHits(ctx, aud, lower, limit)
	if !seriesOK {
		complete = false
	}
	if idx != nil {
		// Ranked before bounding, same reason as authors above.
		for _, nr := range rankNameMatches(idx.narrators, lower, limit, func(n narratorDTO) string { return n.Name }) {
			// §6.3: the client's Narrator.id is non-optional and ONE element
			// without it throws the whole list.
			//
			// The names come from the contributor index rather than the raw
			// store, which is what makes the id USABLE and not merely present.
			// The index splits compound credits and covers visible books only,
			// so these are the same names -- and therefore the same ids -- that
			// /narrators publishes and that narrators.<id> resolves against.
			// ListNarrators keeps "Jeff Hays, Annie Ellicott" whole and also
			// returns narrators of hidden books, both of which encode to ids
			// that decode fine and then match nothing: tap a search hit, get an
			// empty list. Authors three branches up already read this index; the
			// narrator branch was the last one on the raw store.
			//
			// numBooks is REQUIRED here. AudioBooth's SearchResponse.Narrator is
			// {name: String, numBooks: Int} — unlike the /narrators tab model,
			// whose numBooks is optional — and Swift's all-or-nothing decode
			// throws the entire search document on the first narrator without
			// it. This branch dropped the count on purpose (reading the tab
			// model's rule as the search rule) and every prod search with a
			// narrator hit came back "Search failed" / empty. The index count is
			// real; send it, and never omit it.
			n := 0
			if nr.NumBooks != nil {
				n = *nr.NumBooks
			}
			resp.Narrators = append(resp.Narrators, narratorDTO{
				ID: nr.ID, Name: nr.Name, NumBooks: &n,
			})
		}
	}
	// From the cached /filterdata document, NOT h.library.GetDistinctGenres():
	// that call is a full scan of the book keyspace and was 64% of every search.
	//
	// filterDataCached hands back a degraded, UNCACHED document when a source
	// failed and nothing was ever published. A document that is not the
	// published one is degraded, and a search built on it must not be cached
	// either — /filterdata would self-heal on its next request while /search
	// kept asserting "no genres" for the TTL.
	//
	// Compared against the PUBLISHED document, not the fresh one: an expired
	// document served while it refreshes is still a complete, published build,
	// and treating it as degraded would stop every search in that window from
	// being cached.
	fd := h.filterDataCached(ctx, aud)
	if fd == nil || fd != h.filterDataPublished(aud) {
		degraded("filterdata", errors.New("degraded or unpublished filterdata document"))
	}
	if fd != nil {
		// Ranked before bounding, same reason as authors above.
		// {name, numItems}, both required by the client (searchGenreDTO); the
		// count comes from the same scan that produced the list.
		for _, g := range rankNameMatches(fd.Genres, lower, limit, func(g string) string { return g }) {
			resp.Genres = append(resp.Genres, searchGenreDTO{Name: g, NumItems: fd.genreCounts[g]})
		}
	}
	return resp, complete, hitsGen, nil
}

// searchSeriesHits returns the series whose name contains the (lowercased)
// query, each carrying its books.
//
// 🔴 THE BOOKS ARE THE TILE. The client draws a series search hit from the
// covers of its books; an empty books array — which is what this served
// before — renders as a black tile that still opens the series when tapped,
// because the id was right and the books were not there. The rows come from
// seriesRows, the SAME renderer /series and /series/:id use, so a hit and the
// page it opens agree on the books. Each hit also carries a nested "series"
// object with the row's identity fields, which is where real ABS puts them,
// so a client reading either shape finds the id and name.
//
// Capped at searchResultLimit: every hit hydrates its books, and a one-word
// query can match thousands of the library's 43k series names.
//
// The bool is false when the list was degraded by a store failure (no series,
// or series with no books); the caller must not cache such a document.
func (h *Handler) searchSeriesHits(ctx context.Context, aud audience.Audience, lower string, limit int) ([]any, bool) {
	out := []any{}
	all, err := h.library.GetAllSeries()
	if err != nil {
		slog.Warn("abs: series unavailable for search, serving none", "err", err)
		return out, false
	}
	// Name match first, so a query that matches nothing pays for nothing: the
	// groupings and counts below are library-wide walks on a cold memdb.
	candidates := matchSeriesNames(all, lower)
	if len(candidates) == 0 {
		return out, true
	}
	complete := true
	// The groupings decide which series are shown at all — a series whose tile
	// would be empty is not a result — and how ties rank. Without them the
	// list is served unfiltered, without books, and NOT cached.
	var visible map[int]int
	bySeries, err := h.seriesBooksCached(aud)
	if err != nil {
		slog.Warn("abs: series books unavailable for search, serving unfiltered series without books", "err", err)
		bySeries = map[int]seriesBooksBuilt{}
		complete = false
	} else {
		visible = make(map[int]int, len(candidates))
		for _, s := range candidates {
			visible[s.ID] = len(bySeries[s.ID].bookIDs)
		}
	}
	matched := rankSeriesMatches(candidates, lower, visible, limit)
	if len(matched) == 0 {
		return out, complete
	}
	counts, err := h.library.GetAllSeriesBookCounts()
	if err != nil {
		slog.Warn("abs: series book counts unavailable for search", "err", err)
		counts = map[int]int{}
		complete = false
	}
	for _, row := range h.seriesRows(ctx, matched, bySeries, counts) {
		hit, ok := row.(gin.H)
		if !ok {
			continue
		}
		nested := gin.H{}
		for k, v := range hit {
			if k != "books" {
				nested[k] = v
			}
		}
		hit["series"] = nested
		out = append(out, hit)
	}
	return out, complete
}

// WarmContributors builds the author/narrator cache ahead of the first request.
//
// The build is a full-library scan and takes ~6s on this library, so the FIRST
// caller after every start pays it while every later one is served in ~100ms.
// That first caller is normally the client's Authors tab, which is exactly the
// request that must not hang — and a restart is precisely when someone is most
// likely to be looking at the app.
//
// Deliberately best-effort: a failure here only means the next request rebuilds,
// which is the behaviour that existed before this. Errors are logged, never
// returned, and never block startup.
//
// Every audience is warmed (internal/audience): the owner and the other users
// see different books, so each has its own build, and a restart is cold for all
// of them.
func (h *Handler) WarmContributors(ctx context.Context) {
	for _, aud := range audience.All {
		h.warmAudience(ctx, aud)
	}
}

func (h *Handler) warmAudience(ctx context.Context, aud audience.Audience) {
	started := time.Now()
	if _, err := h.contributorsCached(ctx, aud); err != nil {
		slog.Warn("abs: contributor cache warm failed; the first request will rebuild it", "audience", aud.String(), "err", err)
	} else {
		slog.Info("abs: contributor cache warmed", "audience", aud.String(), "duration_ms", time.Since(started).Milliseconds())
	}

	// The filter document and series grouping are warmed too, and independently
	// of the contributor result: a request waits only when no build exists, and
	// after a restart that is every cache this does not fill.
	started = time.Now()
	if _, published := h.rebuildFilterData(ctx, aud); !published {
		cacheLog.Warn("abs: filterdata cache warm (%s) was degraded; the first request will rebuild it", aud)
	}
	if _, err := h.rebuildSeriesBooks(aud); err != nil {
		cacheLog.Warn("abs: series cache warm (%s) failed; the first request will rebuild it: %v", aud, err)
		return
	}
	cacheLog.Info("abs: filterdata and series caches (%s) warmed in %dms", aud, time.Since(started).Milliseconds())
}

// absFilterGroup splits an ABS filter token into its group and decoded value.
//
// The encoding is base64 of the raw value; ABS uses standard encoding but a value
// can arrive unpadded or URL-safe depending on the client, so both are attempted
// before giving up. A token that does not decode is reported as not-ok rather than
// silently treated as a literal — guessing here would reintroduce the very bug this
// function exists to fix, one level down.
func absFilterGroup(raw string) (group, value string, ok bool) {
	dot := strings.Index(raw, ".")
	if dot <= 0 || dot == len(raw)-1 {
		return "", "", false
	}
	group, enc := raw[:dot], raw[dot+1:]
	// AudioBooth builds its query with URLComponents.queryItems, which leaves '+'
	// literal, and the query parser reads a literal '+' as a space. So a value whose
	// base64 contains '+' ("Seán O’Brien" -> "U2XDoW4gT+KAmUJyaWVu") arrives with a
	// space in it, failed every alphabet below, and served an empty page. A space
	// is never valid base64, so mapping it back to '+' cannot misread a real token.
	// Found by the AudioBooth decode proof (tests/audiobooth-decode), 2026-09-25.
	enc = strings.ReplaceAll(enc, " ", "+")
	for _, dec := range []*base64.Encoding{
		base64.StdEncoding, base64.RawStdEncoding,
		base64.URLEncoding, base64.RawURLEncoding,
	} {
		if b, err := dec.DecodeString(enc); err == nil {
			return group, string(b), true
		}
	}
	return "", "", false
}

// filteredItems serves GET /items?filter=<group>.<base64 value>.
//
// 🔴 AN UNRECOGNISED FILTER RETURNS AN EMPTY PAGE, NOT THE WHOLE LIBRARY.
//
// That is the entire point of this function and it is worth being explicit about,
// because "ignore what you do not understand" is the intuitive choice and it is
// what produced the bug: an unimplemented filter fell through and answered with
// all 34,280 books, which the client rendered as though it were the answer. Wrong
// data that looks like real data is strictly worse than no data — an empty series
// reads as "nothing here", while a full library under a series name reads as
// "these are the books in this series" and is simply false.
//
// Every unhandled filter is LOGGED with its group. The log is not decoration: no
// fixture in the corpus carries a filter, so the only way to learn which filters
// this client actually sends is to watch it send them. The next group to implement
// should be chosen from that log rather than from a list of what upstream supports.
func (h *Handler) filteredItems(c *gin.Context, raw string, p pageParams, resp *itemsPageResponse) {
	group, value, ok := absFilterGroup(raw)
	if !ok {
		slog.Warn("abs: undecodable item filter, serving empty page", "filter", logger.SanitizeLogValue(raw))
		respondJSON(c, http.StatusOK, resp)
		return
	}

	ids, status, ferr := h.filterGroupBookIDs(c, group, value)
	if ferr != nil {
		respondError(c, http.StatusInternalServerError, "could not list library items")
		return
	}
	if status != filterResolved {
		logUnresolvedFilter("items", group, value, status)
		respondJSON(c, http.StatusOK, resp)
		return
	}

	// collapseseries=1 applies to every filter EXCEPT a series drill-down, where
	// real ABS turns it off (getFilteredLibraryItems: filterGroup 'series').
	if group != "series" && wantsCollapseSeries(c) {
		h.collapsedFilteredItems(c, ids, p, resp)
		return
	}

	// Total is the size of the FILTERED set, not of the library. Reporting the
	// library total here makes the client page forever into empty results.
	resp.Total = len(ids)

	if p.Offset >= len(ids) {
		respondJSON(c, http.StatusOK, resp)
		return
	}
	end := p.Offset + p.Limit
	if p.Limit <= 0 || end > len(ids) {
		end = len(ids)
	}

	// A sort has to be applied to the WHOLE filtered set before the page is
	// cut out of it. Sorting after slicing would only order the rows already
	// on screen, which looks like it works on page 1 and is wrong everywhere
	// else.
	//
	// That costs a fetch of every book in the group instead of one page, so it
	// is paid only when a sort is actually requested. With no sort the group's
	// own order stands -- for a series that is reading sequence, which is a
	// better default than any field the client could ask for.
	//
	// Handler-side keys (authorNameLF, progress x3, random) are not Book fields,
	// so SortBooks cannot order them; they are ordered over the group's ids here,
	// the same way /items orders them over the whole library.
	if key := absHandlerSort(c.Query("sort")); key != "" {
		ordered, oerr := h.orderIDsByClientSort(c, key, ids, c.Query("desc") == "1")
		if oerr != nil {
			respondError(c, http.StatusInternalServerError, "could not sort library items")
			return
		}
		h.renderItemPage(c, ordered[p.Offset:end], resp)
		return
	}
	sortField := absSortField(c.Query("sort"))

	var (
		books []database.Book
		order []string
		err   error
	)
	if sortField == "" {
		order = ids[p.Offset:end]
		books, err = h.library.GetBooksByIDs(order)
	} else {
		var all []database.Book
		all, err = h.library.GetBooksByIDs(ids)
		if err == nil {
			database.SortBooks(all, sortField, c.Query("desc") != "1")
			if p.Offset < len(all) {
				hi := min(end, len(all))
				all = all[p.Offset:hi]
			} else {
				all = nil
			}
			books = all
			order = make([]string, len(books))
			for i := range books {
				order[i] = books[i].ID
			}
		}
	}
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not load library items")
		return
	}
	// GetBooksByIDs need not preserve the requested order, and both the group
	// order and the sorted order are meaningful, so it is restored explicitly
	// rather than trusted.
	pos := make(map[string]int, len(order))
	for i, id := range order {
		pos[id] = i
	}
	sort.SliceStable(books, func(a, b int) bool { return pos[books[a].ID] < pos[books[b].ID] })

	views, err := h.loadItemViews(c.Request.Context(), books)
	if err != nil {
		respondError(c, http.StatusInternalServerError, "could not build library items")
		return
	}
	for i := range views {
		resp.Results = append(resp.Results, h.minifiedItem(&views[i]))
	}
	respondJSON(c, http.StatusOK, resp)
}

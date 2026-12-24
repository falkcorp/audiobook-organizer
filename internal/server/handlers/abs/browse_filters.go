// file: internal/server/handlers/abs/browse_filters.go
// guid: bb2cd357-d7f1-4d95-a61d-676c82fdc680

package abs

import (
	"encoding/json"
	"strconv"
	"strings"

	"github.com/falkcorp/audiobook-organizer/internal/audience"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// ── ?filter=<group>.<base64 value> → the matching VISIBLE book ids ─────────
//
// ONE resolver for every surface that filters by group: /items (filteredItems)
// and the series tab (LibrarySeries). Keeping it in one place is what stops the
// tile and the drill-down from disagreeing.
//
// 🔴 WHAT WAS BROKEN (item-6 B1, 2026-09-19). Only series, authors and narrators
// were implemented; every other group the filter picker offers — genres, tags,
// languages, publishers, publishedDecades, progress — fell into the fail-empty
// default, so picking one showed "no books". Measured on prod: filter
// genres.<b64 "Fiction"> answered total 0 while search reported Fiction with
// numItems 1.
//
// Every attribute group matches on the SAME derivation the item mapper renders
// (genreList for genres, yearString for the decade, the raw Language/Publisher),
// so a book shown with a value is exactly a book the filter for that value finds.

// filterGroupStatus reports how a group resolved.
type filterGroupStatus int

const (
	filterResolved filterGroupStatus = iota
	// filterBadValue: the group is known but the value cannot name anything
	// (a non-numeric series id, an unknown progress state).
	filterBadValue
	// filterUnknownGroup: this server does not implement the group.
	filterUnknownGroup
)

// Progress filter values, as upstream ABS and AudioBooth spell them.
const (
	absProgressFinished    = "finished"
	absProgressInProgress  = "in-progress"
	absProgressNotStarted  = "not-started"
	absProgressNotFinished = "not-finished"
)

// filterGroupBookIDs resolves one decoded filter to book ids. For series the
// order is reading order; for every other group it is the visible-summary order
// (callers apply any requested sort themselves). The returned slice may be a
// shared cached grouping and must not be modified.
func (h *Handler) filterGroupBookIDs(c *gin.Context, group, value string) ([]string, filterGroupStatus, error) {
	value = strings.TrimSpace(value)
	aud := h.audienceOf(c)
	switch group {
	case "series":
		seriesID, err := strconv.Atoi(value)
		if err != nil {
			return nil, filterBadValue, nil
		}
		bySeries, err := h.seriesBooksCached(aud)
		if err != nil {
			return nil, filterResolved, err
		}
		// The SAME grouping the series list renders from, already in reading order.
		return bySeries[seriesID].bookIDs, filterResolved, nil
	case "authors":
		// The value is the author ID the /authors list published (strconv.Itoa of
		// the store's int id), not a name.
		authorID, err := strconv.Atoi(value)
		if err != nil {
			return nil, filterBadValue, nil
		}
		idx, err := h.contributorsCached(c.Request.Context(), aud)
		if err != nil {
			return nil, filterResolved, err
		}
		return idx.authorBooks[authorID], filterResolved, nil
	case "narrators":
		// Narrators are addressed by NAME: narratorID is base64 of the name, so the
		// decoded token is the name. Verified against the live client, which sent
		// narrators.<id from /narrators> and prod logged the decoded name.
		idx, err := h.contributorsCached(c.Request.Context(), aud)
		if err != nil {
			return nil, filterResolved, err
		}
		return idx.narratorBooks[value], filterResolved, nil
	case "genres":
		return h.visibleBooksMatching(aud, func(b *visibleBookAttrs) bool { return genreMatches(b.genre, value) })
	case "languages":
		return h.visibleBooksMatching(aud, func(b *visibleBookAttrs) bool {
			return b.language != nil && strings.EqualFold(strings.TrimSpace(*b.language), value)
		})
	case "publishers":
		return h.visibleBooksMatching(aud, func(b *visibleBookAttrs) bool {
			return b.publisher != nil && strings.EqualFold(strings.TrimSpace(*b.publisher), value)
		})
	case "publishedDecades", "decades":
		decade, err := strconv.Atoi(value)
		if err != nil {
			return nil, filterBadValue, nil
		}
		return h.visibleBooksMatching(aud, func(b *visibleBookAttrs) bool {
			return b.year != 0 && b.year/10*10 == decade
		})
	case "tags":
		return h.visibleTaggedBooks(aud, value)
	case "progress":
		return h.progressFilterBookIDs(c, value)
	}
	return nil, filterUnknownGroup, nil
}

// genreMatches reports whether a stored genre field carries value. The item
// mapper renders genres as genreList(Genre), and /filterdata offers the same
// parts (filterData splits the stored values the same way). The whole field
// is still accepted, for a client holding a choice an older server offered.
func genreMatches(raw *string, value string) bool {
	if raw == nil || value == "" {
		return false
	}
	if strings.EqualFold(strings.TrimSpace(*raw), value) {
		return true
	}
	for _, part := range genreList(raw) {
		if strings.EqualFold(part, value) {
			return true
		}
	}
	return false
}

// bookYear mirrors yearString: the audiobook release year, else the print year;
// 0 means unknown.
func bookYear(release, print *int) int {
	if release != nil && *release != 0 {
		return *release
	}
	if print != nil {
		return *print
	}
	return 0
}

// visibleBookAttrs is one visible book's filterable attributes, projected once.
type visibleBookAttrs struct {
	id        string
	genre     *string
	language  *string
	publisher *string
	year      int
}

// visibleAttrIndex is the cached projection: every visible book, in summary
// order, with the attributes the filters test. Immutable once published.
type visibleAttrIndex struct {
	books []visibleBookAttrs
	ids   []string
}

// absAttrIndexTTL matches the series grouping: filters see library changes
// within the same window the series and contributor tabs do.
const absAttrIndexTTL = absSeriesBooksCacheTTL

// visibleAttrs returns the cached visible-book attribute index, building it on
// a miss (concurrent misses share one build).
//
// 🔴 WHY CACHED (review W6): uncached, every filter request — and every PAGE of
// a filtered list, since the client pages through it — walked the visible
// summaries AND the whole BookCore projection of the library. The index is
// built from one such pass and then serves every group and every page from
// memory until it expires.
//
// Keyed on the library-generation counter as well as the TTL: CreateBook,
// UpdateBook and DeleteBook bump it, so a book edit (a genre fixed, a book
// organized or deleted) invalidates the index on the next request instead of
// serving a stale drill-down for up to the TTL. The TTL remains as the bound
// for writes that do not bump the counter.
func (h *Handler) visibleAttrs(aud audience.Audience) (*visibleAttrIndex, error) {
	gen, _ := database.LibraryGenerationOf(h.library)
	genNow := gen.Value()
	view := h.viewOf(aud)
	h.attrIndexMu.Lock()
	idx, at, builtGen := h.attrIndex[view], h.attrIndexAt[view], h.attrIndexGen[view]
	h.attrIndexMu.Unlock()
	if idx != nil && builtGen == genNow && h.now().Sub(at) < absAttrIndexTTL {
		return idx, nil
	}
	v, err, _ := h.attrIndexSF.Do("attr-index/"+view.String(), func() (any, error) {
		// Read the generation BEFORE building: a write racing the build then
		// leaves the published index keyed to the older value, so the next
		// request rebuilds rather than trusting a possibly-stale index.
		startGen := gen.Value()
		built, err := h.buildVisibleAttrs(aud)
		if err != nil {
			return nil, err
		}
		h.attrIndexMu.Lock()
		setView(&h.attrIndex, view, built)
		setView(&h.attrIndexAt, view, h.now())
		setView(&h.attrIndexGen, view, startGen)
		h.attrIndexMu.Unlock()
		return built, nil
	})
	if err != nil {
		return nil, err
	}
	return v.(*visibleAttrIndex), nil
}

// buildVisibleAttrs makes one visible-summary pass and one chunked BookCore
// walk. The per-row work is a map lookup and a copy of four fields — no DB,
// network or hashing per item — so it is a plain loop, not a worker pool.
func (h *Handler) buildVisibleAttrs(aud audience.Audience) (*visibleAttrIndex, error) {
	summaries, err := h.visibleBookSummaries(absItemFilterBase(aud))
	if err != nil {
		return nil, err
	}
	pos := make(map[string]int, len(summaries))
	idx := &visibleAttrIndex{
		books: make([]visibleBookAttrs, len(summaries)),
		ids:   make([]string, len(summaries)),
	}
	for i := range summaries {
		pos[summaries[i].ID] = i
		idx.books[i].id = summaries[i].ID
		idx.ids[i] = summaries[i].ID
	}
	const chunk = 5000
	for offset := 0; ; offset += chunk {
		page, err := h.library.GetAllBooksCore(chunk, offset)
		if err != nil {
			return nil, err
		}
		for i := range page {
			j, ok := pos[page[i].ID]
			if !ok {
				continue
			}
			b := &idx.books[j]
			b.genre, b.language, b.publisher = page[i].Genre, page[i].Language, page[i].Publisher
			b.year = bookYear(page[i].AudiobookReleaseYear, page[i].PrintYear)
		}
		if len(page) < chunk {
			break
		}
	}
	return idx, nil
}

// visibleGenreCounts counts the genre field over the books aud sees, in the
// shape GetGenreCounts reports for the whole library (raw field -> books). The
// /filterdata document uses it for every audience but the owner's, so a genre
// count never says how many hidden or explicit books exist.
func (h *Handler) visibleGenreCounts(aud audience.Audience) (map[string]int, error) {
	idx, err := h.visibleAttrs(aud)
	if err != nil {
		return nil, err
	}
	counts := map[string]int{}
	for i := range idx.books {
		if g := idx.books[i].genre; g != nil && *g != "" {
			counts[*g]++
		}
	}
	return counts, nil
}

// visibleIDs returns the ids of every book the ABS surface shows, in summary
// order (from the cached index). Same predicate as /items (absItemFilterBase),
// so a filter can never surface a book the library tab hides. The slice is
// shared and must not be modified.
func (h *Handler) visibleIDs(aud audience.Audience) ([]string, error) {
	idx, err := h.visibleAttrs(aud)
	if err != nil {
		return nil, err
	}
	return idx.ids, nil
}

// visibleBooksMatching returns the visible books match accepts, from the index.
func (h *Handler) visibleBooksMatching(aud audience.Audience, match func(b *visibleBookAttrs) bool) ([]string, filterGroupStatus, error) {
	idx, err := h.visibleAttrs(aud)
	if err != nil {
		return nil, filterResolved, err
	}
	out := make([]string, 0)
	for i := range idx.books {
		if match(&idx.books[i]) {
			out = append(out, idx.books[i].id)
		}
	}
	return out, filterResolved, nil
}

// visibleTaggedBooks resolves a tag through the tag index. Note the item DTO
// renders `tags: []` and /filterdata offers no tags today, so no client picker
// currently produces this filter; it is answered from the real tag index so
// that a client that sends one gets the right books rather than none.
func (h *Handler) visibleTaggedBooks(aud audience.Audience, tag string) ([]string, filterGroupStatus, error) {
	if tag == "" {
		return nil, filterBadValue, nil
	}
	tagged, err := h.library.GetBooksByTag(tag)
	if err != nil {
		return nil, filterResolved, err
	}
	set := make(map[string]struct{}, len(tagged))
	for _, id := range tagged {
		set[id] = struct{}{}
	}
	visible, err := h.visibleIDs(aud)
	if err != nil {
		return nil, filterResolved, err
	}
	return keepIDs(visible, func(id string) bool { _, ok := set[id]; return ok }), filterResolved, nil
}

// progressFilterRow is the subset of a mediaProgress row the server-side
// progress readers (the progress filter, the Continue Listening shelf) read.
type progressFilterRow struct {
	LibraryItemID             string  `json:"libraryItemId"`
	IsFinished                bool    `json:"isFinished"`
	HideFromContinueListening bool    `json:"hideFromContinueListening"`
	CurrentTime               float64 `json:"currentTime"`
	Progress                  float64 `json:"progress"`
	LastUpdate                int64   `json:"lastUpdate"`

	// storedBookID is the book the row was rendered from, when the provider
	// carries it (mediaProgressDTO.bookID). "" means only LibraryItemID names
	// the book, and the caller must resolve it.
	storedBookID string
}

// started reports a row the user has begun and not finished: ABS's
// "in-progress" (currentTime or progress > 0, and not finished).
func (r progressFilterRow) started() bool {
	return !r.IsFinished && (r.CurrentTime > 0 || r.Progress > 0)
}

// decodeProgressRow reads one row of UserDataProvider.MediaProgress. The
// production provider's rows are mediaProgressDTOs and carry the book they were
// rendered from, so no JSON round trip and no sync-keyspace lookup is needed;
// any other provider's row is decoded from its wire shape and leaves
// storedBookID empty. ok=false is a row with no usable libraryItemId.
func decodeProgressRow(raw any) (progressFilterRow, bool) {
	if dto, typed := raw.(mediaProgressDTO); typed && dto.bookID != "" {
		return progressFilterRow{
			LibraryItemID: dto.LibraryItemID, IsFinished: dto.IsFinished,
			HideFromContinueListening: dto.HideFromContinueListening,
			CurrentTime:               dto.CurrentTime, Progress: dto.Progress,
			LastUpdate: dto.LastUpdate, storedBookID: dto.bookID,
		}, true
	}
	buf, err := json.Marshal(raw)
	if err != nil {
		return progressFilterRow{}, false
	}
	var row progressFilterRow
	if err := json.Unmarshal(buf, &row); err != nil || row.LibraryItemID == "" {
		return progressFilterRow{}, false
	}
	return row, true
}

// progressFilterBookIDs implements ABS's per-user progress filter:
//
//	finished      isFinished
//	in-progress   started (currentTime or progress > 0) and not finished
//	not-started   no started-or-finished progress row
//	not-finished  not finished (includes not-started)
//
// The user's progress list comes from the same complete provider /api/me uses.
// Unlike a sort, a filter must NOT degrade silently on a provider error: an empty
// "finished" shelf would read as "you have finished nothing", so it is an error.
func (h *Handler) progressFilterBookIDs(c *gin.Context, state string) ([]string, filterGroupStatus, error) {
	switch state {
	case absProgressFinished, absProgressInProgress, absProgressNotStarted, absProgressNotFinished:
	default:
		return nil, filterBadValue, nil
	}
	visible, err := h.visibleIDs(h.audienceOf(c))
	if err != nil {
		return nil, filterResolved, err
	}
	finished := map[string]struct{}{}
	started := map[string]struct{}{}
	user, ok := servermiddleware.CurrentUser(c)
	if ok && user != nil && h.userData != nil {
		rows, err := h.userData.MediaProgress(user.ID)
		if err != nil {
			return nil, filterResolved, err
		}
		for _, raw := range rows {
			row, ok := decodeProgressRow(raw)
			if !ok {
				continue
			}
			bookID := row.storedBookID
			if bookID == "" {
				id, rerr := h.bookIDForSyncID(row.LibraryItemID)
				if rerr != nil {
					return nil, filterResolved, rerr
				}
				bookID = id
			}
			if bookID == "" {
				continue
			}
			if row.IsFinished {
				finished[bookID] = struct{}{}
			} else if row.started() {
				started[bookID] = struct{}{}
			}
		}
	}
	in := func(m map[string]struct{}) func(string) bool {
		return func(id string) bool { _, ok := m[id]; return ok }
	}
	switch state {
	case absProgressFinished:
		return keepIDs(visible, in(finished)), filterResolved, nil
	case absProgressInProgress:
		return keepIDs(visible, in(started)), filterResolved, nil
	case absProgressNotStarted:
		return keepIDs(visible, func(id string) bool { return !in(finished)(id) && !in(started)(id) }), filterResolved, nil
	default: // not-finished
		return keepIDs(visible, func(id string) bool { return !in(finished)(id) }), filterResolved, nil
	}
}

// keepIDs returns the ids keep accepts, in order, as a new slice.
func keepIDs(ids []string, keep func(string) bool) []string {
	out := make([]string, 0)
	for _, id := range ids {
		if keep(id) {
			out = append(out, id)
		}
	}
	return out
}

// logUnresolvedFilter records a filter answered with an empty page. The log is
// how the next group to implement gets chosen: no fixture carries these, so
// watching the client send them is the only oracle.
func logUnresolvedFilter(surface, group, value string, status filterGroupStatus) {
	reason := "unimplemented filter group"
	if status == filterBadValue {
		reason = "filter value does not name anything in its group"
	}
	clientSortLog.Warn("abs: %s filter served an empty page: reason=%s group=%s value=%s",
		surface, reason, logger.SanitizeLogValue(group), logger.SanitizeLogValue(value))
}

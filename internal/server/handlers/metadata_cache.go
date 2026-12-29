// file: internal/server/handlers/metadata_cache.go
// guid: d4e5f6a7-b8c9-0d1e-2f3a-4b5c6d7e8f9a

// Package handlers contains extracted HTTP handler types for the audiobook
// organizer server. MetadataCacheHandler covers the persistent metadata-cache
// query endpoints (cached candidates list, cache review, batch-apply-cached,
// clear-no-match).

package handlers

import (
	"context"
	"crypto/sha256"
	"encoding/binary"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/audience"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"log/slog"
	"net/http"
	"sort"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/applycap"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/gin-gonic/gin"
)

// reviewListConcurrency bounds the concurrent cached-candidate reads when
// building the review listing. These are store reads, not network calls, and
// this runs inline on a user-facing request — a small fixed pool, not
// runtime.NumCPU(), so one large listing cannot starve the rest of the server.
const reviewListConcurrency = 8

// defaultReviewPageSize bounds a review-listing request that does not explicitly
// ask for everything. limit=0/absent used to mean "return every row", measured
// at 34.8s and 18.4s in production while a library.scan ran concurrently; a
// caller that forgets to page (or a stray curl) must not pay for the whole cache.
// A caller that genuinely needs the whole set sends all=true.
const defaultReviewPageSize = 200

// Values of `bucket` on GET /metadata/cache/review, and the per-row statuses
// the unreviewable bucket serves. The statuses name WHY a row has nothing to
// review, one per counter in the summary, so a client can filter the list by
// the same cause the chip it clicked counts:
//
//	no_candidates          -> unreviewable_by_cause.no_candidates
//	resolved_no_candidates -> resolved_no_candidates
//	decode_error           -> errors (and unreviewable_by_cause.decode_errors)
//	identity_stale         -> unreviewable_by_cause.identity_stale
//
// Orphaned rows (the book is gone) are never listed: there is no book to show.
const (
	reviewBucketReviewable   = "reviewable"
	reviewBucketUnreviewable = "unreviewable"
	reviewBucketAny          = "any"

	unreviewableStatusNoCandidates         = "no_candidates"
	unreviewableStatusResolvedNoCandidates = "resolved_no_candidates"
	unreviewableStatusDecodeError          = "decode_error"
	unreviewableStatusIdentityStale        = "identity_stale"
	// unreviewableStatusOutsideView: the row's book is outside the library's
	// default view (not the primary version, in the trash, or quarantined), the
	// scope the ident chips count. The row is kept, never deleted, and listed
	// under its own chip so the panel's counts add up; it is NOT part of
	// `unreviewable` (nothing is wrong with it, it is simply out of scope).
	unreviewableStatusOutsideView = "outside_view"
)

// reviewStatusAutoFilled is the book review status PR B writes for a book whose
// empty fields were filled automatically. It is a string constant here, not
// the database one, because B may not have merged yet; whichever lands second
// adapts. It counts as applied for "stop asking".
const reviewStatusAutoFilled = "auto_filled"

// reviewViewIndex is the retired `view` value that used to serve every row of
// the bucket with the large candidate fields stripped, for the Review page to
// filter in the browser. The page asks the server for one filtered page
// (reviewViewPage) instead, and this value answers 410 Gone.
const reviewViewIndex = "index"

// slowReviewListing is the handler-time threshold past which
// GetCacheReviewResults logs a WARN with enough context to correlate the slow
// request with what else the server was doing.
const slowReviewListing = 5 * time.Second

// MetadataCacheBookStore is the narrow persistence interface required by
// MetadataCacheHandler. It also satisfies metabatch.BookFilesGetter so that
// BuildCandidateBookInfo can be called with the same store value.
type MetadataCacheBookStore interface {
	GetBookByID(id string) (*database.Book, error)
	// GetBooksByIDs fetches many books in one store call, preserving input
	// order. The review listing is served over the whole pending set (the lane
	// sends all=true) and previously did two GetBookByID point reads per entry.
	GetBooksByIDs(ids []string) ([]database.Book, error)
	UpdateBook(id string, book *database.Book) (*database.Book, error)
	// ModifyBook is the column-scoped read-modify-write ClearMetadataNoMatch
	// uses (database.BookMutator.ModifyBook).
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	// GetBookFilesForIDsCore is the batch file read the review listing's
	// loader uses (loadCacheRows): one call per chunk of books instead of a
	// GetBookFiles range scan per book, read once and shared by the legacy
	// filter, the search-title resolver and the row's book info.
	GetBookFilesForIDsCore(bookIDs []string) (map[string][]database.BookFileCore, error)
	// SearchQueryReader is everything metabatch.ResolveCandidateSearchQueryMemo
	// reads to decide whether a stale row is one a refetch would actually
	// search (cacheRowStale): the book's files (also metabatch.BookFilesGetter
	// for BuildCandidateBookInfo), its live authors, the other rows in its
	// folder (metabatch.SkipKindSiblingPart), and the import paths, read from
	// THIS store so a folder that is an import root is never listed.
	metabatch.SearchQueryReader
	// RejectedCandidateReader reads the owner's candidate rejections, which
	// decide whether a book with a deferred fallback lookup still has no
	// usable candidate (the review page's "deferred" chip;
	// metabatch.NoUsableCandidate).
	metabatch.RejectedCandidateReader
}

// ActiveOpsLister is the shape of database.Store's ListActiveOperationsV2. It
// is a func, not an interface method on MetadataCacheBookStore, because the
// only consumer is a diagnostic log attribute: the wiring closes over the real
// store instead of widening the handler's persistence interface for it.
type ActiveOpsLister func() ([]database.OperationV2Row, error)

// LibraryScanActive reports whether a "library.scan" op is currently queued or
// running. Diagnostic only: a nil lister or a lookup error is reported as "not
// scanning" rather than aborting or erroring the caller.
//
// No status filter here: ListActiveOperationsV2's contract already restricts
// its rows to queued/running, and re-checking would let this silently diverge
// from the store if that contract ever changed.
func LibraryScanActive(list ActiveOpsLister) bool {
	if list == nil {
		return false
	}
	active, err := list()
	if err != nil {
		return false
	}
	for _, op := range active {
		if op.DefID == "library.scan" {
			return true
		}
	}
	return false
}

// ScanActiveLogAttrs returns the slog key/value pair for the slow-request
// WARN's library_scan_active attribute, or nil when scanActive is nil so the
// attribute is omitted rather than reported as a false "not scanning".
func ScanActiveLogAttrs(scanActive func() bool) []any {
	if scanActive == nil {
		return nil
	}
	return []any{"library_scan_active", scanActive()}
}

// MetadataCacheFetchService is the narrow interface required for the
// metadata cache query and apply operations.
type MetadataCacheFetchService interface {
	ListCachedSummaries(ctx context.Context) ([]metafetch.MetadataCacheSummary, error)
	GetCachedCandidates(bookID string) (*metafetch.MetadataCandidateCache, bool, error)
	ApplyMetadataCandidate(id string, candidate metafetch.MetadataCandidate, fields []string) (*metafetch.FetchMetadataResponse, error)
	InvalidateCachedCandidates(bookID string) error

	// ApplyMetadataFileIO runs the slow post-apply file work: cover-art
	// embedding, tag writing and (when enabled) renaming. Gated in prod by
	// auto_write_tags_on_apply / auto_rename_on_apply.
	//
	// A non-nil error means the file work did not fully land -- most often the
	// rename failed. It does NOT mean nothing happened: rows for renames that
	// did succeed are already persisted, so callers report the database apply
	// as successful and flag only the file side.
	//
	// intent says whether a person asked for it on this one book
	// (metafetch.Interactive) or a batch did (metafetch.Unattended): an
	// unattended job writes none of a retired book's files.
	ApplyMetadataFileIO(ctx context.Context, id string, intent metafetch.FetchIntent) error
	// WriteBackMetadataForBook writes the book's current DB metadata into the
	// audio files themselves and returns the number of files written.
	// intent is ApplyMetadataFileIO's.
	WriteBackMetadataForBook(id string, intent metafetch.FetchIntent, segmentFilter ...[]string) (int, error)
}

// MetadataCacheHandler handles the persistent metadata-cache HTTP endpoints.
type MetadataCacheHandler struct {
	store MetadataCacheBookStore
	// outcomes feeds the per-stage-group failed chips; nil leaves them at zero.
	outcomes outcomes.Reader
	svc      MetadataCacheFetchService
	// fileIOPool schedules the audio-tag / cover-art file work off the request
	// path. May be nil; when it is, BatchApplyFromCache logs at warn rather
	// than skipping silently (see the comment in BatchApplyFromCache).
	fileIOPool FileIOPool
	// ops enqueues the background apply op. When nil, BatchApplyFromCache
	// reports 503 rather than silently falling back to an inline apply: an
	// inline fallback would be a second implementation that only ever ran in
	// tests, so the tested path and the shipped path would diverge.
	ops OpEnqueuer
	// scanActive reports whether a library.scan is queued or running, for the
	// slow-request WARN in GetCacheReviewResults. May be nil; the attribute is
	// then omitted. Injected at wiring time as a closure over the real store so
	// MetadataCacheBookStore does not grow a method only a log line reads.
	scanActive func() bool
	// permHolds answers whether the caller holds a permission the route does not
	// require (library.organize, for the apply's rename). nil holds nothing.
	permHolds PermissionHolds
	// reviewSnap holds the expensive part of the review listing between
	// requests (metadata_cache_snapshot.go). nil on a handler built as a
	// struct literal; GetCacheReviewResults then loads the rows per request.
	reviewSnap *reviewSnapshotCache
	// batches holds the running totals of chunked bulk applies
	// (applycap.BatchLedger); use batchLedger(), which creates it lazily.
	batches     *applycap.BatchLedger
	batchesOnce sync.Once
	// reviewBuilder builds the review snapshot, incrementally over the
	// previous one when the store's change logs allow.
	reviewBuilder *reviewSnapshotBuilder
	// booksChangedSince is the store's library change log
	// (database.BooksChangedSince), through which a review request learns
	// which of the snapshot's books to re-read; nil when the store has none,
	// and every request then re-reads every book.
	booksChangedSince changedSinceFunc
	// reviewQuery caches the server-side review query's evaluations
	// (view=page, metadata_cache_query.go). nil on a handler built as a
	// struct literal; every view=page request is then evaluated afresh.
	reviewQuery *reviewQueryCache
	// reviewQueryOthers is reviewQuery for everyone but the owner. It holds one
	// audience's lists at a time, and is separate so their requests never evict
	// the owner's.
	reviewQueryOthers *reviewQueryCache
}

// OpEnqueuer is the slice of the v2 operations registry this handler needs:
// enqueue a definition with params, get an op id back immediately.
type OpEnqueuer interface {
	EnqueueOp(ctx context.Context, defID string, params any, opts ...opsregistry.EnqueueOption) (string, error)
}

// chunkDigest identifies what one batch chunk asks the op to do: its books
// (order-independent), the apply mode, write-back, and the pins (canonical JSON:
// map keys sorted by encoding/json). A resend must match all of it, so a
// "resend" that changes any of them is refused rather than answered with the
// first send's op. Every input is length-prefixed, so ids that contain NUL (or
// any separator) cannot collide with another split of the same bytes.
func chunkDigest(ids []string, mode string, writeBack bool, pins map[string]metafetch.CandidatePin) string {
	sorted := append([]string(nil), ids...)
	sort.Strings(sorted)
	sum := sha256.New()
	put := func(v string) {
		var n [8]byte
		binary.BigEndian.PutUint64(n[:], uint64(len(v)))
		sum.Write(n[:])
		sum.Write([]byte(v))
	}
	put(mode)
	put(strconv.FormatBool(writeBack))
	pinJSON, _ := json.Marshal(pins) // a map of plain structs: cannot fail
	put(string(pinJSON))
	put(strconv.Itoa(len(sorted)))
	for _, id := range sorted {
		put(id)
	}
	return hex.EncodeToString(sum.Sum(nil))
}

// batchLedger returns the cross-request cap ledger, creating it on first use
// so a handler built as a struct literal (tests) still has one.
func (h *MetadataCacheHandler) batchLedger() *applycap.BatchLedger {
	h.batchesOnce.Do(func() {
		if h.batches == nil {
			h.batches = applycap.NewBatchLedger(30*time.Minute, 1024, 16)
		}
	})
	return h.batches
}

// PermissionHolds reports whether the request's caller holds p, writing no
// response. The server passes its route middleware's semantics (auth disabled,
// first-run bypass, core identity).
type PermissionHolds func(c *gin.Context, p auth.Permission) bool

// SetPermissionHolds wires how the handler asks whether the caller holds a
// permission the route does not require. nil holds nothing: a handler the
// server did not wire never renames files on a caller's say-so.
func (h *MetadataCacheHandler) SetPermissionHolds(holds PermissionHolds) { h.permHolds = holds }

// mayOrganize reports whether the caller holds library.organize.
// BatchApplyFromCache requires only library.edit_metadata, which does not grant
// the right to rename files.
func (h *MetadataCacheHandler) mayOrganize(c *gin.Context) bool {
	return h.permHolds != nil && h.permHolds(c, auth.PermLibraryOrganize)
}

// NewMetadataCacheHandler constructs a MetadataCacheHandler.
//
// fileIOPool may be nil (tests, or a server built without a pool). Callers must
// pass a nil INTERFACE, not a typed-nil pointer, or the nil guards below become
// false-negatives — see the wiring in wire_handlers.go.
//
// scanActive may be nil; the slow-request WARN then omits library_scan_active.
func NewMetadataCacheHandler(store MetadataCacheBookStore, svc MetadataCacheFetchService, fileIOPool FileIOPool, ops OpEnqueuer, scanActive func() bool) *MetadataCacheHandler {
	h := &MetadataCacheHandler{store: store, svc: svc, fileIOPool: fileIOPool, ops: ops, scanActive: scanActive}
	if store != nil && svc != nil {
		b := newReviewSnapshotBuilder(store, svc)
		if g, ok := database.AsCapability[metadataCacheGenerationReader](store); ok {
			b.cacheGen = g.MetadataCacheGeneration
			metadataCacheLog.Info("review snapshot: metadata-cache write counter resolved; cache writes trigger a rebuild")
		} else {
			metadataCacheLog.Info("review snapshot: store has no metadata-cache write counter; only apply/clear marks, idle and age trigger a rebuild")
		}
		if c, ok := database.AsCapability[database.MetadataCacheChangeLogProvider](store); ok {
			b.cacheChangedSince = c.MetadataCacheChangedSince
		}
		if g, tracked := database.LibraryGenerationOf(store); tracked {
			b.bookGen = g.Value
		}
		if c, ok := database.AsCapability[database.BookChangeLogProvider](store); ok {
			b.booksChangedSince = c.BooksChangedSince
			h.booksChangedSince = c.BooksChangedSince
		}
		if b.cacheChangedSince != nil && b.booksChangedSince != nil {
			metadataCacheLog.Info("review snapshot: both change logs resolved; rebuilds are incremental and requests re-read only changed books")
		} else {
			metadataCacheLog.Info("review snapshot: a change log is missing (cache=%v books=%v); every rebuild is full and every request re-reads every book", b.cacheChangedSince != nil, b.booksChangedSince != nil)
		}
		h.reviewBuilder = b
		h.reviewSnap = newReviewSnapshotCache(b.build, b.cacheGen)
		h.reviewQuery = newReviewQueryCache()
		h.reviewQueryOthers = newReviewQueryCache()
	}
	return h
}

// metadataCacheGenerationReader is database.PebbleStore's metadata-cache
// generation, resolved through any store decorators (AsCapability). The
// review snapshot rebuilds when it moves.
type metadataCacheGenerationReader interface {
	MetadataCacheGeneration() uint64
}

// reviewSnapshot returns the review rows: the cached snapshot when the
// handler has one (see reviewSnapshotCache.get), else a fresh full load.
func (h *MetadataCacheHandler) reviewSnapshot(ctx context.Context) (*reviewSnapshot, error) {
	if h.reviewSnap != nil {
		return h.reviewSnap.get(ctx)
	}
	return newReviewSnapshotBuilder(h.store, h.svc).build(ctx, nil)
}

// reviewSnapshotNoWait is reviewSnapshot for a request that answers 503 +
// Retry-After rather than waiting on the cold build (the selection check).
func (h *MetadataCacheHandler) reviewSnapshotNoWait(ctx context.Context) (*reviewSnapshot, error) {
	if h.reviewSnap != nil {
		return h.reviewSnap.getNoWait(ctx)
	}
	return newReviewSnapshotBuilder(h.store, h.svc).build(ctx, nil)
}

// WarmReviewSnapshot builds the review snapshot now, under ctx (the server's
// lifetime context, which also parents every later background rebuild), so
// the first visit after a restart does not wait for it. A no-op on a handler
// without a snapshot cache.
func (h *MetadataCacheHandler) WarmReviewSnapshot(ctx context.Context) error {
	if h.reviewSnap == nil {
		return nil
	}
	return h.reviewSnap.warm(ctx)
}

// SetBackgroundRunner makes ctx (the server's lifetime context) the parent of
// the review snapshot's background rebuilds, and run the way they start --
// the server passes its tracked background group, so shutdown waits for a
// rebuild rather than closing the store under it.
//
// run reports whether it started fn; it refuses once the server is stopping,
// and the build then fails with errReviewBuildNotStarted instead of hanging.
func (h *MetadataCacheHandler) SetBackgroundRunner(ctx context.Context, run func(fn func()) bool) {
	if h.reviewSnap == nil {
		return
	}
	h.reviewSnap.setBackground(ctx, run)
}

// InvalidateReviewSnapshot marks the review listing's snapshot dirty, so the
// next review request starts a rebuild. Book-level changes (status, apply,
// deletion) never need it -- every request re-reads the books -- but a
// change to what the metadata cache holds does.
func (h *MetadataCacheHandler) InvalidateReviewSnapshot() {
	h.reviewSnap.invalidate()
}

// ListCachedCandidates handles GET /api/v1/audiobooks/metadata/cached.
//
// Optional query params: status=pending|matched, limit, offset.
// limit=0 means "return all rows". GetCacheReviewResults below no longer
// matches this: it caps an unpaged request unless all=true is sent.
func (h *MetadataCacheHandler) ListCachedCandidates(c *gin.Context) {
	if h.store == nil || h.svc == nil {
		httputil.RespondWithInternalError(c, "metadata service not initialized")
		return
	}

	// limit and offset were accepted-and-ignored until 2026-09-09: the handler
	// never read them, so `?limit=5` returned all 40,485 rows and a 7.35 MB body.
	//
	// The default is 0 = "return all rows" rather than some page size. That was
	// originally justified by "the only caller sends no limit and consumes the
	// whole list", which stopped being true hours later: the sole caller now
	// asks for limit=1 and reads only `total`. The default stays anyway, for a
	// reason that does not depend on any caller — this is a published endpoint
	// whose historical contract is "unpaged", and quietly capping it would turn
	// an existing client's complete list into a silently truncated one with no
	// error to notice. New callers should pass an explicit limit.
	limit := httputil.ParseQueryInt(c, "limit", 0)
	offset := httputil.ParseQueryInt(c, "offset", 0)
	if limit < 0 {
		limit = 0
	}
	if offset < 0 {
		offset = 0
	}

	summaries, err := h.svc.ListCachedSummaries(c.Request.Context())
	if err != nil {
		httputil.InternalError(c, "failed to list metadata cache", err)
		return
	}

	statusFilter := c.Query("status")
	freshCutoff := time.Now().Add(-database.MetadataCacheTTL)

	// Resolve every summary's book before filtering. This is required for
	// CORRECTNESS, not just speed: review_status lives on the BOOK, not on the
	// cache summary, so `status=pending&limit=5` must return five PENDING rows,
	// which cannot be assembled without resolving every candidate row's book.
	//
	// Only the title and review status are read, through the memdb-backed
	// BookListingFieldsReader (one pointer read per row). This used to be
	// GetBooksByIDs -- two Pebble point reads and a full JSON decode per book,
	// 40-56k books per request -- and before that a GetBookByID per summary.
	bookIDs := make([]string, 0, len(summaries))
	for _, sum := range summaries {
		bookIDs = append(bookIDs, sum.BookID)
	}
	fields := h.cachedListingFields(bookIDs)
	hidden, err := audiobooks.HiddenFrom(c.Request.Context(), h.store)
	if err != nil {
		httputil.InternalError(c, "failed to list metadata cache", err)
		return
	}

	// Filter first, then paginate. `total` below is the size of the FILTERED
	// set, not of the returned page -- a UI rendering "showing 5 of N" needs N
	// to be what it could page through. Only the returned page is turned into
	// response rows: the Library chip asks for limit=1 and reads `total`, and
	// building a map per row for 56k rows to send one was most of what was left.
	type cachedRow struct {
		sum          metafetch.MetadataCacheSummary
		title        string
		reviewStatus string
	}
	filtered := make([]cachedRow, 0, len(summaries))
	for _, sum := range summaries {
		f, ok := fields[sum.BookID]
		if !ok || hidden.Has(sum.BookID) {
			// A cache row that outlived its book, or one the caller may not see.
			continue
		}
		switch statusFilter {
		case "pending":
			if f.MetadataReviewStatus != "" && f.MetadataReviewStatus != "pending" {
				continue
			}
		case "matched":
			if f.MetadataReviewStatus != "matched" {
				continue
			}
		case reviewStatusAutoFilled:
			if f.MetadataReviewStatus != reviewStatusAutoFilled {
				continue
			}
		case "applied":
			// Every status that counts as applied (reviewRowStatus).
			if f.MetadataReviewStatus != "matched" && f.MetadataReviewStatus != "audio_confirmed" &&
				f.MetadataReviewStatus != reviewStatusAutoFilled {
				continue
			}
		}
		filtered = append(filtered, cachedRow{sum: sum, title: f.Title, reviewStatus: f.MetadataReviewStatus})
	}

	total := len(filtered)

	// Page the filtered set. The order is the one ListMetadataCacheKeys
	// establishes (FetchedAt descending, book id breaking ties), which is total
	// and stable -- without that tiebreak two rows sharing a timestamp could swap
	// between calls and a paging client would see one twice and miss the other.
	pageRows := filtered
	if offset >= len(pageRows) {
		pageRows = nil
	} else {
		pageRows = pageRows[offset:]
	}
	if limit > 0 && limit < len(pageRows) {
		pageRows = pageRows[:limit]
	}
	page := make([]gin.H, 0, len(pageRows))
	for _, r := range pageRows {
		page = append(page, gin.H{
			"book_id":         r.sum.BookID,
			"fetched_at":      r.sum.FetchedAt,
			"candidate_count": r.sum.CandidateCount,
			"is_fresh":        r.sum.FetchedAt.After(freshCutoff),
			"title":           r.title,
			"review_status":   r.reviewStatus,
		})
	}

	httputil.RespondWithOK(c, gin.H{"entries": page, "total": total})
}

// cachedListingFields resolves the title and review status of every id. It
// reads through database.BookListingFieldsReader when the store has it
// (memdb-backed); otherwise, or when that read fails, it falls back to one
// GetBooksByIDs batch plus a point read for any id the batch missed -- the
// path this handler always took before, kept so a partial failure degrades
// rather than dropping rows.
func (h *MetadataCacheHandler) cachedListingFields(ids []string) map[string]database.BookListingFields {
	if r, ok := database.AsCapability[database.BookListingFieldsReader](h.store); ok {
		out, err := r.GetBookListingFields(ids)
		if err == nil {
			return out
		}
		slog.Warn("ListCachedCandidates listing-fields read failed; falling back to book reads", "err", err)
	}
	out := make(map[string]database.BookListingFields, len(ids))
	add := func(b *database.Book) {
		f := database.BookListingFields{Title: b.Title}
		if b.MetadataReviewStatus != nil {
			f.MetadataReviewStatus = *b.MetadataReviewStatus
		}
		out[b.ID] = f
	}
	if fetched, berr := h.store.GetBooksByIDs(ids); berr == nil {
		for i := range fetched {
			add(&fetched[i])
		}
	} else {
		metadataCacheLog.Warn("ListCachedCandidates batch book fetch failed; falling back to per-book reads: err=%v", berr)
	}
	for _, id := range ids {
		if _, ok := out[id]; ok {
			continue
		}
		if b, err := h.store.GetBookByID(id); err == nil && b != nil {
			add(b)
		}
	}
	return out
}

// GetCacheReviewResults handles GET /api/v1/audiobooks/metadata/cache/review.
//
// Returns a paginated list of CandidateResult items sourced from the
// persistent metadata cache.
//
// Query params: limit, offset, all, bucket. A positive limit is honoured as sent. A
// zero or absent limit is capped to defaultReviewPageSize unless all=true, which
// returns every reviewable row. The response reports `truncated` (the rows
// returned are not the whole reviewable set) and the `limit` actually applied
// (0 when all=true), and total_count is always the size of the whole set.
//
// Unlike ListCachedCandidates above, whose unpaged default is kept because
// quietly capping it would turn a client's complete list into a silently
// truncated one, this cap is not silent: the response says it truncated, the
// server logs when the default did it, and the one caller that needs every row
// (useMetadataLane) sends all=true.
//
// bucket=unreviewable swaps what `results` holds: instead of the reviewable
// rows it lists the books the summary counts but the default list drops --
// no stored candidate (pending or already ruled on) and undecodable candidate
// -- so the review rail's chips can show the individual books behind their
// counts (owner request 2026-09-27, "the 11324 with no candidates"). Each row
// carries the book, its review status and its age; its `status` names the
// bucket (see unreviewableStatus*). The summary fields are identical to the
// default response, total_count is the size of the bucket, and limit/offset/all
// page it the same way. Book info comes from the one batched book read, with no
// per-row file read (metabatch.BuildCandidateBookInfoNoFiles). The default
// (absent or bucket=reviewable) response is unchanged.
//
// view=index is retired: it answers 410 Gone with a JSON body naming view=page,
// and is counted in review_index_request_seconds under view="gone" so a client
// still sending it shows up on the dashboard. It used to serve every row of the
// bucket for the Review page to filter in the browser; the lane now asks for
// view=page (below) and fetches full rows for the rows it shows with ids=.
//
// ids=a,b,c (comma separated) restricts `results` to those books, in bucket
// order, ignoring limit and offset. Only those books are re-read, so the
// summary fields of an ids= response count only the asked rows: it is a
// detail lookup for the page, not a summary.
//
// view=page is the server-side review query (metadata_cache_query.go): the
// lane's whole filter chain evaluated on the server, over the same snapshot
// and overlay, by the same row derivation (buildReviewableRows). Parameters,
// all optional: q (the Title box, Library grammar; a field other than title
// is a 400), source, min_confidence (0-1000, matched rows only), hide_applied,
// hide_rejected, hide_skipped with skipped= (the client-only skipped ids),
// hide_no_match, hide_runtime, match_language, has_transcription,
// transcription_matched, transcription_runtime_flagged (audio matched but
// the runtime did not confirm it), hide_multi_book with ungrouped= (ids pulled out of a
// group), chip (a chip view; pauses every filter but q), bucket, sort (title
// or confidence), limit (default 50, at most 500) and offset. The response is
// the page of index-shaped rows, total_count (the whole filtered list), the
// rail's facets and `generation`; ids=all returns only {ids, total,
// generation} for "select all N", cut from the same evaluation as the count,
// and ids=all&pins=true adds each listed book's candidate pin while the list
// fits under the bulk apply cap (pins_omitted past it). A 400 about the Title
// pattern carries field "q". Responses are Cache-Control: no-store. Evaluated lists are kept per
// generation (the last 32 filters), so paging, the count and ids=all for one
// filter cost one evaluation, and any write misses.
//
// `generation` names the cache and library generations the list was
// evaluated at; any book write moves it. It is not a staleness check by
// itself (two requests a moment apart routinely differ): the lane applies a
// "select all" list only with the per-book pins that came with it, and the
// apply refuses a pin whose candidate has changed since (stale_candidate).
//
// Rows come from a snapshot of the per-row work (cache reads, the legacy
// filter, the resolver, file facts, the candidate decode) held between
// requests (metadata_cache_snapshot.go), with every book re-read live. A
// whole-cache load measured 119 s on production; a request served from the
// snapshot does none of it.
func (h *MetadataCacheHandler) GetCacheReviewResults(c *gin.Context) {
	if reviewRequestGone(c) {
		return
	}
	if h.store == nil || h.svc == nil {
		httputil.RespondWithInternalError(c, "metadata service not initialized")
		return
	}
	switch c.Query("view") {
	case reviewViewPage:
		// getCacheReviewPage records its own review_index_request_seconds
		// observation (view="page", or "ids_all" for an id list), because it
		// has several exits; the listing below records "full".
		h.getCacheReviewPage(c)
		return
	case reviewViewIndex:
		began := time.Now()
		httputil.RespondWithErrorFields(c, http.StatusGone,
			"view=index was removed: reload the page to get the current Review screen (an API client should use view=page, which returns one filtered page of rows plus the counts)",
			"VIEW_INDEX_GONE", map[string]any{"use": "view=page"})
		metrics.ObserveReviewIndexRequest(metrics.ReviewViewGone, time.Since(began))
		return
	}
	began := time.Now()

	limit := httputil.ParseQueryInt(c, "limit", 0)
	offset := httputil.ParseQueryInt(c, "offset", 0)
	if limit < 0 {
		limit = 0
	}
	if offset < 0 {
		offset = 0
	}
	all := httputil.ParseQueryBool(c, "all", false)
	// Handler latency, every exit path from here on (the WARN below only
	// fires past slowReviewListing; the histogram sees every request).
	defer func() {
		metrics.ObserveReviewIndexRequest(metrics.ReviewViewFull, time.Since(began))
	}()
	var wantIDs map[string]bool
	if raw := strings.TrimSpace(c.Query("ids")); raw != "" {
		wantIDs = map[string]bool{}
		for id := range strings.SplitSeq(raw, ",") {
			if id = strings.TrimSpace(id); id != "" {
				wantIDs[id] = true
			}
		}
	}
	bucket := c.DefaultQuery("bucket", reviewBucketReviewable)
	if bucket != reviewBucketReviewable && bucket != reviewBucketUnreviewable {
		httputil.RespondWithBadRequest(c, "bucket must be reviewable or unreviewable")
		return
	}
	// defaulted records that the cap below, not the caller, chose the page size,
	// so a truncation it causes can be logged as the caller's missing limit.
	defaulted := false
	if limit == 0 && !all {
		limit = defaultReviewPageSize
		defaulted = true
	}

	// One loader for the summaries, their books (ONE batch read, with a
	// per-book fallback) and every row's cached candidates, shared with
	// StaleCachedBookIDs so the `stale` count below and the refetch-all-stale
	// set are read the same way (metadata_cache_stale.go).
	//
	// The candidate reads cover EVERY row, not just the requested page, and
	// that decides what is reviewable. This ordering is the fix for a real
	// reporting bug. The counts used to be tallied over every row whose BOOK
	// resolved, while `results` additionally dropped any row with no cached
	// candidates or an undecodable one. On production that was 10,952 counted
	// against 5,774 returned, so the review rail advertised "10730 matched"
	// over a list that could never hold more than 5,774 rows, and `errors` was
	// hardcoded 0 so nothing hinted at the ~5,178 missing. A count that
	// includes rows the caller cannot be given is not a summary, it is a lie
	// with a number on it.
	//
	// Doing this for all rows rather than one page also makes `total_count`
	// correct for pagination. It is also why capping the default page size does
	// NOT bound this fan-out: it runs over every row whatever `limit` is. In
	// the real call path the lane sends all=true, so its page is every row
	// anyway; that describes the current caller, and is not an argument that
	// the full fan-out is cheap.
	//
	// Phase timings: snapshot (get, a cold build included), overlay (the
	// changed books' reads), prepare (status, sort, buckets, counts) and
	// encode (the JSON write), logged with the slow-listing WARN below after
	// the response is written, so a slow request says WHICH phase was slow.
	var phase struct{ snapshot, overlay, prepare, encode time.Duration }
	snap, err := h.reviewSnapshot(c.Request.Context())
	if err != nil {
		reviewReadError(c, "failed to list metadata cache", err)
		return
	}
	phase.snapshot = time.Since(began)
	set, err := overlayLiveBooks(snap, h.store, wantIDs, h.booksChangedSince)
	if err != nil {
		reviewReadError(c, "failed to read the review books", err)
		return
	}
	phase.overlay = time.Since(began) - phase.snapshot
	if set.rebuild {
		// The overlay read every book, or more changed ones than it will per
		// request: refresh the snapshot so the next request does not.
		h.reviewSnap.requestRebuild()
	}
	set.narrowTo(audience.FromContext(c.Request.Context()))
	lookupBook := set.book
	// The cards' book-info block shows the series name; a book row holding
	// only its SeriesID needs the series table. Resolved in ONE batch read per
	// response (metabatch.ResolveSeriesNames) -- both buckets are served whole
	// to the lane (all=true), so a per-row read here would be an N+1 over the
	// library. A store without the batch read leaves those names empty.
	seriesStore, _ := database.AsCapability[metabatch.SeriesBatchGetter](h.store)
	authorStore, _ := database.AsCapability[database.BookAuthorReader](h.store)
	// respond writes the response and then, past slowReviewListing, logs the
	// phase timings. Handler time, not client-observed latency: this turns
	// "sometimes slow" into a line that can be correlated with a concurrent
	// library.scan or an apply op.
	respond := func(summary gin.H, totalReviewable, returned int) {
		phase.prepare = time.Since(began) - phase.snapshot - phase.overlay
		httputil.RespondWithOK(c, summary)
		phase.encode = time.Since(began) - phase.snapshot - phase.overlay - phase.prepare
		if d := time.Since(began); d > slowReviewListing {
			attrs := []any{
				"duration", d.Round(time.Millisecond),
				"threshold", slowReviewListing,
				"snapshot_ms", phase.snapshot.Milliseconds(),
				"overlay_ms", phase.overlay.Milliseconds(),
				"prepare_ms", phase.prepare.Milliseconds(),
				"encode_ms", phase.encode.Milliseconds(),
				"overlay_books_read", len(set.live),
				"rebuild_requested", set.rebuild,
				"total_reviewable", totalReviewable,
				"returned", returned,
				"all", all,
			}
			attrs = append(attrs, ScanActiveLogAttrs(h.scanActive)...)
			slog.Warn("GetCacheReviewResults exceeded slow-request threshold", attrs...)
		}
	}

	// Every row this endpoint can hand back, the rows the reviewable list
	// drops (collected only when the caller asked for that bucket; the
	// counters are kept either way) and every summary counter come from ONE
	// derivation, buildReviewableRows, which the server-side query (view=page,
	// metadata_cache_query.go) runs too: the listing and the query cannot
	// disagree about a row's status, its stale flag or a count.
	wantUnreviewable := bucket == reviewBucketUnreviewable
	derived := buildReviewableRows(&set, time.Now(), wantUnreviewable)
	reviewable := derived.reviewable
	unreviewableRows := derived.unreviewable
	freshCutoff := derived.freshCutoff
	summary := derived.summary(&set)
	summary["ident_counts"] = identCountsSummary(h.store)
	summary["failed"] = h.failedCounts(&set)

	if wantUnreviewable {
		if wantIDs == nil {
			// outside_view rows have their own chip; the unreviewable listing is
			// the summary's `unreviewable` count and must equal it. An ids=
			// request still finds them, so a chip's rows can be fetched by id.
			kept := unreviewableRows[:0:0]
			for _, u := range unreviewableRows {
				if u.status != unreviewableStatusOutsideView {
					kept = append(kept, u)
				}
			}
			unreviewableRows = kept
		}
		start := min(offset, len(unreviewableRows))
		end := len(unreviewableRows)
		if limit > 0 {
			end = min(start+limit, len(unreviewableRows))
		}
		pageRows := unreviewableRows[start:end]
		if wantIDs != nil {
			start, end = 0, len(unreviewableRows)
			pageRows = nil
			for _, u := range unreviewableRows {
				if wantIDs[u.row.sum.BookID] {
					pageRows = append(pageRows, u)
				}
			}
		}
		rows := make([]metabatch.CandidateResult, 0, len(pageRows))
		books := make([]*database.Book, 0, len(pageRows))
		for i := range pageRows {
			book := lookupBook(pageRows[i].row.sum.BookID)
			if book == nil {
				continue
			}
			rows = append(rows, pageRows[i].result(book, freshCutoff))
			books = append(books, book)
		}
		metabatch.ResolveSeriesNames(seriesStore, rows)
		metabatch.ResolveAuthorNames(authorStore, books, rows)
		summary["results"] = rows
		summary["bucket"] = reviewBucketUnreviewable
		summary["total_count"] = len(unreviewableRows)
		summary["truncated"] = end-start < len(unreviewableRows)
		summary["limit"] = limit
		respond(summary, len(reviewable), len(rows))
		return
	}

	start := min(offset, len(reviewable))
	end := len(reviewable)
	if limit > 0 {
		end = min(start+limit, len(reviewable))
	}
	page := reviewable[start:end]
	if wantIDs != nil {
		// An id lookup is an answer about those books, not a page: it is never
		// "truncated", and limit/offset do not apply.
		start, end = 0, len(reviewable)
		page = nil
		for _, r := range reviewable {
			if wantIDs[r.row.sum.BookID] {
				page = append(page, r)
			}
		}
	}
	// truncated follows GET /operations/timeline's convention (operations_v2.go:
	// `matched > len(resp)`): true when this response is not the whole
	// reviewable set -- rows exist before the offset or after the page. It is
	// computed from the slice bounds, not len(results), because the build loop
	// below drops a row whose book vanished mid-request, and that must not make a
	// complete answer read as a truncated one.
	truncated := end-start < len(reviewable)
	if defaulted && truncated {
		slog.Warn("GetCacheReviewResults capped an unpaged request to the default page size; send limit/offset to page, or all=true for every row",
			"limit", limit,
			"offset", offset,
			"returned", end-start,
			"total_reviewable", len(reviewable),
		)
	}

	// BuildCandidateBookInfo runs for the PAGE only. It is the one genuinely
	// per-row-expensive call here, and a paginated caller must not pay for rows
	// it did not ask for.
	// The owner's rejections for the page, read in ONE scan rather than one
	// per row: an index request's page is every reviewable row. Read live,
	// not from the snapshot: a rejection is a raw key, which moves no cache
	// generation. A failed read marks nothing; every apply path still
	// refuses a rejected candidate on its own read.
	rejectedByBook, rerr := metafetch.LoadAllRejectedCandidates(h.store)
	if rerr != nil {
		metadataCacheLog.Warn("review list: owner rejections unreadable; rows are not marked: %v", rerr)
	}
	results := make([]metabatch.CandidateResult, 0, len(page))
	books := make([]*database.Book, 0, len(page))
	for i := range page {
		book := lookupBook(page[i].row.sum.BookID)
		if book == nil {
			continue
		}
		res := page[i].result(book, freshCutoff)
		// Judged against the stored candidate, not res.Candidate, so the check
		// holds for a row whose large fields have been stripped (pageResult).
		res.OwnerRejected = rejectedByBook[book.ID].HasCandidate(page[i].row.cand)
		results = append(results, res)
		books = append(books, book)
	}

	metabatch.ResolveSeriesNames(seriesStore, results)
	metabatch.ResolveAuthorNames(authorStore, books, results)
	summary["results"] = results
	summary["total_count"] = len(reviewable)
	// Whether `results` is the whole reviewable set, and the page size that
	// was applied (0 = all=true, no cap). A caller that sent no limit is
	// capped to defaultReviewPageSize and must be able to tell.
	summary["truncated"] = truncated
	summary["limit"] = limit
	respond(summary, len(reviewable), len(results))
}

// identCountsSummary is the review summary's ident_counts block: the
// identification index's primary-scope counters (the books the Library lists
// by default), O(1), with missing = unasked + asked_empty, the same count the
// Library shows for ident:missing. missing does not exclude appendix C's
// franchise books, so it is the goal number plus those of them that are
// unasked or asked_empty (deriveIdent in internal/books/store/ident_state.go).
// While the index is being built ready is false and every count is 0; a
// store without the index reports the same, so the block's shape never
// changes.
func identCountsSummary(store any) gin.H {
	out := gin.H{"ready": false}
	var c database.IdentCounts
	if r, ok := database.AsCapability[database.IdentIndexReader](store); ok {
		c = r.IdentCounts()
	}
	for _, s := range database.AllIdentStates {
		out[string(s)] = c.Primary[s]
	}
	out["missing"] = database.IdentMissing(c.Primary)
	out["ready"] = c.Ready
	return out
}

// Review row statuses. "matched" is the PENDING-review default, not a verdict:
// a book nobody has ruled on lands there.
const (
	reviewStatusMatched = "matched"
	reviewStatusNoMatch = "no_match"
	reviewStatusApplied = "applied"
)

// reviewRowStatus maps a book's MetadataReviewStatus onto the review row's
// status. reviewed distinguishes "a human (or the audio-confirm pass) has
// ruled on this book" from "nobody has looked at it yet". It cannot be
// derived from status: status defaults to "matched" for an UNREVIEWED book,
// so "matched" means pending-review, not reviewed. Without this flag a row
// that has already been ruled on is indistinguishable from a fresh one once
// its candidates are gone, and it gets filed under "unreviewable" forever.
func reviewRowStatus(book *database.Book) (status string, reviewed bool) {
	if book.MetadataReviewStatus != nil {
		switch *book.MetadataReviewStatus {
		case "no_match":
			return reviewStatusNoMatch, true
		case "matched":
			return reviewStatusApplied, true
		case reviewStatusAutoFilled:
			return reviewStatusApplied, true
		case "audio_confirmed":
			// Written by metafetch/service_apply.go when the candidate title
			// matched the book's own transcribed audio. That is a verdict --
			// a stronger one than a human eyeballing a title -- but this
			// switch did not list it until 2026-09-08, so those books fell to
			// the "matched" default and were reported as still awaiting
			// review. The doc comment on database.Book.MetadataReviewStatus
			// still described the vocabulary as `null, "no_match",
			// "matched"` and nothing re-checked it when the apply path
			// started writing a fourth value.
			return reviewStatusApplied, true
		}
	}
	return reviewStatusMatched, false
}

// reviewStatusRank orders the listing: matched (pending review) first, then
// no_match, then applied.
func reviewStatusRank(status string) int {
	switch status {
	case reviewStatusNoMatch:
		return 1
	case reviewStatusApplied:
		return 2
	default:
		return 0
	}
}

// reviewableRow is one row the review endpoint can hand back. row points
// into the overlay's rows (its book is the live one); the rest is derived
// once, by buildReviewableRows.
type reviewableRow struct {
	row    *snapshotRow
	status string // "matched" | "no_match" | "applied"
	// stale is cacheRowStale for this row, served as the row's `stale`.
	stale bool
}

// liveRuntimeCheck is reviewLiveRuntimeCheck over the row's own book, shown
// candidate and file facts.
func (r *reviewableRow) liveRuntimeCheck() (confirms bool, chk *metafetch.TranscriptionRuntimeCheck) {
	return reviewLiveRuntimeCheck(r.row.book, r.row.cand, r.row.files)
}

// pageResult is the row as view=page serves it: result with the candidate's
// description, score_breakdown and category_tags cleared -- the large fields
// nothing but the visible row reads (the breakdown only by the evidence panel;
// the tags by nothing in the web UI). The lane fetches full rows for the rows
// it shows with ids=. candidate_hash is still the full candidate's, so the
// dropped fields never change a pin.
//
// The candidate in a result is a copy of the snapshot's (ScoreBreakdown is a
// pointer and CategoryTags a slice header), so clearing them on the copy
// leaves the snapshot's row, and every later detail response, intact.
func (r *reviewableRow) pageResult(book *database.Book, freshCutoff time.Time) metabatch.CandidateResult {
	res := r.result(book, freshCutoff)
	res.Candidate.Description = ""
	res.Candidate.ScoreBreakdown = nil
	res.Candidate.CategoryTags = nil
	return res
}

// result is the row as the API serves it, the full candidate included.
func (r *reviewableRow) result(book *database.Book, freshCutoff time.Time) metabatch.CandidateResult {
	cand := *r.row.cand
	// The transcription runtime check is recomputed live, so a cached row
	// that predates the check, or one whose book has been measured since,
	// shows what the apply gate would say now (see reviewLiveRuntimeCheck).
	// A stamp on a row the gate would not check (no matching transcription)
	// is dropped: the chip must not warn about a refusal that cannot happen.
	confirms, chk := r.liveRuntimeCheck()
	cand.TranscriptionRuntimeCheck = chk
	if confirms && chk != nil {
		cand.TranscriptionBoosted = false
	}
	// Age travels with the row. MetadataCacheTTL's contract is that stale
	// entries stay readable and the UI flags them -- but this endpoint sent
	// no age at all, so the review surface could not honour it. On the live
	// library that meant 5,771 of 5,774 reviewable rows were past the TTL and
	// every one of them was presented as though freshly fetched.
	fetchedAt := r.row.sum.FetchedAt
	// Dated off lastChecked, not fetchedAt: a book whose providers came back
	// empty this morning is not one a "Refresh" would improve, even though
	// the candidates it still shows are older than the TTL.
	isFresh := r.row.lastChecked.After(freshCutoff)
	stale := r.stale
	return metabatch.CandidateResult{
		Book:             metabatch.BuildCandidateBookInfoWithFacts(book, r.row.files),
		Candidate:        &cand,
		Status:           r.status,
		FetchedAt:        &fetchedAt,
		IsFresh:          &isFresh,
		Stale:            &stale,
		FallbackDeferred: r.row.fallbackDeferred,
		OwedPending:      r.row.owedPending,
		OwedExhausted:    r.row.owedExhausted,
		// The same hash the apply recomputes from the same cache row: every
		// review-page apply button echoes it back in its pin. Hashed over the
		// full stored candidate (with its description), so a pageResult
		// pin matches what the apply recomputes.
		CandidateHash: r.row.hash,
	}
}

// unreviewableRow is a non-orphaned row the reviewable list drops, with the
// cause it was counted under (unreviewableStatus*).
type unreviewableRow struct {
	row    *snapshotRow
	status string
	// stale is cacheRowStale for this row, served as the row's `stale`.
	stale bool
}

// result is the row as the unreviewable bucket serves it: book info from the
// book row alone (metabatch.BuildCandidateBookInfoNoFiles), no candidate.
func (u *unreviewableRow) result(book *database.Book, freshCutoff time.Time) metabatch.CandidateResult {
	fetchedAt := u.row.sum.FetchedAt
	// The same age rule, and the same clock read, as the stale counter. The
	// rows marked stale here plus the stale reviewable rows add up to `stale`
	// once owner-marked "no match" books are left out (cacheRowStale);
	// is_fresh itself stays a statement about age.
	isFresh := u.row.lastChecked.After(freshCutoff)
	stale := u.stale
	errMsg := ""
	if u.status == unreviewableStatusDecodeError {
		errMsg = "stored candidate will not decode: " + u.row.decodeErr.Error()
	}
	reviewStatus := ""
	if book.MetadataReviewStatus != nil {
		reviewStatus = *book.MetadataReviewStatus
	}
	return metabatch.CandidateResult{
		Book:             metabatch.BuildCandidateBookInfoNoFiles(book),
		Status:           u.status,
		Error:            errMsg,
		FetchedAt:        &fetchedAt,
		IsFresh:          &isFresh,
		Stale:            &stale,
		FallbackDeferred: u.row.fallbackDeferred,
		OwedPending:      u.row.owedPending,
		OwedExhausted:    u.row.owedExhausted,
		ReviewStatus:     reviewStatus,
	}
}

// reviewRows is everything the review endpoint derives from an overlay: the
// reviewable rows in listing order, the unreviewable rows (when asked for)
// in the same order, and every summary counter.
type reviewRows struct {
	// reviewable is every row this endpoint can actually hand back, sorted by
	// status (matched, no_match, applied; stable over the snapshot's order).
	// Counts and pagination both derive from it, so they cannot disagree with
	// each other or with `results`.
	reviewable []reviewableRow
	// unreviewable is every non-orphaned row the reviewable list drops; nil
	// unless buildReviewableRows was asked for it.
	unreviewable []unreviewableRow
	// freshCutoff is the ONE clock read every freshness decision uses -- the
	// summary counts and the per-row is_fresh flag. Reading time.Now() twice
	// for one predicate lets a row sitting on the boundary be counted stale by
	// the summary and reported fresh by its own flag: "the chip says 5,771 but
	// I count 5,772 icons", from a race no test can reproduce because both
	// reads land in the same millisecond under test.
	freshCutoff time.Time

	matched, noMatch, applied int
	decodeErrors              int
	// outsideView counts rows whose book is outside the library's default view
	// (InLibraryDefaultView) or merged into another book. They are in none of the other counters.
	outsideView int
	// The no-candidate rows split by whether the book has already been ruled
	// on. They used to share one counter, and lumping them together is what
	// put already-resolved books in the "unreviewable" bucket permanently: a
	// book whose candidates were destroyed by an empty refetch kept its
	// verdict but lost its evidence, and nothing downstream could tell it
	// apart from a book nobody has ever fetched for.
	noCandidatesPending, noCandidatesReviewed int
	// identityStale counts pending books whose row is marked Stale (the book
	// was retitled or re-credited after the fetch, database.UpdateBook): its
	// candidates answer the old title, so it is not offered for review.
	identityStale int
	// stale is counted across every non-orphaned row, NOT just the reviewable
	// ones. Counting it inside the reviewable loop -- which is what this did
	// until 2026-09-08 -- structurally hid every stale row that had no
	// candidates, and those are exactly the rows a refetch would help. On
	// production the chip read "11 stale" while 2,658 stale zero-candidate
	// rows sat in the unreviewable bucket, understating the backlog 242x.
	stale, deferred int
}

// inReviewScope reports whether a cache row's book is offered for review: it is
// in the library's default view and not retired. The view alone lets through a
// book merged into another one that is still flagged primary and not in the trash;
// an apply to it is refused (book_retired), so it was listed, counted and
// selectable for nothing.
func inReviewScope(b *database.Book) bool {
	return database.InLibraryDefaultView(b) && !b.IsRetired()
}

// buildReviewableRows derives the review rows and counters from an overlay,
// with one clock read (now). It is the derivation GetCacheReviewResults has
// always run, extracted so the server-side query (view=page) runs the same
// one. set.rows is read, never written: the returned rows point into it.
func buildReviewableRows(set *reviewOverlay, now time.Time, withUnreviewable bool) reviewRows {
	out := reviewRows{freshCutoff: now.Add(-database.MetadataCacheTTL)}

	// Status per row, then a stable three-way partition by status rank:
	// matched (pending review) first, then no_match, then applied, each in
	// the snapshot's order. The same order sort.SliceStable over the rank
	// produced, without a map lookup per comparison.
	n := len(set.rows)
	statuses := make([]string, n)
	reviewed := make([]bool, n)
	var perRank [3]int
	for i := range set.rows {
		statuses[i], reviewed[i] = reviewRowStatus(set.rows[i].book)
		perRank[reviewStatusRank(statuses[i])]++
	}
	order := make([]int32, 0, n)
	for rank := range 3 {
		if perRank[rank] == 0 {
			continue
		}
		for i := range statuses {
			if reviewStatusRank(statuses[i]) == rank {
				order = append(order, int32(i))
			}
		}
	}

	out.reviewable = make([]reviewableRow, 0, n)
	if withUnreviewable {
		out.unreviewable = make([]unreviewableRow, 0)
	}
	for _, i := range order {
		row := &set.rows[i]
		if row.fallbackDeferred {
			out.deferred++
		}
		// cacheRowStale is the predicate StaleCachedBookIDs applies too, so
		// this count is the size of the set the refetch-all-stale button sends.
		rowStale := cacheRowStale(row.loadedCacheRow, out.freshCutoff)
		if rowStale {
			out.stale++
		}
		if !inReviewScope(row.book) {
			// Same scope as the ident chips (ident_state.go). Counted and
			// listed under its own chip; never deleted, and not part of
			// `unreviewable`. stale and deferred above already counted it, and
			// the stale/deferred chips list it from this bucket, so those
			// counts still equal their lists.
			out.outsideView++
			if withUnreviewable {
				out.unreviewable = append(out.unreviewable, unreviewableRow{row: row, status: unreviewableStatusOutsideView, stale: rowStale})
			}
			continue
		}
		if row.sum.Stale && !reviewed[i] {
			// The candidates were fetched for a title or author the book no
			// longer has. Offered as a pending review they read as current,
			// every apply is refused (metafetch.CandidateIdentityStale), and
			// a "No match" taken on them would drop the book from the very
			// refetch that replaces them (unfetchedCandidateBookIDs and
			// cacheRowStale both skip no_match). So no candidate is served;
			// the candidate fetch selects the book and its rewrite clears the
			// mark. A reviewed book keeps its row where its verdict files it:
			// every title-changing apply leaves a Stale row on an applied
			// book that no refetch ever revisits, and counting those here
			// would be a backlog nothing clears.
			out.identityStale++
			if withUnreviewable {
				out.unreviewable = append(out.unreviewable, unreviewableRow{row: row, status: unreviewableStatusIdentityStale, stale: rowStale})
			}
			continue
		}
		if row.candidateCount == 0 {
			// No cached candidate means nothing to review. Not an error.
			st := unreviewableStatusNoCandidates
			if reviewed[i] {
				out.noCandidatesReviewed++
				st = unreviewableStatusResolvedNoCandidates
			} else {
				out.noCandidatesPending++
			}
			if withUnreviewable {
				out.unreviewable = append(out.unreviewable, unreviewableRow{row: row, status: st, stale: rowStale})
			}
			continue
		}
		if row.cand == nil {
			// Logged once per snapshot build (buildReviewSnapshot), not per request.
			out.decodeErrors++
			if withUnreviewable {
				out.unreviewable = append(out.unreviewable, unreviewableRow{row: row, status: unreviewableStatusDecodeError, stale: rowStale})
			}
			continue
		}
		out.reviewable = append(out.reviewable, reviewableRow{row: row, status: statuses[i], stale: rowStale})
		switch statuses[i] {
		case reviewStatusNoMatch:
			out.noMatch++
		case reviewStatusApplied:
			out.applied++
		default:
			out.matched++
		}
	}
	return out
}

// summary is the review response's summary block: the counters over the
// whole bucket, whatever page the response carries.
func (r *reviewRows) summary(set *reviewOverlay) gin.H {
	// orphaned counts cache rows that outlived their book. loadCacheRows counts
	// it where the row is dropped: that is the only place that still knows WHY
	// the row is going away, and a subtraction at the end cannot tell it apart
	// from a book that simply has no candidates stored.
	orphaned := set.orphaned
	return gin.H{
		"matched":  r.matched,
		"no_match": r.noMatch,
		// Real decode failures, not a hardcoded zero. A row counted here is one
		// the cache holds but nobody can review until it is repaired.
		// Book reads that failed this request (set.readErrors) are errors too:
		// the row could not be served, but it is not orphaned.
		"errors":        r.decodeErrors + set.readErrors,
		"total_applied": r.applied,
		// Cache summaries that exist but are not reviewable. Surfaced so the gap
		// between "the cache has 14,306 entries" and "you can review 5,774" is
		// visible instead of being discovered by subtracting two numbers that
		// never agreed.
		//
		// This is the same value `total - len(reviewable)` produced, since every
		// dropped row passes through exactly one of these counters -- but
		// summed from the causes rather than inferred, so the causes can be
		// reported alongside it. Knowing the number is 8,532 tells an operator
		// nothing about what to DO; knowing 3,354 of it is rows whose book is
		// gone points straight at a reaper, and the rest at a refetch.
		//
		// noCandidatesReviewed is deliberately NOT part of this sum. Those books
		// have a verdict; there is nothing for a reviewer to do with them, so
		// filing them under "unreviewable" reported settled work as a backlog.
		// They are reported separately as `resolved_no_candidates`. A reviewed
		// book whose row is marked Stale stays in its verdict bucket for the
		// same reason (identityStale counts pending books only).
		"unreviewable": orphaned + r.noCandidatesPending + r.decodeErrors + set.readErrors + r.identityStale,
		// Rows whose last search is past MetadataCacheTTL, counted over every
		// non-orphaned row (reviewable or not), minus books the owner marked
		// "no match" (the candidate fetch never searches those, so no refetch
		// could clear them). Staleness is informational, per the TTL's
		// contract -- but a reviewer applying month-old metadata should be
		// told. This is exactly the set POST batch-fetch-candidates
		// {stale:true} refetches (cacheRowStale / StaleCachedBookIDs).
		"stale": r.stale,
		// Rows whose last fallback lookup (Open Library / Google Books) was
		// deferred -- Google's daily budget spent, a throttle hold, a passing
		// failure -- and that wait for a later run. Counted over every
		// non-orphaned row, like stale; each row carries fallback_deferred.
		"deferred": r.deferred,
		"unreviewable_by_cause": gin.H{
			// The book the row points at no longer resolves. Only a cleanup
			// pass fixes these; refetching cannot.
			"orphaned": orphaned,
			// The book is fine, nobody has ruled on it, and the cache holds no
			// candidate for it. A refetch is the fix for these.
			"no_candidates": r.noCandidatesPending,
			// Stored, but the JSON would not decode. Also counted in `errors`;
			// this repeats it so the causes sum to `unreviewable`.
			"decode_errors": r.decodeErrors,
			// The book's live read failed on this request (a store fault, not a
			// missing book). Also counted in `errors`.
			"book_read_errors": set.readErrors,
			// Nobody has ruled on the book, and its cached candidates were
			// fetched for a title or author it no longer has (the row is
			// marked Stale). The candidate fetch refetches these.
			"identity_stale": r.identityStale,
		},
		// Books already ruled on that have no candidate left to show. Not a
		// backlog and not an error -- reported so the number is visible rather
		// than silently missing from every bucket.
		//
		// Before 2026-09-08 an empty refetch overwrote a book's candidates while
		// leaving its verdict intact, which is how these are produced;
		// metafetch.cacheSearchResponse no longer does that, so this count is
		// now a fixed backlog of historical damage rather than a growing one.
		"resolved_no_candidates": r.noCandidatesReviewed,
		// Rows whose book is outside the library's default view (not the
		// primary version, trashed, or quarantined): the scope every other
		// count here uses. Own chip, own list; never deleted.
		"outside_view": r.outsideView,
		// The bulk apply fail-safe (applycap, setting bulk_apply_max_items),
		// served so the review page can refuse an oversized "Apply selected"
		// up front instead of splitting it into requests that each fit under
		// the cap -- chunking must never be a way around it.
		"bulk_apply_max_items": applycap.Effective(config.AppConfig.BulkApplyMaxItems),
	}
}

// BatchApplyFromCache handles POST /api/v1/audiobooks/metadata/batch-apply-cached.
//
// This is a DISPATCHER. It enqueues the "metadata.batch-apply-cached" op and
// returns 202 with an op id; it applies nothing itself.
//
// It used to apply the whole batch inline. That was already parallel and
// already pushed the file work to a pool, so the problem was never a missing
// worker pool — it was the REQUEST DURATION. A 250-book apply measured 2m0s on
// production. Go's HTTP server does not kill a handler when the client
// disconnects, and ApplyMetadataCandidate takes no context, so the browser
// timed out, the UI reported "session expired, nothing was applied", and the
// server went on applying for another minute. The user was told the opposite of
// what happened.
//
// The per-book logic now lives in applyCachedCandidateForBookTimed
// (internal/server/batch_apply_one.go), which the op calls. There is
// deliberately NO inline fallback here: a fallback would be a second
// implementation reachable only when the registry is absent, so the tested path
// and the shipped path would diverge.
//
// FILE I/O — KEEP IN STEP WITH THE SINGLE-BOOK PATH. The sibling is
// applyAudiobookMetadataImpl in internal/server/handlers/metadata/handler.go.
// The two drifted apart once: the sibling wrote tags and embedded cover art
// while this path only updated the database and enqueued the (since removed)
// iTunes library batcher, not the tag writer. Applied metadata never
// reached the files and nothing logged a failure. If you add file-side work to
// either path, add it to both.
func (h *MetadataCacheHandler) BatchApplyFromCache(c *gin.Context) {
	if h.store == nil || h.svc == nil {
		httputil.RespondWithInternalError(c, "metadata service not initialized")
		return
	}
	if h.ops == nil {
		httputil.RespondWithInternalError(c, "operations registry not initialized")
		return
	}
	var body struct {
		BookIDs []string `json:"book_ids" binding:"required"`
		// WriteBack defaults to TRUE when absent — identical semantics to the
		// single-book path's body.WriteBack.
		WriteBack *bool `json:"write_back"`
		// DryRun defaults to TRUE when absent: a caller that does not say
		// dry_run:false gets a metadata.bulk-apply-preview run (it works out the
		// candidate, certainty-gate verdict, field changes and rename per book)
		// and nothing is applied; the caller reads the op's summary message. The web UI's Apply button sends dry_run:false.
		DryRun *bool `json:"dry_run"`
		// Pins maps book id -> the candidate the reviewer was looking at when
		// they clicked Apply. Every apply button on the review page sends
		// them (owner ruling 2026-09-27): the single-row Apply with origin
		// "row", the bulk buttons with origin "review_bulk", each with the
		// candidate_hash the review list served. An owner-review pin that
		// still matches the top cached candidate is applied as owner-reviewed;
		// any pin that no longer matches is refused as stale_candidate. A bulk
		// button's book the lane had no hash for carries the hashless
		// "review_bulk" marker (metafetch.CandidatePin.IsUnseenOwnerReview),
		// owner-reviewed without a staleness check -- except that it never
		// applies a review-only (Open Library / Google Books) candidate or
		// lifts a no_match mark: nobody saw that book's candidate. A book
		// with no pin, or a pin of another origin, gets the ordinary hard
		// gate. The dry run ignores pins: it never forwards them to the
		// preview op.
		Pins map[string]metafetch.CandidatePin `json:"pins"`
		// Mode is the review page's bulk toggle (owner ruling 2026-09-27):
		// "fill" (the default, also "") or "replace". Replace makes a book
		// carrying a "review_bulk" pin overwrite filled fields; it changes
		// nothing for a row pin (which already overwrites) or for a book
		// without an owner-review pin (still fill-only and fully gated). Any
		// other value is a 400. The dry run ignores it, like pins.
		Mode string `json:"mode"`
		// BatchID, BatchTotal and BatchIndex are set by a client that splits
		// ONE bulk apply into several requests (the review lane sends 500 ids
		// per chunk): the same opaque id on every chunk, the total number of
		// books the whole batch will apply to, and this chunk's position. The
		// ledger (applycap.BatchLedger) enforces the total a COOPERATING
		// client declares, per user: a declared total over the cap is refused
		// with the 422 cap body; a total that changes mid-batch or chunks
		// adding up to more than the declared total are refused with 422
		// BATCH_TOTAL_MISMATCH / BATCH_EXCEEDED. A resent chunk (same index,
		// same books) is not counted or queued twice: it is answered with the
		// op of its first send; the same index with other books is a 422
		// BATCH_CHUNK_MISMATCH. It is an accident guard, not a rolling quota:
		// a client that omits or rotates batch_id gets only the per-request
		// check below.
		//
		// A request WITHOUT a batch id is checked against the cap as one
		// request, exactly as before the ledger: an API client that sends one
		// body of N ids is bounded by N, and one that chunks by hand without
		// naming a batch is not tracked (the server cannot tell its requests
		// belong together). batch_total without batch_id, or batch_id without
		// a positive batch_total, is a 400.
		BatchID    string `json:"batch_id"`
		BatchTotal int    `json:"batch_total"`
		BatchIndex *int   `json:"batch_index"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body")
		return
	}
	if (body.BatchID == "") != (body.BatchTotal == 0) || (body.BatchID == "") != (body.BatchIndex == nil) ||
		body.BatchTotal < 0 || len(body.BatchID) > 128 || (body.BatchIndex != nil && *body.BatchIndex < 0) {
		httputil.RespondWithBadRequest(c, "batch_id, a positive batch_total and a non-negative batch_index go together (batch_id at most 128 characters)")
		return
	}
	if body.BatchID != "" && len(body.BookIDs) == 0 {
		httputil.RespondWithBadRequest(c, "a batched request needs at least one book_id")
		return
	}
	// A batched chunk is counted and digested by its ids, so a duplicate id
	// would inflate the count and let two different bodies look alike: it is
	// refused, not silently deduplicated.
	if body.BatchID != "" {
		seen := make(map[string]struct{}, len(body.BookIDs))
		for _, id := range body.BookIDs {
			if _, dup := seen[id]; dup {
				httputil.RespondWithBadRequest(c, "a batched request must not repeat a book_id")
				return
			}
			seen[id] = struct{}{}
		}
	}
	mode, modeOK := metafetch.NormalizeBulkApplyMode(body.Mode)
	if !modeOK {
		httputil.RespondWithBadRequest(c, `invalid mode: want "fill" or "replace"`)
		return
	}

	shouldWriteBack := body.WriteBack == nil || *body.WriteBack

	if body.DryRun == nil || *body.DryRun {
		// No apply cap: a preview writes nothing, and "preview everything that
		// would be applied" is the point.
		opID, err := h.ops.EnqueueOp(c.Request.Context(), "metadata.bulk-apply-preview", map[string]any{
			"book_ids":   body.BookIDs,
			"write_back": shouldWriteBack,
			"source":     "cache",
		})
		if err != nil {
			httputil.InternalError(c, "failed to enqueue metadata apply preview", err)
			return
		}
		h.InvalidateReviewSnapshot()
		c.JSON(http.StatusAccepted, gin.H{
			"data": gin.H{
				"op_id":      opID,
				"dry_run":    true,
				"requested":  len(body.BookIDs),
				"write_back": shouldWriteBack,
				"note":       "dry run: nothing was applied. The summary is the finished operation's message (GET /api/v1/operations/v2/:id). Send dry_run:false to apply.",
			},
		})
		return
	}

	// A "row" pin is the single-row Apply: one reviewer, one book, one
	// candidate they were looking at. The apply lifts gates for such a pin (a
	// folder-derived search's identity_stale, among them) on the strength of
	// that one look, so a request that carries one alongside other books is a
	// bulk apply wearing a row pin. Refuse it rather than let the lift reach
	// books nobody reviewed individually. The dry run above never reads pins.
	// The generic start routes hold the same line (opaccess.RowPinnedBulkRefusal).
	// The op itself does not: its queued-run merge joins separate single-book
	// row clicks into one run on purpose (batch_apply_op.go).
	if len(body.BookIDs) > 1 {
		if id, bad := metafetch.RowPinnedBook(body.Pins); bad {
			httputil.RespondWithBadRequest(c, fmt.Sprintf("a row-origin pin (book %s) is only valid for a single-book apply; got %d books", id, len(body.BookIDs)))
			return
		}
	}

	// Fail-safe cap (internal/applycap): refuse before enqueueing so the caller
	// gets a 422 now instead of an op that fails a moment later. The op's Run
	// re-checks, because it can be reached without this handler.
	// A chunk of a named batch is admitted through the ledger, which also
	// holds the batch's running total; anything else is one request against
	// the cap.
	configuredCap := config.AppConfig.BulkApplyMaxItems
	admittedBatch := false
	var batchToken uint64
	// The owner is the authenticated user. It is empty only when no user is on
	// the context (auth disabled, or the bootstrap window), where the server is
	// single-tenant, so one shared owner costs nothing. API keys carry
	// key.UserID and arrive here as that user.
	batchOwner := ""
	if user, ok := servermiddleware.CurrentUser(c); ok && user != nil {
		batchOwner = user.ID
	}
	var capErr error
	if body.BatchID != "" {
		// The ledger applies the per-request check too (a chunk over the cap
		// is a chunk over the declared total or the cap itself).
		adm, err := h.batchLedger().Admit("batch-apply-cached", batchOwner, body.BatchID, *body.BatchIndex,
			len(body.BookIDs), body.BatchTotal, configuredCap, chunkDigest(body.BookIDs, mode, shouldWriteBack, body.Pins))
		capErr = err
		if err == nil && adm.Resent {
			// This chunk was queued by an earlier send: answer with that op and
			// queue nothing. Counting it twice was already avoided; queueing it
			// twice would apply its books twice. Neither enqueue nor Release.
			if adm.OpID == "" {
				httputil.RespondWithError(c, http.StatusConflict,
					"this chunk is still being queued by an earlier request; resend it in a moment",
					"BATCH_CHUNK_IN_FLIGHT")
				return
			}
			c.JSON(http.StatusAccepted, gin.H{
				"data": gin.H{
					"op_id":     adm.OpID,
					"requested": len(body.BookIDs),
					// Equal to the first send's: the digest covers write_back,
					// so a resend with another value was refused above.
					"write_back": shouldWriteBack,
					"resent":     true,
				},
			})
			return
		}
		// Only a first-time chunk is released if its enqueue fails.
		admittedBatch = err == nil
		batchToken = adm.Token
	} else if ex := applycap.Refuse("batch-apply-cached", len(body.BookIDs), configuredCap); ex != nil {
		capErr = ex
	}
	if capErr != nil {
		var ex *applycap.ExceededError
		var be *applycap.BatchError
		switch {
		case errors.As(capErr, &ex):
			httputil.RespondWithApplyCapExceeded(c, ex)
		case errors.As(capErr, &be):
			httputil.RespondWithError(c, http.StatusUnprocessableEntity, be.Error(), be.Code())
		default:
			httputil.InternalError(c, "failed to check the apply cap", capErr)
		}
		return
	}

	// Whether the apply's file work MAY rename the files is decided here, once,
	// while the caller is known: library.edit_metadata does not grant renaming,
	// library.organize does. The op runs later with no principal and takes the
	// answer from its params; whether the library wants the rename
	// (auto_rename_on_apply) is read where the file work runs.
	rename := h.mayOrganize(c)
	params := map[string]any{
		"book_ids":   body.BookIDs,
		"write_back": shouldWriteBack,
		"rename":     rename,
	}
	if len(body.Pins) > 0 {
		params["pins"] = body.Pins
	}
	// Only replace is forwarded: fill is the op's default, and leaving it out
	// keeps a fill request byte-identical to one queued before the toggle
	// existed, so the two still merge.
	if mode == metafetch.BulkApplyModeReplace {
		params["mode"] = mode
	}
	opID, err := h.ops.EnqueueOp(c.Request.Context(), "metadata.batch-apply-cached", params)
	if err == nil && admittedBatch {
		h.batchLedger().RecordOp(batchOwner, body.BatchID, *body.BatchIndex, batchToken, opID)
	}
	if err != nil {
		// Nothing was queued: give the chunk back so the client can retry it.
		if admittedBatch {
			h.batchLedger().Release(batchOwner, body.BatchID, *body.BatchIndex, batchToken)
		}
		httputil.InternalError(c, "failed to enqueue metadata apply", err)
		return
	}

	// 202 with an op id, NOT a completed result. The response no longer carries
	// applied_ids/skipped because nothing has been applied yet — the caller polls
	// the op and then re-reads the review list, which is the only description of
	// what actually happened that cannot go stale.
	h.InvalidateReviewSnapshot()
	data := gin.H{
		"op_id":      opID,
		"requested":  len(body.BookIDs),
		"write_back": shouldWriteBack,
	}
	if metafetch.AutoRenamePolicy() && !rename {
		// The library renames applied files, and this caller may not: the
		// metadata and tags are written, the files keep their names.
		data["rename_skipped"] = true
		data["rename_skipped_reason"] = "permission denied: " + string(auth.PermLibraryOrganize)
	}
	c.JSON(http.StatusAccepted, gin.H{"data": data})
}

// ClearMetadataNoMatch handles POST /api/v1/audiobooks/:id/clear-no-match.
//
// Clears a book's MetadataReviewStatus back to null so it re-surfaces in the
// Review dialog. Does not create a rejection record.
func (h *MetadataCacheHandler) ClearMetadataNoMatch(c *gin.Context) {
	id := c.Param("id")
	if h.store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}
	// ModifyBook, not GetBookByID -> UpdateBook(book): the whole-row write
	// reverted any column another writer committed between the read and the
	// write. MetadataReviewStatus is the only column this endpoint owns; a
	// book that already has no status is not written at all.
	book, err := h.store.ModifyBook(id, func(b *database.Book) error {
		if b.MetadataReviewStatus == nil {
			return database.ErrSkipBookWrite
		}
		b.MetadataReviewStatus = nil
		return nil
	})
	if err != nil {
		httputil.InternalError(c, "failed to clear review status", err)
		return
	}
	if book == nil {
		httputil.RespondWithNotFound(c, "audiobook", id)
		return
	}
	h.InvalidateReviewSnapshot()
	httputil.RespondWithOK(c, gin.H{"message": "Review status cleared"})
}

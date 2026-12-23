// file: internal/server/audiobooks_helpers.go
// guid: 439aa827-edea-481d-8918-ddacd2c140b7

// Server-package helpers relocated out of audiobooks_handlers.go when the
// audiobooks HTTP handlers were extracted into the handlers/audiobooks
// sub-package (ADR-003 Phase 4). These helpers STAY in package server
// because they are shared with files that did NOT move:
//
//   - buildAudiobookListResponse — the list-pipeline builder, called by both the
//     relocated ListAudiobooks handler (via the injected buildListResponse
//     closure) and the library list cache warmer (library_list_warmer.go). Its
//     signature + *Server-method form are preserved EXACTLY so existing callers
//     compile unchanged.
//   - buildFacetsResponse (INIT-4 T4) — the facets response builder, called by
//     both the relocated AudiobookFacets handler (via the injected
//     buildFacetsResponse closure, mirroring buildListResponse above) and
//     warmFacetsCache below, so the handler and the startup warmer can never
//     drift into different response shapes. DB-distinct genre/language lists
//     are unconditional; AudiobookService.FacetCounts() (internal/audiobooks/
//     service_facets.go) adds genre_counts/language_counts/tag_counts on
//     success and is skipped (not a 500) on any error, including the
//     nil-index ErrSearchIndexUnavailable sentinel.
//   - warmFacetsCache — the startup facets cache pre-warmer, launched as a
//     goroutine from server_lifecycle.go. facetsCacheKey is shared with the
//     audiobookFacets handler in the sub-package; the string value MUST match
//     (both use "all").
//   - runAutoPurgeSoftDeleted — the auto-purge maintenance op body, called by
//     server_maintenance_deps.go (RunAutoPurgeSoftDeleted). Its only caller is
//     in package server, so no func injection into the sub-package is needed.

package server

import (
	"context"
	"fmt"
	"log/slog"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/gin-gonic/gin"
)

// autoPurgeLog logs the nightly purge's failures through internal/logger (the
// log-injection barrier) rather than a direct slog call.
var autoPurgeLog = logger.New("server.auto-purge")

// buildAudiobookListResponse runs the full /api/v1/audiobooks list pipeline
// (service call, quarantine filter, enrichment, batch file load, fingerprint
// compute, count) and returns the response payload. Shared between the HTTP
// handler (handlers/audiobooks ListAudiobooks, via the injected
// buildListResponse closure) and the startup cache warmer so both produce
// identical results.
func (s *Server) buildAudiobookListResponse(ctx context.Context, limit, offset int, search string, authorID, seriesID *int, filters ListFilters, showQuarantined bool) (gin.H, error) {
	// The page and the total below are two scans over the same filters. With
	// a regex or glob filter they share ONE pattern slot and ONE budget, so
	// the request spends at most one budget and is refused at most once: if
	// the count spends what the page left, the whole response is refused (a
	// page with the page length posing as the total would be a wrong number
	// that reads as a fact).
	ctx, done := audiobooks.WithSharedSearchAllowance(ctx)
	defer done()
	// Push quarantine exclusion DOWN into the indexed scan (and the count) so a
	// page of N returns N non-quarantined books and totalCount agrees. Dropping
	// quarantined rows AFTER pagination (as this used to) made a 500-page return
	// fewer than 500 and made count != items.
	if !showQuarantined {
		filters.ExcludeQuarantined = true
	}

	books, matchTotal, meta, err := s.audiobookService.GetAudiobooksPage(ctx, limit, offset, search, authorID, seriesID, filters)
	if err != nil {
		// A *searchcache.PendingError passes through unwrapped: the handler
		// answers it with 202 and a search ID to poll.
		return nil, err
	}

	// The total is established straight after the page, while the shared
	// allowance is still ours, so the pattern slot can be given back BEFORE the
	// enrichment, file load and fingerprint loop below: none of that does any
	// pattern matching, and holding one of the few slots through it would make
	// a large-limit request refuse other searches for no reason. total is the
	// service's own match count, or -1 when it could not establish one.
	total := matchTotal
	hasFilters := filters.IsPrimaryVersion != nil || filters.ExcludeQuarantined || filters.LibraryState != "" || filters.Tag != "" || len(filters.Tags) > 0
	if search == "" && authorID == nil && seriesID == nil {
		if hasFilters {
			tc, err := s.audiobookService.CountAudiobooksFiltered(ctx, filters)
			if audiobooks.IsSearchLimitError(err) {
				// The shared budget ran out in the count (see the top of
				// this function): refuse the response rather than serve the
				// page length as the total.
				return nil, err
			}
			if err == nil {
				total = tc
			}
		} else {
			if tc, err := s.audiobookService.CountAudiobooks(ctx); err == nil {
				total = tc
			}
		}
	}
	done() // both scans have returned; the deferred call above is the backstop for early returns

	// Every service path applies ExcludeQuarantined before it paginates and
	// counts (the store pushdown, or the service's post-filter where the store
	// cannot). This net is only for a book quarantined after its membership was
	// decided: a cached search ID list or list-cache page read just before the
	// write. It runs after pagination, so when it fires the page is short.
	if !showQuarantined {
		filtered := books[:0]
		for _, b := range books {
			if b.QuarantinedAt == nil {
				filtered = append(filtered, b)
			}
		}
		books = filtered
	}

	// Fetch book_files ONCE up front; thread the map into both enrichment
	// (for duration/file-size aggregation) and the fingerprint compute loop
	// below. Previously each path independently called GetBookFilesForIDsCore.
	bookFilesMap := s.audiobookService.FetchBookFilesForBooks(books)

	enriched := s.audiobookService.EnrichAudiobooksWithNamesAndFiles(books, bookFilesMap)

	for i, book := range enriched {
		files := bookFilesMap[book.ID]
		fpFiles := make([]fingerprint.FileWithFingerprint, len(files))
		for j := range files {
			fpFiles[j] = &files[j]
		}
		status, fpCount, coverage, lastFp := fingerprint.ComputeFingerprintFields(fpFiles)
		enriched[i].FingerprintStatus = status
		enriched[i].FingerprintedFileCount = fpCount
		enriched[i].TotalFileCount = len(files)
		enriched[i].CoveragePercent = coverage
		enriched[i].LastFingerprintedAt = lastFp
	}

	// len(enriched) is the PAGE length. It is only ever the right answer when
	// the page happens to hold every match, which is why reporting it looked
	// correct in casual testing and was wrong the moment a limit bit.
	//
	// Measured on production 2026-08-12 before this change: search=honour
	// reported count=5 at limit=5, count=3 at limit=3 and count=21 at
	// limit=250. The count tracked the limit, so the UI could never show how
	// many matches existed and any "page 2 of N" was fiction.
	totalCount := len(enriched)

	// matchTotal (and total, once the count ran) is -1 when no true total could
	// be established; anything >= 0 is a real match count (exact, or an
	// explicitly-warned lower bound when a post-filter over-fetch window was
	// exhausted). Prefer it.
	if total >= 0 {
		totalCount = total
	}

	resp := gin.H{"items": enriched, "count": totalCount, "limit": limit, "offset": offset}
	if meta.Stale {
		// Served from a cached result that predates a bulk change; a rebuild
		// is running and a later request will see it.
		resp["stale"] = true
	}
	return resp, nil
}

const facetsCacheKey = "all"

// buildFacetsResponse composes the /audiobooks/facets response body: the
// DB-distinct genre/language lists (unconditional, byte-identical to the
// pre-INIT-4-T4 shape) plus best-effort Bleve facet counts. Shared between
// the relocated AudiobookFacets handler (via the injected buildFacetsResponse
// closure passed into audiobookshandler.New, see wire_handlers.go) and
// warmFacetsCache below so both produce the identical shape — see this
// file's package doc comment for why the shared builder lives here rather
// than in the handler sub-package.
//
// Any AudiobookService.FacetCounts() error (including the nil-index
// ErrSearchIndexUnavailable sentinel) fails OPEN: the genre_counts /
// language_counts / tag_counts keys are simply omitted and the DB-distinct
// response is returned unchanged. Only a DB-distinct fetch failure (store
// nil, GetDistinctGenres/Languages erroring) returns a non-nil error here —
// that is the pre-existing 500 path, unaffected by this task.
//
// Concurrent misses (the startup warmer and any handler request that lands
// before it finishes, or after the 24 h TTL) share ONE build through
// s.facetsFlight, cancelled when its last waiter leaves; before this each
// miss ran its own full walk.
func (s *Server) buildFacetsResponse(ctx context.Context) (gin.H, error) {
	return s.facetsFlight.Do(ctx, facetsCacheKey, facetsBuildTimeout, s.buildFacetsResponseUncached)
}

// facetsBuildTimeout caps one shared library-wide facets build.
const facetsBuildTimeout = 2 * time.Minute

func (s *Server) buildFacetsResponseUncached(ctx context.Context) (gin.H, error) {
	_ = ctx // no context-aware call in this path yet; the flight owns cancellation of waiters.
	if s.Ops() == nil {
		return nil, fmt.Errorf("database not initialized")
	}
	genres, err := s.Ops().GetDistinctGenres()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch genres: %w", err)
	}
	languages, err := s.Ops().GetDistinctLanguages()
	if err != nil {
		return nil, fmt.Errorf("failed to fetch languages: %w", err)
	}
	if genres == nil {
		genres = []string{}
	}
	if languages == nil {
		languages = []string{}
	}
	result := gin.H{"genres": genres, "languages": languages}

	if s.audiobookService != nil {
		genreCounts, languageCounts, tagCounts, fcErr := s.audiobookService.FacetCounts()
		if fcErr != nil {
			slog.Debug("facets: Bleve FacetCounts unavailable, serving DB-distinct only", "err", fcErr)
		} else {
			result["genre_counts"] = genreCounts
			result["language_counts"] = languageCounts
			result["tag_counts"] = tagCounts
		}
	}

	return result, nil
}

// warmFacetsCache pre-computes the facets response at startup via
// buildFacetsResponse (shared with the AudiobookFacets handler — see that
// method's doc comment). Called as a goroutine from Server.Start so the
// first Library page load hits the cache instead of triggering a full
// PebbleDB scan.
func (s *Server) warmFacetsCache() {
	if s.Ops() == nil {
		return
	}
	// Wait for memdb (bounded), as the list warmer does: before it publishes,
	// the genre/language counts are full Pebble JSON walks; after, they are
	// in-memory walks. A store without the capability warms at once.
	ctx := s.bgCtx
	if ctx == nil {
		ctx = context.Background()
	}
	if checker, ok := database.AsCapability[memReadyChecker](s.Ops()); ok {
		deadline := time.Now().Add(5 * time.Minute)
		for !checker.IsMemReady() && time.Now().Before(deadline) {
			select {
			case <-ctx.Done():
				return
			case <-time.After(2 * time.Second):
			}
		}
	}
	slog.Info("facets pre-warming genres/languages cache")
	result, err := s.buildFacetsResponse(ctx)
	if err != nil {
		slog.Info("facets warm-up failed", "err", err)
		return
	}
	s.facetsCache.Set(facetsCacheKey, result)
	genreCount, langCount := 0, 0
	if g, ok := result["genres"].([]string); ok {
		genreCount = len(g)
	}
	if l, ok := result["languages"].([]string); ok {
		langCount = len(l)
	}
	slog.Info("facets cache warm genres, languages", "genres_count", genreCount, "languages_count", langCount)
}

// runAutoPurgeSoftDeleted purges soft-deleted books older than the configured
// retention window, emitting activity log entries. Invoked from the maintenance
// plugin (server_maintenance_deps.go RunAutoPurgeSoftDeleted), which is the
// only copy of this body: scheduler.purge-deleted carried a second one until
// 04-P4b. ctx is the op's own context, so the def's Timeout, shutdown, the watchdog
// and a quiesce all stop the purge between books. The def is not Cancellable,
// so a user cancel cannot reach it.
//
// The error it returns is the op's outcome. A pass RunPurge refused (the undo
// records or the operation ledger's by-book index cannot be read: it would
// otherwise end "completed" every night and do nothing) and a pass that stopped
// before deciding every book (purgeStoppedError) both fail the op, as
// library.purge-soft-deleted does. The line it logs is PurgeResult.Summary, so
// the log, the activity entry and the manual op's result say the same things.
//
// It is the one purge with no preview in front of it, so it runs Unattended:
// there is no screen whose counts it could be held to (RunPurge's preview
// binding). It purges only books past the retention window, as before.
func (s *Server) runAutoPurgeSoftDeleted(ctx context.Context, opID string) error {
	// One Snapshot: this runs on a registry worker beside settings saves, and
	// the window and the delete-files switch must come from the same save.
	cfg := config.Snapshot()
	if cfg.PurgeSoftDeletedAfterDays <= 0 {
		return nil
	}
	if s.Ops() == nil || s.audiobookService == nil {
		slog.Debug("Auto-purge skipped database or audiobook service not initialized")
		return nil
	}

	days := cfg.PurgeSoftDeletedAfterDays
	result, err := s.audiobookService.PurgeSoftDeletedUnattended(ctx, cfg.PurgeSoftDeletedDeleteFiles, &days)
	if err != nil {
		// A refused pass still returns its result (StoppedEarly, StopReason).
		if result != nil {
			autoPurgeLog.Warn("Auto-purge failed: %s (%s)", logger.SanitizeLogValue(err.Error()), logger.SanitizeLogValue(result.Summary()))
			activity.EmitInfo(s.activityWriter, opID, "purge-deleted", "purge-deleted", "Purge failed: "+result.Summary())
		} else {
			autoPurgeLog.Warn("Auto-purge failed: %s", logger.SanitizeLogValue(err.Error()))
		}
		return fmt.Errorf("%s: %w", autoPurgeOpID, err)
	}

	msg := result.Summary()
	slog.Info("Auto-purge", "msg", msg)
	activity.EmitInfo(s.activityWriter, opID, "purge-deleted", "purge-deleted", msg,
		activity.TagsIf(result.Purged == 0 && !result.StoppedEarly, activity.NoOpTag)...)
	for _, e := range result.Errors {
		activity.LogBatch(s.activityWriter, opID, "purge-deleted", "purge-deleted",
			activity.BatchItem{Name: e, Detail: "error"})
	}
	return purgeStoppedError(ctx, autoPurgeOpID, result)
}

// autoPurgeOpID is the nightly purge's op id (maintenance.purge-deleted), for
// the errors it ends with.
const autoPurgeOpID = "maintenance.purge-deleted"

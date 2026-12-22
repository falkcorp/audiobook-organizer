// file: internal/server/metadata_ops.go
// guid: fba55738-5898-4950-8e79-3ee008ad0c70
//
// Async-operation machinery for the metadata domain, relocated verbatim from
// metadata_handlers.go (ADR-003 Phase 4) when the 19 metadata HTTP handlers
// moved into internal/server/handlers/metadata. This code is NOT HTTP handlers:
// it stays in package server on the *Server receiver because it is referenced by
// 15+ server-resident files and must keep its exact signatures so every existing
// caller compiles unchanged.
//
//   - registryProgressAdapter (+ UpdateProgress/Log/IsCanceled) — used by every
//     *_ops.go to bridge registry.Reporter → operations.ProgressReporter.
//   - runBulkMetadataFetchAll / runBulkMetadataFetchForBookIDs — the resumable
//     full-library / by-ID metadata fetch cores (the v2 op Run dispatches to them).
//   - runBulkWriteBack — used by duplicates_ops.go / library_writeback_op.go /
//     server_maintenance_deps.go.
//   - runMetadataRefreshScan — used by server_maintenance_deps.go.
//   - resolveFilterToBookIDs — used by metadata_batch_candidates.go and the bulk fetch op.
//   - RegisterBulkMetadataFetchOp + init() — register the v2 OperationDef.
//   - bulkMetadataFetchV2Params alias.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"math/rand/v2"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
	"github.com/falkcorp/audiobook-organizer/internal/querygrammar"
	"github.com/falkcorp/audiobook-organizer/internal/search"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/pkg/ops"
	logging "github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/tasks"
	ulid "github.com/oklog/ulid/v2"
	"golang.org/x/sync/errgroup"
)

// bulkFetchContinuationMargin is how much of the operation's timeout budget is
// reserved for winding down and enqueueing a successor. It must comfortably
// exceed the slowest single book (a full source chain of timing-out providers),
// or the run is killed mid-wind-down and the successor is never queued.
const bulkFetchContinuationMargin = 10 * time.Minute

// nextContinuationParams builds the successor's params for a fetch chain.
//
// Extracted so the property that keeps a chain alive is testable on the real
// code path rather than restated in a test: the successor MUST carry the
// predecessor's run key (it is the ledger key -- a fresh one resumes nothing)
// and MUST differ from the predecessor's params in at least one serialized
// byte, because EnqueueOp returns the existing op id for byte-identical params
// while one is active, silently dropping the successor.
func nextContinuationParams(p handlers.BulkMetadataFetchV2Params, runKey string) handlers.BulkMetadataFetchV2Params {
	next := p
	next.RunKey = runKey
	next.Continuation = p.Continuation + 1
	return next
}

// maxBulkFetchContinuations bounds a chain so a bug that always reports work
// remaining cannot queue links forever. Exceeding it fails loudly rather than
// silently stopping, because a chain that ends quietly is indistinguishable
// from one that finished.
const maxBulkFetchContinuations = 64

// defaultBulkFetchWorkers is the fallback outer-loop pool size when
// config.AppConfig.MetadataScoring.BulkFetchWorkers is unset (<=0). Network-bound,
// deliberately smaller than NumCPU per the CLAUDE.md concurrency mandate.
const defaultBulkFetchWorkers = 4

// bulkFetchWorkers resolves the configured outer-loop worker count, falling back
// to defaultBulkFetchWorkers when unset. Kept trivially greppable so TASK-02 can
// promote the value cleanly.
func bulkFetchWorkers() int {
	if w := config.AppConfig.MetadataScoring.BulkFetchWorkers; w > 0 {
		return w
	}
	return defaultBulkFetchWorkers
}

// defaultWriteBackWorkers is the fallback pool size for the write-back paths
// (runBulkWriteBack, metadata.batch-save) when
// config.AppConfig.MetadataScoring.WriteBackWorkers is unset (<=0). These
// workers are disk/TagLib-bound rather than provider-bound, so the ceiling is
// the library filesystem, not a remote rate limit. 4 replaces the previous
// hardcoded 2.
const defaultWriteBackWorkers = 4

// maxWriteBackWorkers prevents a malformed or overly optimistic configuration
// from saturating the shared filesystem/TagLib resource. The process-wide gate
// below applies this same ceiling across concurrently running operations.
const maxWriteBackWorkers = 8

// writeBackWorkers resolves the configured write-back pool size, falling back to
// defaultWriteBackWorkers when unset. The `> 0` guard is load-bearing, not
// decorative: an unmarshalled config that never set the key yields 0, and a
// zero-sized pool would consume the job channel with nobody draining it.
func writeBackWorkers() int {
	if w := config.AppConfig.MetadataScoring.WriteBackWorkers; w > 0 {
		if w > maxWriteBackWorkers {
			return maxWriteBackWorkers
		}
		return w
	}
	return defaultWriteBackWorkers
}

// runBookFetchPool runs processOne over indices [0,n) on a bounded errgroup pool
// (the CLAUDE.md-sanctioned worker pool — errgroup.Group + SetLimit). Dispatch
// stops promptly when ctx is canceled, and the first non-nil processOne error is
// returned. Per-book fetch errors must be handled INSIDE processOne (record a
// result row, return nil) so a single book never fails the whole op; processOne
// should return an error only for genuine context cancellation.
func runBookFetchPool(ctx context.Context, workers, n int, processOne func(context.Context, int) error) error {
	if workers <= 0 {
		workers = defaultBulkFetchWorkers
	}
	g, gctx := errgroup.WithContext(ctx)
	g.SetLimit(workers)
	for i := range n {
		if gctx.Err() != nil {
			break // stop dispatching promptly on cancellation
		}
		i := i
		g.Go(func() error {
			// Per-item stand-down beat: renews the metadata op's hold on the
			// scan and stops the pool before this book's write if it was lost.
			if err := opsregistry.ScanStandDownCheckpoint(gctx); err != nil {
				return err
			}
			return processOne(gctx, i)
		})
	}
	return g.Wait()
}

// runBulkMetadataFetchAll is the resumable core of the full-library metadata
// fetch. It ONLY fetches and caches — it never writes to book records.
// Results land in PutCachedMetadataFetch so the per-book review UI can show
// them immediately when the user clicks "apply". Idempotent: books with an
// existing OperationResult row are skipped on resume.
// prepareFetchChain applies the bulk-fetch chain policy that both entry points
// need: honour prefer_audible, then drop providers under a global throttle.
//
// 🔴 THE ALL-THROTTLED EARLY STOP IS THE POINT OF THIS FUNCTION.
//
// On 2026-09-03 a run over 22,934 books was cancelled after producing
// `cached:0 not_found:2 errors:348` at book 350 and holding ~99% errors: Google
// Books' DAILY quota was exhausted, and the chain kept calling it once per book
// because a circuit breaker leaves a failing provider in place. Every one of
// those books got a ledger row recording a failure that says nothing about the
// book. Refusing to start is the difference between "22,934 books wrongly
// ledgered" and "0 books touched, and the operation says exactly why".
//
// It returns an error rather than reporting incomplete: incomplete queues a
// CONTINUATION, and a chain of successors each re-discovering the same
// four-hour hold is the hammering this feature exists to stop.
// prepareFetchChain wraps metafetch.PrepareFetchChain with this operation's
// logging context. The policy itself is shared with the maintenance job -- see
// that function's comment for why it is not duplicated here.
func prepareFetchChain(ctx context.Context, chain []metadata.MetadataSource, preferAudible bool) ([]metadata.MetadataSource, error) {
	live, skipped, err := metafetch.PrepareFetchChain(chain, preferAudible)
	if len(skipped) > 0 {
		logger.WarnCtx(ctx, "bulk-metadata-fetch: skipping throttled providers",
			"skipped", strings.Join(skipped, ","), "detail", metadata.HoldSummary(skipped),
			"remaining_providers", len(live))
	}
	if err != nil {
		return nil, fmt.Errorf("bulk_metadata_fetch: %w", err)
	}
	return live, nil
}

func (s *Server) runBulkMetadataFetchAll(
	ctx context.Context,
	opID string,
	params operations.BulkMetadataFetchParams,
	store bulkMetadataFetchStore,
	progress operations.ProgressReporter,
) (incomplete bool, err error) {
	// Create operation context for structured logging
	op := &opContext{
		ID:     opID,
		Type:   "metadata-fetch",
		Status: "pending",
	}
	ctx = logging.WithAttrs(ctx, slog.Any("", op))

	// Total unknown until books load; use placeholder (0/1) to avoid 0/0.
	_ = progress.UpdateProgress(0, 1, "loading books (0/1 0.00%)")

	allBooks, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		op.SetStatus("failed")
		logger.ErrorCtx(ctx, "failed to load all books", "err", err)
		return false, fmt.Errorf("GetAllBooksCore: %w", err)
	}

	maxAge := time.Duration(config.AppConfig.MetadataFetchCacheTTLDays) * 24 * time.Hour

	done, err := bulkFetchDone(ctx, store, opID)
	if err != nil {
		return false, err
	}

	allAuthors, err := store.GetAllAuthors()
	if err != nil {
		return false, fmt.Errorf("GetAllAuthors: %w", err)
	}
	authorByID := make(map[int]string, len(allAuthors))
	for _, a := range allAuthors {
		authorByID[a.ID] = a.Name
	}

	type bookWork struct {
		book       database.BookCore
		authorName string
		identity   string
	}
	var work []bookWork
	var noMatch noMatchSkips // marked-no-match books left out of work; reported in the summary
	var retired retiredSkips // retired (trashed or merged) books left out of work; reported in the summary
	for i := range allBooks {
		b := &allBooks[i]
		if done[b.ID] {
			continue
		}
		if retired.skip(b.IsRetired()) {
			continue
		}
		if noMatch.skip(b.MetadataReviewStatus) {
			continue
		}
		author := ""
		if b.AuthorID != nil {
			author = authorByID[*b.AuthorID]
		}
		// A book with no searchable title of its own (empty, placeholder,
		// chapter number) is NOT left out: a worker resolves a stand-in
		// title for it (resolveBulkFetchQuery) and its identity with it, so
		// there is no identity to probe the cache with here. WalkSourceChain
		// still serves a fresh cached row for the stand-in without a call.
		if metadata.MayBeUnsearchableTitle(b.Title) {
			work = append(work, bookWork{book: *b, authorName: author})
			continue
		}
		// Resolved before the skip_cached probe: the probe must ask for the
		// book's CURRENT search identity, or a row fetched for an older
		// title/author would count as fresh and the book would never refresh.
		identity := metafetch.FetchCacheIdentity(b.Title, author, b.ASIN, b.ISBN13, b.ISBN10)
		// skip_cached: skip books that already have a valid (non-expired) cache entry
		// from any source so we only hit the API for books with no cached data.
		if params.SkipCached {
			hasFreshCache := false
			for _, src := range s.metadataFetchService.BuildSourceChain() {
				if database.CachedMetadataCoversSkip(store, b.ID, metadata.ProviderIDOf(src), src.Name(), identity, maxAge) {
					hasFreshCache = true
					break
				}
			}
			if hasFreshCache {
				continue
			}
		}
		work = append(work, bookWork{book: *b, authorName: author, identity: identity})
	}

	totalBooks := len(done) + len(work)
	alreadyDone := len(done)
	logger.InfoCtx(ctx, "bulk-metadata-fetch books total, already cached, to fetch", "totalBooks", totalBooks, "alreadyDone", alreadyDone, "work_count", len(work))

	noMatch.log(ctx, "bulk-metadata-fetch")
	retired.log(ctx, "bulk-metadata-fetch")

	// Track affected books in operation context
	for i := range work {
		op.AddEntity("books", work[i].book.ID)
	}
	_ = progress.UpdateProgress(alreadyDone, totalBooks,
		fmt.Sprintf("resuming: %d/%d already cached", alreadyDone, totalBooks))

	if len(work) == 0 {
		_ = progress.UpdateProgress(totalBooks, totalBooks, "all books already cached"+noMatch.suffix()+retired.suffix())
		reportMetadataSummary(progress, "no books need a metadata lookup")
		return false, nil
	}

	sourceChain := s.metadataFetchService.BuildSourceChain()
	if len(sourceChain) == 0 {
		sourceChain = []metadata.MetadataSource{metadata.Installed().Source(metadata.SourceIDAudible)}
	}
	// Move Audible to front of chain when preferred, then drop throttled providers.
	sourceChain, err = prepareFetchChain(ctx, sourceChain, params.PreferAudible)
	if err != nil {
		return false, err
	}

	// Counters shared across the worker pool: completed (running total, seeded
	// with the already-cached count) plus found/notFound as atomics. The `done`
	// resume map above is fully built before dispatch and read-only inside workers.
	// Stop accepting new books shortly BEFORE the registry's def.Timeout and
	// hand the remainder to a queued successor.
	//
	// Hitting the wall is not a survivable state for this op: worker.go maps
	// context.DeadlineExceeded to the terminal status "canceled", which
	// ListResumableOperationsV2 excludes -- so a run that times out is dead and
	// every book it had left has no route back. Stopping early is what turns
	// "the 6h run died at 95%" into "the 6h run handed 5% to the next link".
	//
	// A book skipped here writes NO ledger row and bumps NO counter, so the
	// successor sees it as outstanding and picks it up.
	var stoppedEarly atomic.Bool
	deadline, hasDeadline := ctx.Deadline()

	completed := int64(alreadyDone)
	// errored counts books whose providers failed (throttled, broken, or
	// circuit-open) as distinct from books genuinely absent from every
	// catalog. Folding the two together is what made a rate-limited run
	// indistinguishable from a complete one.
	// skipped counts chapter fragments, which are not searched; they used to
	// be folded into notFound.
	var found, notFound, skipped, errored atomic.Int64
	counts := func() string {
		return bulkFetchCounts(found.Load(), notFound.Load(), skipped.Load(), errored.Load()) + noMatch.suffix() + retired.suffix()
	}

	// Per-provider semaphore (fixed cap 2) shared by all workers so N pool workers
	// can never stampede a single provider. Built from the read-only sourceChain.
	sem := metafetch.NewProviderSemaphore(sourceChain, metafetch.DefaultPerProviderFetchCap)
	// One folder memo per run: the resolver lists each book's folder once
	// across all workers, and never lists a library or import root.
	folderMemo := s.newFolderMemo(store)

	// progressMu serializes ProgressReporter calls — the reporter is not assumed
	// concurrency-safe (see runBulkWriteBack for the same precaution).
	var progressMu sync.Mutex
	reportProgress := func(current, total int, message string) {
		progressMu.Lock()
		_ = progress.UpdateProgress(current, total, message)
		progressMu.Unlock()
	}
	// reportOutcome writes one book's outcome line to the op log, under the
	// same lock as progress (the reporter is not assumed concurrency-safe).
	reportOutcome := func(bookID, level, message string) {
		details := "book_id=" + logger.SanitizeLogValue(bookID)
		progressMu.Lock()
		_ = progress.Log(level, message, &details)
		progressMu.Unlock()
	}

	// processOne handles a single book. Its body is the former serial loop body,
	// unchanged except: counters use atomics, the live source calls are wrapped in
	// the per-provider semaphore (cache reads / result writes stay outside), and it
	// returns an error ONLY for genuine context cancellation. A per-book fetch
	// error records a not_found row and returns nil so it never fails the op.
	processOne := func(gctx context.Context, i int) error {
		if gctx.Err() != nil {
			return gctx.Err()
		}
		if hasDeadline && time.Until(deadline) < bulkFetchContinuationMargin {
			stoppedEarly.Store(true)
			return nil
		}
		w := work[i]
		bookID := w.book.ID
		currentAuthor := w.authorName
		release, lerr := bulkFetchHoldBook(gctx, bookID)
		if lerr != nil {
			if gctx.Err() != nil {
				return lerr // the run stopping, not this book
			}
			// The lock itself failed: this book is not fetched this run and,
			// with no ledger row, stays owed for the next one. Counted as an
			// error; the other books go on.
			errored.Add(1)
			reportOutcome(bookID, "warn", "error: could not lock the book: "+logger.SanitizeLogValue(lerr.Error()))
			return nil
		}
		defer release()

		// A title that is empty, a placeholder, a chapter number or a
		// chapter fragment ("06 Chapter 6") is never searched as-is: a
		// catalog answers it with a random entry at ~100% confidence. The
		// book is searched by its transcribed title or folder name instead,
		// and skipped -- with a ledger row and its own line -- only when
		// neither is usable. See resolveBulkFetchQuery.
		q := resolveBulkFetchQuery(store, bookID, w.book.Title, w.book.FilePath, currentAuthor, w.identity, nil, &w.book, folderMemo)
		ref := bulkFetchBook{id: bookID, title: w.book.Title, author: currentAuthor, path: w.book.FilePath, query: q.query}
		if !q.query.Usable {
			if err := saveBulkFetch(ctx, store, &database.OperationResult{
				OperationID: opID,
				BookID:      bookID,
				ResultJSON:  metafetch.LedgerResultJSON(q.skipStatus, "", ""),
				Status:      q.skipStatus,
			}); err != nil {
				return err
			}
			skipped.Add(1)
			reportOutcome(bookID, "info", bulkFetchSkippedNoTitleLine(ref, q.skipKind))
			n := atomic.AddInt64(&completed, 1)
			if n%50 == 0 || int(n) == totalBooks {
				reportProgress(int(n), totalBooks,
					fmt.Sprintf("fetched %d/%d — %s", n, totalBooks, counts()))
			}
			return nil
		}

		out, werr := metafetch.WalkSourceChain(gctx, store, sourceChain, sem, bookID, q.query.Title, metafetch.SearchAuthorHint(currentAuthor), q.identity, maxAge)
		if werr != nil {
			return werr
		}
		// Every provider refused before making a call. Stop the run rather than
		// ledger a failure against this book and every one after it.
		if out.AllThrottled {
			return fmt.Errorf("bulk_metadata_fetch: %w", metafetch.AllThrottledMidRunError(sourceChain))
		}
		resultStatus := out.Status()
		sourceName := out.SourceName
		providerKey := out.ProviderKey
		switch resultStatus {
		case metafetch.FetchStatusCached:
			if werr := metafetch.WriteBackOutcome(store, bookID, out); werr != nil {
				// Still found; only the book's own row is missing, so a later
				// "fetch only what is missing" pass refetches it.
				logger.WarnCtx(gctx, "bulk-metadata-fetch: caching the result failed",
					"book_id", bookID, "provider", providerKey, "error", werr)
			}
			found.Add(1)
		case metafetch.FetchStatusFetchError:
			// Deliberately NOT counted as not_found. Nothing was cached for this
			// book, so a later "fetch only what is missing" pass will retry it --
			// but only if the ledger says the provider failed rather than that the
			// book is absent from every catalog.
			errored.Add(1)
			logger.WarnCtx(gctx, "bulk-metadata-fetch: provider error; book left retryable",
				"book_id", bookID, "provider", out.ErrSource, "error", out.Err)
		default:
			notFound.Add(1)
		}

		if err := saveBulkFetch(ctx, store, &database.OperationResult{
			OperationID: opID,
			BookID:      bookID,
			ResultJSON:  metafetch.LedgerResultJSON(resultStatus, sourceName, out.Variant),
			Status:      resultStatus,
		}); err != nil {
			return err
		}
		outcomeLevel, outcomeMsg := bulkFetchOutcomeLine(ref, out, resultStatus)
		reportOutcome(bookID, outcomeLevel, outcomeMsg)

		n := atomic.AddInt64(&completed, 1)
		if n%50 == 0 || int(n) == totalBooks {
			reportProgress(int(n), totalBooks,
				fmt.Sprintf("fetched %d/%d — %s", n, totalBooks, counts()))
		}

		// Rate-limit live API calls; cache hits are instant so skip the delay.
		// The condition covers a FAILED live call too (sourceName is empty then):
		// gating on success alone meant the pause was skipped exactly when a
		// provider was throttling us, which is when backing off matters most.
		if !out.FromCache() && (sourceName != "" || out.Err != nil) && i < len(work)-1 {
			select {
			case <-gctx.Done():
				return gctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		return nil
	}

	if err := runBookFetchPool(ctx, bulkFetchWorkers(), len(work), processOne); err != nil {
		return false, err
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	finalCount := atomic.LoadInt64(&completed)
	_ = progress.UpdateProgress(int(finalCount), totalBooks,
		fmt.Sprintf("complete %d/%d — %s", finalCount, totalBooks, counts()))
	op.SetStatus("success")
	logger.InfoCtx(ctx, "bulk-metadata-fetch complete", "finalCount", finalCount, "found", found.Load(), "notFound", notFound.Load(),
		"errors", errored.Load(), "no_match_skipped", noMatch.n, "retired_skipped", retired.n, "stopped_early", stoppedEarly.Load())
	if !stoppedEarly.Load() {
		reportMetadataSummary(progress, metadataFetchRunSummary(found.Load(), notFound.Load(), skipped.Load(), errored.Load()))
	}
	return stoppedEarly.Load(), nil
}

// registryProgressAdapter bridges registry.Reporter → operations.ProgressReporter
// so runBulkMetadataFetchAll can be called from a v2 op Run function without changes.
//
// TODO(ADR-003 Phase 2): registryProgressAdapter cannot move to internal/server/handlers
// because it has methods and is used across 20+ *_ops.go files in internal/server.
// Extract it to internal/operations/registry or a dedicated adapter package in Phase 2.
type registryProgressAdapter struct{ r opsregistry.Reporter }

func (a registryProgressAdapter) UpdateProgress(current, total int, message string) error {
	return a.r.UpdateProgress(current, total, message)
}
func (a registryProgressAdapter) Log(level, message string, details *string) error {
	l := slog.LevelInfo
	switch level {
	case "warn", "warning":
		l = slog.LevelWarn
	case "error":
		l = slog.LevelError
	case "debug":
		l = slog.LevelDebug
	}
	var attrs []slog.Attr
	if details != nil {
		attrs = append(attrs, slog.String("details", *details))
	}
	return a.r.Log(l, message, attrs...)
}
func (a registryProgressAdapter) IsCanceled() bool { return a.r.IsCanceled() }

// LogAttrs implements operations.AttrReporter so structured attributes (a
// scan's per-file failure path and reason, for one) reach the v2 op log as
// attrs instead of being flattened into a "details" string.
func (a registryProgressAdapter) LogAttrs(level slog.Level, message string, attrs ...slog.Attr) error {
	return a.r.Log(level, message, attrs...)
}

// bulkMetadataFetchV2Params aliases the canonical type from internal/server/handlers.
type bulkMetadataFetchV2Params = handlers.BulkMetadataFetchV2Params

// searchBusyRetries is how many times a background resolve runs while every
// pattern slot is busy (querygrammar.BusyError) before it gives up, and
// searchBusyRetryWait how long it waits between tries: 1-4 s, jittered so
// queued operations do not retry in step. A var so tests can shorten it.
const searchBusyRetries = 5

var searchBusyRetryWait = func() time.Duration {
	return time.Second + rand.N(3*time.Second)
}

// retryWhileSearchBusy runs resolve, and runs it again after a pause while
// it fails only because every pattern slot is busy: that is a moment of
// load, not a fact about the filter, and a background operation can wait it
// out where an HTTP request answers 503. A spent budget
// (querygrammar.TooSlowError) and every other error are returned at once;
// a cancelled ctx stops the waiting.
func retryWhileSearchBusy(ctx context.Context, resolve func() ([]string, error)) ([]string, error) {
	for attempt := 1; ; attempt++ {
		ids, err := resolve()
		var busy *querygrammar.BusyError
		if err == nil || !errors.As(err, &busy) || attempt == searchBusyRetries {
			return ids, err
		}
		timer := time.NewTimer(searchBusyRetryWait())
		select {
		case <-timer.C:
		case <-ctx.Done():
			timer.Stop()
			return nil, ctx.Err()
		}
	}
}

// resolveFilterToBookIDs translates a FilterSpec into a concrete list of primary-
// version book IDs.  IsPrimaryVersion=true and quarantine exclusion are always
// applied.  If f.OnlyUnmatched is set, books that already have a "matched"
// candidate in the most-recent metadata_candidate_fetch result are removed.
// If f.OnlyParsedTranscription is set, books whose Whisper intro produced no
// parsed title (TranscribedTitle empty) are removed — this is safe against the
// memdb projection because stripBookForMemdb does not clear TranscribedTitle.
//
// A per-user term (read_status, progress_pct, last_played) in the search text or in
// FieldFilters is judged against viewerID's listening rows, exactly as the Library
// list judges it for the signed-in user: the field filters travel as
// ListFilters.PerUserFilters and the search text through the same GetAudiobooks
// path, both with UserID set, so there is no second matcher here to drift.
//
// With no viewerID (auth off, or an operation row that records no actor) such a
// term is REFUSED, not dropped: there is no listening state to judge it by.
// Dropping it (what the field filters did until 2026-10-26) widened "my finished
// books" to every book, and the search text path ignores a per-user term when no
// user is present (searchWithBleve). The web select-all filter can carry such
// terms (buildSelectAllFilter), so the refusal is here, where the op's target set
// is decided, not only in the UI. A spec with no per-user term resolves the same
// with or without a viewerID.
func (s *Server) resolveFilterToBookIDs(ctx context.Context, f operations.FilterSpec, viewerID string) ([]string, error) {
	if viewerID == "" {
		if err := refuseUnscopedPerUserTerms(f); err != nil {
			return nil, err
		}
	}
	trueVal := true
	filters := ListFilters{
		IsPrimaryVersion: &trueVal,
		LibraryState:     f.LibraryState,
		Tag:              f.Tag,
		Tags:             f.Tags,
		UserID:           viewerID,
	}
	for _, ff := range f.FieldFilters {
		// Refuse an empty value rather than resolving it. strings.Contains(x, "")
		// is always true, so an empty-valued filter matches EVERY book — and this
		// function resolves to concrete book IDs for a BACKGROUND OPERATION with
		// a limit of 100,000. Silently widening a targeted op to the whole
		// library is exactly the base64 op-params defect (#2309) one level down,
		// and unlike the list endpoint there is no HTTP boundary here to catch
		// it: params arrive already deserialized from the operation queue.
		if ff.Value == "" {
			return nil, fmt.Errorf("filter on %q has an empty value, which would match every "+
				"book and target the entire library; refusing to resolve it", ff.Field)
		}
		filter := FieldFilter{
			Field:   ff.Field,
			Value:   ff.Value,
			Negated: ff.Negated,
			Quoted:  ff.Quoted,
		}
		// The split the Library list makes (handlers/audiobooks parseListRequest):
		// per-user fields are matched against UserID's rows, the rest against the
		// book. Reaching here with a per-user field means viewerID is set, because
		// the guard above refuses it otherwise.
		if IsPerUserField(ff.Field) {
			filters.PerUserFilters = append(filters.PerUserFilters, filter)
		} else {
			filters.FieldFilters = append(filters.FieldFilters, filter)
		}
	}
	var authorID, seriesID *int
	if f.AuthorID != nil {
		v := int(*f.AuthorID)
		authorID = &v
	}
	if f.SeriesID != nil {
		v := int(*f.SeriesID)
		seriesID = &v
	}
	books, err := s.audiobookService.GetAudiobooks(ctx, 100000, 0, f.Search, authorID, seriesID, filters)
	if err != nil {
		return nil, fmt.Errorf("resolve filter: %w", err)
	}
	ids := make([]string, 0, len(books))
	for _, b := range books {
		if b.QuarantinedAt != nil {
			continue
		}
		if f.OnlyParsedTranscription &&
			(b.TranscribedTitle == nil || strings.TrimSpace(*b.TranscribedTitle) == "") {
			continue
		}
		ids = append(ids, b.ID)
	}
	if f.OnlyUnmatched {
		matched := metabatch.LatestMatchedBookIDs(ctx, s.Ops(), s.runRowsClient())
		filtered := ids[:0]
		for _, id := range ids {
			if !matched[id] {
				filtered = append(filtered, id)
			}
		}
		ids = filtered
	}
	return ids, nil
}

// bulkFetchSelectionIsWholeLibrary reports whether a selection asks for the whole
// library: it names neither a filter nor any book. This is the ONLY shape that may
// reach runBulkMetadataFetchAll. A selection that names a filter or books but
// resolved to zero IDs asked for something narrower and must fetch nothing.
func bulkFetchSelectionIsWholeLibrary(sel operations.SelectionSpec) bool {
	return sel.Filter == nil && len(sel.BookIDs) == 0
}

// opActorIdentity is who an operation row says enqueued it, as the registry
// recorded it from the verified request (servermiddleware.ActorOptions).
type opActorIdentity struct {
	userID      string
	authMethod  string
	permissions []string // nil when the row recorded no set
}

// options replays the identity onto a successor op, so a chain keeps acting for
// the user who started it. Empty for an op that had no actor.
func (a opActorIdentity) options() []opsregistry.EnqueueOption {
	if a.userID == "" {
		return nil
	}
	opts := []opsregistry.EnqueueOption{opsregistry.WithActor(a.userID)}
	if a.authMethod != "" {
		opts = append(opts, opsregistry.WithActorAuthMethod(a.authMethod))
	}
	if a.permissions != nil {
		opts = append(opts, opsregistry.WithActorPermissions(a.permissions))
	}
	return opts
}

// opActor reads the actor recorded on operation row opID. A zero identity with a
// nil error means no user enqueued it (or opID is unknown, e.g. a test reporter);
// an error means the row could not be read, which the caller reports only if the
// answer mattered.
func (s *Server) opActor(opID string) (opActorIdentity, error) {
	if opID == "" {
		return opActorIdentity{}, nil
	}
	ops := database.GetOpsV2(s.Ops())
	if ops == nil {
		return opActorIdentity{}, errors.New("operation store cannot read this run's row")
	}
	row, err := ops.GetOperationV2(opID)
	if err != nil {
		return opActorIdentity{}, fmt.Errorf("read operation %s: %w", opID, err)
	}
	if row == nil || row.ActorUserID == nil {
		return opActorIdentity{}, nil
	}
	return opActorIdentity{userID: *row.ActorUserID, authMethod: row.ActorAuthMethod, permissions: row.ActorPermissions}, nil
}

// refuseUnscopedPerUserTerms is resolveFilterToBookIDs's guard for a call with no
// viewer: a FilterSpec that names a per-user field, in FieldFilters or in the
// search text, cannot be resolved without one, and resolving it anyway would target
// books the person never selected.
func refuseUnscopedPerUserTerms(f operations.FilterSpec) error {
	for _, ff := range f.FieldFilters {
		if IsPerUserField(ff.Field) {
			return fmt.Errorf("filter on %q is a per-user field and a background operation has no "+
				"viewer to read it for; refusing to resolve it rather than target the whole library", ff.Field)
		}
	}
	if search.QueryNamesPerUserTerm(f.Search) {
		return fmt.Errorf("the search %q names a per-user field (read_status, progress_pct, last_played) "+
			"and a background operation has no viewer to read it for; refusing to resolve it rather "+
			"than target the whole library", f.Search)
	}
	return nil
}

// RegisterBulkMetadataFetchOp registers the "library.bulk-metadata-fetch" v2
// OperationDef so that POST /api/v1/operations/v2 with def_id "bulk_metadata_fetch"
// shows in the bell, is resumable, and can be cancelled.
func (s *Server) RegisterBulkMetadataFetchOp(reg *opsregistry.Registry) error {
	return reg.RegisterOp(s.bulkMetadataFetchDef(reg))
}

// bulkMetadataFetchOpID is library.bulk-metadata-fetch.
const bulkMetadataFetchOpID = "library.bulk-metadata-fetch"

// bulkMetadataFetchDef is HEAD's definition of library.bulk-metadata-fetch. reg is
// the registry a continuation is queued on; the native kind never runs HEAD's Run,
// so it passes nil.
func (s *Server) bulkMetadataFetchDef(reg *opsregistry.Registry) opsregistry.OperationDef {
	return opsregistry.OperationDef{
		ID:              bulkMetadataFetchOpID,
		Liveness:        opsregistry.LivenessManual,
		Plugin:          "library",
		DisplayName:     "Bulk Metadata Fetch",
		Description:     "Fetch and cache external metadata for a set of audiobooks. Nothing is written to book records — results appear in the per-book review UI.",
		DefaultPriority: opsregistry.PriorityNormal,
		Cancellable:     true,
		Timeout:         6 * time.Hour,
		ResumePolicy:    opsregistry.ResumeRestart,
		ConcurrencyKey:  bulkMetadataFetchOpID,
		// A selection with a per-user filter (read_status, progress_pct, last_played)
		// is judged by the rows of the user who enqueued the run (opActor). The
		// ConcurrencyKey dedupe folds a byte-identical request into the active run,
		// so without this user B's identical selection would be handed user A's run
		// and judged by A's rows. Same mechanism as the diagnostics export.
		DedupeSameActorOnly: true,
		Permissions:         []auth.Permission{auth.PermLibraryEditMetadata},
		Capabilities:        []opsregistry.Capability{opsregistry.CapNetworkGeneric, opsregistry.CapLibraryRead},
		Run: func(ctx context.Context, rawParams json.RawMessage, reporter opsregistry.Reporter) error {
			var p bulkMetadataFetchV2Params
			if len(rawParams) > 0 {
				if err := json.Unmarshal(rawParams, &p); err != nil {
					return fmt.Errorf("bulk_metadata_fetch: decode params: %w", err)
				}
			}
			h := headBulkFetch{s: s, reg: reg}
			return bulkMetadataFetchCore(ctx, p, bulkMetadataFetchEnv{
				t7Env:     t7HeadEnv(reporter, true),
				Store:     h,
				Writer:    h,
				StandDown: s.t7HeadMetadataStandDown(reporter),
			})
		},
	}
}

// bulkFetchOpStore is the reads of library.bulk-metadata-fetch.
type bulkFetchOpStore interface {
	// Ready reports whether the library store is initialized.
	Ready() bool
	// OpActor is the user the run acts for, read off its operation row.
	OpActor(opID string) (opActorIdentity, error)
	// ResolveFilter resolves a selection's filter to book ids for viewerID.
	ResolveFilter(ctx context.Context, f operations.FilterSpec, viewerID string) ([]string, error)
}

// bulkFetchOpWriter is the writes of library.bulk-metadata-fetch. The two
// engines read the library and the provider caches and write the chain's
// OperationResult ledger and the metadata cache rows; they are the server's
// resumable fetch cores, handed the run's progress reporter.
type bulkFetchOpWriter interface {
	// FetchForBookIDs fetches and caches metadata for the given books
	// (runBulkMetadataFetchForBookIDs).
	FetchForBookIDs(ctx context.Context, opID string, bookIDs []string, params operations.BulkMetadataFetchParams, progress operations.ProgressReporter) (incomplete bool, err error)
	// FetchAll fetches the whole library (runBulkMetadataFetchAll).
	FetchAll(ctx context.Context, opID string, params operations.BulkMetadataFetchParams, progress operations.ProgressReporter) (incomplete bool, err error)
	// EnqueueContinuation queues the chain's next link, acting for the same user.
	EnqueueContinuation(ctx context.Context, next bulkMetadataFetchV2Params, actor opActorIdentity) (string, error)
}

// bulkMetadataFetchEnv is what the shared core takes from its shell (rules R2, R10).
type bulkMetadataFetchEnv struct {
	t7Env
	Store     bulkFetchOpStore
	Writer    bulkFetchOpWriter
	StandDown t7StandDown
}

// bulkMetadataFetchCore is the body of library.bulk-metadata-fetch, shared by
// HEAD's shell and the native kind.
func bulkMetadataFetchCore(ctx context.Context, p bulkMetadataFetchV2Params, env bulkMetadataFetchEnv) (retErr error) {
	// Metadata is never applied during a library scan: hold the scan stand-down
	// before the first write (fails the op if the scan does not park).
	hold, sdErr := env.StandDown(ctx, "library.bulk-metadata-fetch apply")
	if sdErr != nil {
		return sdErr
	}
	defer func() { retErr = hold.Finish(retErr) }()
	ctx, env.t7Env = t7Rebind(ctx, env.t7Env, hold)

	if !env.Store.Ready() {
		return fmt.Errorf("bulk_metadata_fetch: database not initialized")
	}

	// Each native run owns its results. Continuations share only the skip set.
	runKey := strings.TrimSpace(p.RunKey)
	if runKey == "" {
		runKey = env.OpID
		if runKey == "" {
			runKey = ulid.Make().String()
		}
	}
	opID := runKey

	if p.Continuation > maxBulkFetchContinuations {
		return fmt.Errorf("bulk_metadata_fetch: chain %s exceeded %d continuations; refusing to queue another",
			runKey, maxBulkFetchContinuations)
	}

	fetchParams := operations.BulkMetadataFetchParams{
		PreferAudible: p.PreferAudible,
		SkipCached:    p.ResolveSkipCached(),
	}

	progress := env.reporter()

	// The user this run acts for, read off the operation row (stamped from the
	// verified request at enqueue, never from params a caller could write). A
	// selection that carries a per-user filter is judged against that user's
	// listening rows; without one it is refused (resolveFilterToBookIDs).
	actor, actorErr := env.Store.OpActor(env.OpID)
	bookIDs, err := operations.ResolveBookIDs(p.Selection, func(f operations.FilterSpec) ([]string, error) {
		ids, rerr := retryWhileSearchBusy(ctx, func() ([]string, error) { return env.Store.ResolveFilter(ctx, f, actor.userID) })
		if rerr != nil && actorErr != nil {
			rerr = fmt.Errorf("%w (the requesting user could not be read from the operation row: %v)", rerr, actorErr)
		}
		return ids, rerr
	})
	if err != nil {
		return fmt.Errorf("bulk_metadata_fetch: resolve selection: %w", err)
	}

	var incomplete bool
	switch {
	case len(bookIDs) > 0:
		incomplete, err = env.Writer.FetchForBookIDs(ctx, opID, bookIDs, fetchParams, progress)
	case bulkFetchSelectionIsWholeLibrary(p.Selection):
		incomplete, err = env.Writer.FetchAll(ctx, opID, fetchParams, progress)
	default:
		// A selection WAS given and it resolved to nothing (a filter nobody
		// matches, a per-user filter that matches none of this user's books).
		// That is a finished run over zero books, not a request for the whole
		// library: falling through to runBulkMetadataFetchAll here widened the
		// op to every book.
		env.Log(slog.LevelInfo, "bulk_metadata_fetch: the selection resolved to no books; nothing to fetch")
		env.progress(0, 0, "selection resolved to no books")
		env.summary("no books matched the selection")
		return nil
	}
	if err != nil {
		return err
	}
	if !incomplete {
		return nil
	}

	// Work was left behind because the timeout was approaching. Queue the
	// next link. ctx.Err() guards the case where the run stopped because
	// the USER canceled it -- continuing that chain would resurrect work
	// somebody deliberately killed.
	if ctx.Err() != nil {
		return nil
	}
	next := nextContinuationParams(p, runKey)
	// The continuation re-resolves the same selection, so it must act for the
	// same user: an op enqueued with no actor would refuse a per-user filter
	// on its second link.
	nextID, eerr := env.Writer.EnqueueContinuation(ctx, next, actor)
	if eerr != nil {
		// Not fatal to THIS run -- the books it did fetch are cached and
		// ledgered -- but it does end the chain, so say so loudly rather
		// than reporting a clean finish.
		logger.ErrorCtx(ctx, "bulk-metadata-fetch: could not queue continuation; chain ends here",
			"run_key", runKey, "continuation", next.Continuation, "err", eerr)
		return fmt.Errorf("bulk_metadata_fetch: queue continuation %d: %w", next.Continuation, eerr)
	}
	if nextID == "" {
		return fmt.Errorf("bulk_metadata_fetch: continuation %d returned an empty op id", next.Continuation)
	}
	logger.InfoCtx(ctx, "bulk-metadata-fetch: queued continuation",
		"run_key", runKey, "continuation", next.Continuation, "next_op_id", nextID)
	env.Log(slog.LevelInfo, "stopped before timeout; queued continuation",
		slog.String("next_op_id", nextID), slog.Int("continuation", next.Continuation))
	env.summary("remaining metadata lookups queued for another run")
	return nil
}

// headBulkFetch is HEAD's side of both interfaces: the server's store and fetch
// cores.
type headBulkFetch struct {
	s   *Server
	reg *opsregistry.Registry
}

func (h headBulkFetch) Ready() bool { return h.s.storeForWiring() != nil }

func (h headBulkFetch) OpActor(opID string) (opActorIdentity, error) { return h.s.opActor(opID) }

func (h headBulkFetch) ResolveFilter(ctx context.Context, f operations.FilterSpec, viewerID string) ([]string, error) {
	return h.s.resolveFilterToBookIDs(ctx, f, viewerID)
}

func (h headBulkFetch) FetchForBookIDs(ctx context.Context, opID string, bookIDs []string, params operations.BulkMetadataFetchParams, progress operations.ProgressReporter) (bool, error) {
	return h.s.runBulkMetadataFetchForBookIDs(ctx, opID, bookIDs, params, h.s.storeForWiring(), progress)
}

func (h headBulkFetch) FetchAll(ctx context.Context, opID string, params operations.BulkMetadataFetchParams, progress operations.ProgressReporter) (bool, error) {
	return h.s.runBulkMetadataFetchAll(ctx, opID, params, h.s.storeForWiring(), progress)
}

func (h headBulkFetch) EnqueueContinuation(ctx context.Context, next bulkMetadataFetchV2Params, actor opActorIdentity) (string, error) {
	return h.reg.EnqueueOp(ctx, bulkMetadataFetchOpID, next, actor.options()...)
}

// bulkFetchHoldBook locks one book (internal/booklock) for its whole step of a
// bulk fetch: the chain walk and every write of the book's own cache rows
// (its metadata_fetch_cache:<id>: rows and its pcache:book:<id> pointer row),
// the promise behind the kind's PerItem(metadata_cache). A job writing this
// book waits for this one book only. The book was read when the work list
// was built, before the lock; the rows the walk writes carry the search
// identity they were fetched for, so a row fetched for a title the book has
// since lost is never served for the new one. A cancelled wait is the run's
// cancellation, returned as such; any other failure is the caller's to count
// as this book's error, without stopping the other books.
func bulkFetchHoldBook(ctx context.Context, bookID string) (func(), error) {
	release, err := booklock.Hold(ctx, bookID)
	if err != nil {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		return nil, fmt.Errorf("lock book %s: %w", bookID, err)
	}
	return release, nil
}

// bulkMetadataFetchNative is the native books.library.bulk-metadata-fetch kind.
// HEAD has no preview, so a Preview run is refused. It writes the chain's result
// ledger and the metadata cache, not the book rows. The engines run their own
// worker pools (bulkFetchWorkers), so the shell hands them no pool.
func (s *Server) bulkMetadataFetchNative(deps t7Deps, sched func(tasks.Kind) *tasks.Schedule) tasks.Definition {
	kind := t7KindFor(bulkMetadataFetchOpID)
	c := t7Common(s.bulkMetadataFetchDef(nil), sched)
	c.Resume = t7Resume(opsregistry.ResumeRestart, false)
	// metadata_cache per item: each book's fetch rows and pointer row are
	// written while the book is held (bulkFetchHoldBook). provider_answers:
	// the chain walk fills the shared pcache:q: rows, which no book's lock
	// covers.
	c.Effects = t7Writes(ops.ResOperations, ops.ResMetadataCache, ops.ResProviderAnswers).
		PerItem(t7Res(ops.ResMetadataCache)...)
	// A chain's next link is a run of this same kind (EnqueueContinuation).
	c.Enqueues = []tasks.Kind{kind}
	return tasks.Task(kind, tasks.TaskSpec[json.RawMessage, struct{}]{
		Common: c,
		Run: func(rc *tasks.RC, raw json.RawMessage) (struct{}, error) {
			if err := t7LiveOnly(rc, kind); err != nil {
				return struct{}{}, err
			}
			p, err := t7DecodeNative[bulkMetadataFetchV2Params](kind, raw)
			if err != nil {
				return struct{}{}, err
			}
			if err := t7NeedStore(kind, deps); err != nil {
				return struct{}{}, err
			}
			w, err := t7NewWriter(kind, deps, rc)
			if err != nil {
				return struct{}{}, err
			}
			return struct{}{}, bulkMetadataFetchCore(runrecords.WithRun(rc.Context(), rc, s.coreTaskClient()), p, bulkMetadataFetchEnv{
				t7Env:     t7NativeEnv(rc),
				Store:     deps.Store,
				Writer:    w,
				StandDown: t7NativeStandDown(rc, deps.StandDownKey),
			})
		},
	})
}

// runBulkMetadataFetchForBookIDs fetches and caches metadata for a specific set
// of books identified by ID. It shares resume semantics with runBulkMetadataFetchAll:
// books that already have an OperationResult row for this opID are skipped.
func (s *Server) runBulkMetadataFetchForBookIDs(
	ctx context.Context,
	opID string,
	bookIDs []string,
	params operations.BulkMetadataFetchParams,
	store bulkMetadataFetchByIDStore,
	progress operations.ProgressReporter,
) (incomplete bool, err error) {
	// Create operation context for structured logging
	op := &opContext{
		ID:     opID,
		Type:   "metadata-fetch-ids",
		Status: "pending",
	}
	ctx = logging.WithAttrs(ctx, slog.Any("", op))
	// Track requested books in operation context
	op.AddEntity("books", bookIDs...)

	_ = progress.UpdateProgress(0, len(bookIDs), "loading books")

	maxAge := time.Duration(config.AppConfig.MetadataFetchCacheTTLDays) * 24 * time.Hour

	done, err := bulkFetchDone(ctx, store, opID)
	if err != nil {
		return false, err
	}

	var authorByID map[int]string
	if len(bookIDs) >= 100 {
		allAuthors, _ := store.GetAllAuthors()
		authorByID = make(map[int]string, len(allAuthors))
		for _, a := range allAuthors {
			authorByID[a.ID] = a.Name
		}
	}

	type bookWork struct {
		book       database.Book
		authorName string
		identity   string
	}
	var work []bookWork
	var noMatch noMatchSkips // marked-no-match books left out of work; reported in the summary
	var retired retiredSkips // retired (trashed or merged) books left out of work; reported in the summary
	for _, id := range bookIDs {
		if done[id] {
			continue
		}
		b, err := store.GetBookByID(id)
		if err != nil || b == nil {
			continue
		}
		if retired.skip(b.IsRetired()) {
			continue
		}
		if noMatch.skip(b.MetadataReviewStatus) {
			continue
		}
		author := ""
		if b.AuthorID != nil {
			if authorByID != nil {
				author = authorByID[*b.AuthorID]
			} else if a, aerr := store.GetAuthorByID(*b.AuthorID); aerr == nil && a != nil {
				author = a.Name
			}
		}
		// No searchable title of its own: a worker resolves a stand-in (see
		// runBulkMetadataFetchAll and resolveBulkFetchQuery).
		if metadata.MayBeUnsearchableTitle(b.Title) {
			work = append(work, bookWork{book: *b, authorName: author})
			continue
		}
		// Resolved before the skip_cached probe: the probe must ask for the
		// book's CURRENT search identity, or a row fetched for an older
		// title/author would count as fresh and the book would never refresh.
		identity := metafetch.FetchCacheIdentity(b.Title, author, b.ASIN, b.ISBN13, b.ISBN10)
		if params.SkipCached {
			hasFresh := false
			for _, src := range s.metadataFetchService.BuildSourceChain() {
				if database.CachedMetadataCoversSkip(store, id, metadata.ProviderIDOf(src), src.Name(), identity, maxAge) {
					hasFresh = true
					break
				}
			}
			if hasFresh {
				continue
			}
		}
		work = append(work, bookWork{book: *b, authorName: author, identity: identity})
	}

	alreadyDone := len(done)
	totalBooks := alreadyDone + len(work)
	logger.InfoCtx(ctx, "bulk-metadata-fetch-ids total, done, to fetch", "totalBooks", totalBooks, "alreadyDone", alreadyDone, "work_count", len(work))
	noMatch.log(ctx, "bulk-metadata-fetch-ids")
	retired.log(ctx, "bulk-metadata-fetch-ids")
	_ = progress.UpdateProgress(alreadyDone, totalBooks,
		fmt.Sprintf("resuming: %d/%d already done", alreadyDone, totalBooks))

	sourceChain := s.metadataFetchService.BuildSourceChain()
	sourceChain, err = prepareFetchChain(ctx, sourceChain, params.PreferAudible)
	if err != nil {
		return false, err
	}

	// Counters shared across the worker pool: completed (running total, seeded with
	// the already-done count) plus found/notFound as atomics. The `done` resume map
	// above is fully built before dispatch and read-only inside workers.
	// Stop accepting new books shortly BEFORE the registry's def.Timeout and
	// hand the remainder to a queued successor.
	//
	// Hitting the wall is not a survivable state for this op: worker.go maps
	// context.DeadlineExceeded to the terminal status "canceled", which
	// ListResumableOperationsV2 excludes -- so a run that times out is dead and
	// every book it had left has no route back. Stopping early is what turns
	// "the 6h run died at 95%" into "the 6h run handed 5% to the next link".
	//
	// A book skipped here writes NO ledger row and bumps NO counter, so the
	// successor sees it as outstanding and picks it up.
	var stoppedEarly atomic.Bool
	deadline, hasDeadline := ctx.Deadline()

	completed := int64(alreadyDone)
	// errored counts books whose providers failed (throttled, broken, or
	// circuit-open) as distinct from books genuinely absent from every
	// catalog. Folding the two together is what made a rate-limited run
	// indistinguishable from a complete one.
	// skipped counts chapter fragments, which are not searched; they used to
	// be folded into notFound.
	var found, notFound, skipped, errored atomic.Int64
	counts := func() string {
		c := bulkFetchCounts(found.Load(), notFound.Load(), skipped.Load(), errored.Load())
		return c + noMatch.suffix() + retired.suffix()
	}

	// Per-provider semaphore (fixed cap 2) shared by all workers, built from the
	// read-only sourceChain — see runBulkMetadataFetchAll.
	sem := metafetch.NewProviderSemaphore(sourceChain, metafetch.DefaultPerProviderFetchCap)
	// One folder memo per run: the resolver lists each book's folder once
	// across all workers, and never lists a library or import root.
	folderMemo := s.newFolderMemo(store)

	var progressMu sync.Mutex
	reportProgress := func(current, total int, message string) {
		progressMu.Lock()
		_ = progress.UpdateProgress(current, total, message)
		progressMu.Unlock()
	}
	// reportOutcome writes one book's outcome line to the op log, under the
	// same lock as progress (the reporter is not assumed concurrency-safe).
	reportOutcome := func(bookID, level, message string) {
		details := "book_id=" + logger.SanitizeLogValue(bookID)
		progressMu.Lock()
		_ = progress.Log(level, message, &details)
		progressMu.Unlock()
	}

	// processOne handles one book; body is the former serial loop body, unchanged
	// except counters are atomics and the live source calls are wrapped in the
	// per-provider semaphore (cache reads / result writes stay outside). Returns an
	// error only for genuine context cancellation; per-book fetch errors record a
	// not_found row and return nil.
	processOne := func(gctx context.Context, i int) error {
		if gctx.Err() != nil {
			return gctx.Err()
		}
		if hasDeadline && time.Until(deadline) < bulkFetchContinuationMargin {
			stoppedEarly.Store(true)
			return nil
		}
		w := work[i]
		bookID := w.book.ID
		release, lerr := bulkFetchHoldBook(gctx, bookID)
		if lerr != nil {
			if gctx.Err() != nil {
				return lerr // the run stopping, not this book
			}
			// The lock itself failed: this book is not fetched this run and,
			// with no ledger row, stays owed for the next one. Counted as an
			// error; the other books go on.
			errored.Add(1)
			reportOutcome(bookID, "warn", "error: could not lock the book: "+logger.SanitizeLogValue(lerr.Error()))
			return nil
		}
		defer release()

		// A title not worth searching is replaced by a stand-in, or the book
		// is skipped with its own line (see runBulkMetadataFetchAll). The full
		// book is already in hand here, so only its files are read.
		q := resolveBulkFetchQuery(store, bookID, w.book.Title, w.book.FilePath, w.authorName, w.identity, &w.book, nil, folderMemo)
		ref := bulkFetchBook{id: bookID, title: w.book.Title, author: w.authorName, path: w.book.FilePath, query: q.query}
		if !q.query.Usable {
			if err := saveBulkFetch(ctx, store, &database.OperationResult{
				OperationID: opID,
				BookID:      bookID,
				ResultJSON:  metafetch.LedgerResultJSON(q.skipStatus, "", ""),
				Status:      q.skipStatus,
			}); err != nil {
				return err
			}
			skipped.Add(1)
			reportOutcome(bookID, "info", bulkFetchSkippedNoTitleLine(ref, q.skipKind))
			n := atomic.AddInt64(&completed, 1)
			if n%50 == 0 || int(n) == totalBooks {
				reportProgress(int(n), totalBooks,
					fmt.Sprintf("fetched %d/%d — %s", n, totalBooks, counts()))
			}
			return nil
		}

		out, werr := metafetch.WalkSourceChain(gctx, store, sourceChain, sem, bookID, q.query.Title, metafetch.SearchAuthorHint(w.authorName), q.identity, maxAge)
		if werr != nil {
			return werr
		}
		// Every provider refused before making a call. Stop the run rather than
		// ledger a failure against this book and every one after it.
		if out.AllThrottled {
			return fmt.Errorf("bulk_metadata_fetch: %w", metafetch.AllThrottledMidRunError(sourceChain))
		}
		resultStatus := out.Status()
		sourceName := out.SourceName
		providerKey := out.ProviderKey
		switch resultStatus {
		case metafetch.FetchStatusCached:
			if werr := metafetch.WriteBackOutcome(store, bookID, out); werr != nil {
				// Still found; only the book's own row is missing, so a later
				// "fetch only what is missing" pass refetches it.
				logger.WarnCtx(gctx, "bulk-metadata-fetch: caching the result failed",
					"book_id", bookID, "provider", providerKey, "error", werr)
			}
			found.Add(1)
		case metafetch.FetchStatusFetchError:
			// Deliberately NOT counted as not_found. Nothing was cached for this
			// book, so a later "fetch only what is missing" pass will retry it --
			// but only if the ledger says the provider failed rather than that the
			// book is absent from every catalog.
			errored.Add(1)
			logger.WarnCtx(gctx, "bulk-metadata-fetch: provider error; book left retryable",
				"book_id", bookID, "provider", out.ErrSource, "error", out.Err)
		default:
			notFound.Add(1)
		}

		if err := saveBulkFetch(ctx, store, &database.OperationResult{
			OperationID: opID,
			BookID:      bookID,
			ResultJSON:  metafetch.LedgerResultJSON(resultStatus, sourceName, out.Variant),
			Status:      resultStatus,
		}); err != nil {
			return err
		}
		outcomeLevel, outcomeMsg := bulkFetchOutcomeLine(ref, out, resultStatus)
		reportOutcome(bookID, outcomeLevel, outcomeMsg)

		n := atomic.AddInt64(&completed, 1)
		if n%50 == 0 || int(n) == totalBooks {
			reportProgress(int(n), totalBooks,
				fmt.Sprintf("fetched %d/%d — %s", n, totalBooks, counts()))
		}
		// The condition covers a FAILED live call too (sourceName is empty then):
		// gating on success alone meant the pause was skipped exactly when a
		// provider was throttling us, which is when backing off matters most.
		if !out.FromCache() && (sourceName != "" || out.Err != nil) && i < len(work)-1 {
			select {
			case <-gctx.Done():
				return gctx.Err()
			case <-time.After(200 * time.Millisecond):
			}
		}
		return nil
	}

	if err := runBookFetchPool(ctx, bulkFetchWorkers(), len(work), processOne); err != nil {
		return false, err
	}
	if ctx.Err() != nil {
		return false, ctx.Err()
	}

	finalCount := atomic.LoadInt64(&completed)
	_ = progress.UpdateProgress(int(finalCount), totalBooks,
		fmt.Sprintf("complete %d/%d — %s", finalCount, totalBooks, counts()))
	op.SetStatus("success")
	logger.InfoCtx(ctx, "bulk-metadata-fetch-ids complete", "finalCount", finalCount, "found", found.Load(), "notFound", notFound.Load(),
		"errors", errored.Load(), "no_match_skipped", noMatch.n, "retired_skipped", retired.n, "stopped_early", stoppedEarly.Load())
	if !stoppedEarly.Load() {
		reportMetadataSummary(progress, metadataFetchRunSummary(found.Load(), notFound.Load(), skipped.Load(), errored.Load()))
	}
	return stoppedEarly.Load(), nil
}

// runBulkWriteBack writes tags (and optionally renames) for each book in bookIDs,
// starting at startIdx. Uses a parallel worker pool — cover embedding and tag
// writes both go through TagLib so there is no ffmpeg ordering constraint.
// Checkpoints every 10 completions so a restart can resume near where it left off.
//
// BACKUPS. Every write under here keeps no .bak-* sibling (owner decision
// D69): a bulk write-back's safety net is the provenance ledger, and with
// create_backups on a backup per file would hold a full copy of every file it
// touched until the backup-cleanup sweep runs. The opt-out is applied HERE,
// not by each caller, so no caller can miss it: dedup.series-normalize called
// this directly and kept a backup for every file until 2026-10-10.
func (s *Server) runBulkWriteBack(
	ctx context.Context,
	opID string,
	bookIDs []string,
	doRename bool,
	startIdx int,
	progress operations.ProgressReporter,
	onDone func(bookID string),
) error {
	ctx = tagger.WithoutBackup(ctx)
	workers := writeBackWorkers()

	store := s.storeForWiring()
	mfs := s.metadataFetchService
	total := len(bookIDs)

	if startIdx > 0 {
		_ = progress.Log("info", fmt.Sprintf("resuming bulk write-back from index %d/%d", startIdx, total), nil)
	}

	// The channel carries bare IDs. Previously it carried a pre-loaded
	// *database.Book because the PRODUCER did GetBookByID, isProtectedPath,
	// GetBookTags and RunApplyPipelineRenameOnly synchronously before handing
	// off — a full rename (the slowest step in the whole loop) ran on the single
	// producer goroutine while every consumer sat idle. All of that per-book work
	// now happens inside the workers.
	//
	// Buffer is 32x the pool rather than 2x. The old workers*2 buffer meant the
	// producer blocked as soon as it was a couple of items ahead, so a single
	// slow book stalled the feed for everyone; with only IDs in flight the buffer
	// is nearly free (a []string of a few hundred entries).
	jobCh := make(chan string, workers*32)
	var wg sync.WaitGroup
	var written, failed, skipped atomic.Int64
	if o, ok := ctx.Value(writeBackOutcomeKey{}).(*taskkit.Outcome); ok {
		defer func() {
			o.Attempted = int(written.Load() + failed.Load() + skipped.Load())
			o.Failed = int(failed.Load())
			o.Written = int(written.Load())
		}()
	}

	// ckptMu guards ONLY SaveCheckpoint, which writes a shared state blob to the
	// store. It deliberately does NOT wrap progress.Log / progress.UpdateProgress:
	// the reporter serializes those internally on its own progressMu, so the mutex
	// that used to wrap them here was redundant and was serializing every worker
	// through the reporter for no benefit.
	//
	// Honesty note on the checkpoint value: with N workers finishing out of order,
	// the completion COUNT is no longer a valid resume INDEX — a resume from that
	// index can skip a straggler and re-do a book that already finished. Write-back
	// is idempotent (it rewrites the same tags from the same DB row), so re-doing is
	// harmless; skipping is the real cost, and it is bounded by the in-flight window
	// (at most `workers` books). Accepted deliberately: without a checkpoint at all,
	// a restart replays the entire library from zero.
	var ckptMu sync.Mutex

	// canceled is set by any worker (or the feeder) that observes cancellation so
	// the "canceled" log line is emitted exactly once rather than once per worker.
	var canceled atomic.Bool

	// lockBook is each book's lock (internal/booklock), with the version-group
	// members its rename may write (applyBookLockSet). It is taken first, on
	// the caller's ctx, before anything of the book is read and before the
	// file-I/O gate, and held to the book's last write: so the reads below
	// are the ones the writes act on, and library.bulk-write-back can declare
	// PerItem(books).
	lockBook := holdBookSet(ctx, store.GetBookByID, s.applyBookLockSet)

	// processOne reports false when cancellation stopped it before it reached
	// the book (the wait for the book's lock or for the file-I/O gate): that
	// book was not examined, so it stays owed to a resume (onDone is not
	// called) and counts as neither failed nor skipped.
	processOne := func(bookID string) (examined bool) {
		book, unlock, err := lockBook(bookID)
		if err != nil && ctx.Err() != nil {
			canceled.Store(true)
			return false
		}
		// From here the book is examined: every exit below except the file-I/O
		// gate's cancel reports it (a bare return returns examined).
		examined = true
		if err != nil || book == nil {
			failed.Add(1)
			if err != nil {
				_ = progress.Log("warn", fmt.Sprintf("book %s: not locked: %v", bookID, err), nil)
			} else {
				_ = progress.Log("warn", fmt.Sprintf("book %s: not found", bookID), nil)
			}
			return
		}
		defer unlock()
		if s.isProtectedPath(book.FilePath) {
			skipped.Add(1)
			_ = progress.Log("info", fmt.Sprintf("book %s: skipping protected path", bookID), nil)
			return
		}
		if tags, tagErr := store.GetBookTags(bookID); tagErr == nil {
			if policy.EvaluatePolicy(tags).NoWriteback {
				skipped.Add(1)
				_ = progress.Log("info", fmt.Sprintf("book %s: skipping write-back (policy:no-writeback tag)", bookID), nil)
				return
			}
		}

		releaseFileWrite, gateErr := writeBackFileGate.acquire(ctx)
		if gateErr != nil {
			canceled.Store(true)
			_ = progress.Log("info", fmt.Sprintf("book %s: write-back canceled while waiting for file I/O; left for a resume", bookID), nil)
			return false
		}
		defer releaseFileWrite()

		// A retired book (trashed, or merged away) is left alone BEFORE the
		// rename, not discovered by the tag write after it: this is an
		// unattended job, and unattended file work writes none of a retired
		// book's files. The row is read again here, after the wait for the
		// file-I/O gate: the book's lock keeps out every writer that takes it,
		// but a kind not yet converted to per-book locks can still trash or
		// merge it meanwhile. Counted skipped, not failed: nothing went wrong,
		// and a retry would be refused the same way. (metafetch's
		// fileWorkTarget refuses again under its own lock, which narrows the
		// window between this read and the write to the instant between the
		// check and the first byte; that refusal is mapped to skipped below,
		// except after the rename step ran, which is failed.)
		fresh, freshErr := store.GetBookByID(bookID)
		if freshErr == nil && fresh == nil {
			// Deleted while this waited: nothing to write.
			skipped.Add(1)
			_ = progress.Log("info", fmt.Sprintf("book %s: skipping write-back (deleted since the job started)", bookID), nil)
			return
		}
		if freshErr == nil {
			book = fresh
		}
		if book.IsRetired() {
			skipped.Add(1)
			_ = progress.Log("info", fmt.Sprintf("book %s: skipping write-back (retired: trashed or merged away)", bookID), nil)
			return
		}

		// Rename FIRST, then write. Both calls lock for themselves, in the order
		// every apply takes (metafetch's lockBook): the book's lock, its library
		// copy's, then the path lock -- from writeBackPathLocks, which metafetch
		// shares through SetPathLocker -- on the files each is about to touch,
		// resolved under the book lock so a rename cannot leave the key stale.
		// Until 2026-09-12 this loop held a path lock from that table around
		// each call. With the book lock inside them that is path-then-book, the
		// reverse of an apply's order, and it deadlocks against an apply of the
		// same book; the table is not reentrant either, so the path lock inside
		// would wait on the one held here.
		// renameRan is true once the rename step has returned without error. It
		// does NOT mean a file moved: the step also returns nil for a book with
		// no files, for one whose entries are all protected, and for one whose
		// files already sit at their targets (the usual state of an organized
		// library). Nothing below may say "moved" on the strength of it.
		renameRan := false
		if doRename {
			// Same rule as the single-book write-back: refuse before anything
			// moves when the rename is known to fail, and never write tags
			// after a rename that failed part-way. Until 2026-09-13 a failed
			// rename was logged and the book's tags were written anyway,
			// counted as "written".
			if pfErr := mfs.RenameOnlyPreflight(bookID); pfErr != nil {
				failed.Add(1)
				_ = progress.Log("warn", fmt.Sprintf("book %s: rename refused before any move, tags not written: %v", bookID, pfErr), nil)
				return
			}
			if renameErr := mfs.RunApplyPipelineRenameOnly(ctx, bookID, book, metafetch.Unattended); renameErr != nil {
				if errors.Is(renameErr, metafetch.ErrBookRetired) {
					// Retired between the read above and the rename's own
					// check, under the book's lock: nothing was moved.
					skipped.Add(1)
					_ = progress.Log("info", fmt.Sprintf("book %s: skipping write-back (retired: trashed or merged away): %v", bookID, renameErr), nil)
					return
				}
				failed.Add(1)
				_ = progress.Log("warn", fmt.Sprintf("book %s: rename failed, tags not written: %v", bookID, renameErr), nil)
				return
			}
			renameRan = true
			if fresh, freshErr := store.GetBookByID(bookID); freshErr == nil && fresh != nil {
				book = fresh
			}
		}

		// WriteBackMetadataForBook serializes on the destination path itself
		// (above). See path_locks.go for the hazards that closes
		// (version-group siblings and protected-path redirect; the third, a
		// one-second .bak- backup name, is historical).
		// ctx carries the caller's tagger.WithoutBackup opt-out down to the
		// tag and cover writes (WriteBackMetadataForBookContext).
		count, writeErr := writeBackBookFiles(mfs, ctx, bookID, metafetch.Unattended)

		if writeErr != nil {
			if errors.Is(writeErr, metafetch.ErrBookRetired) {
				if renameRan {
					// The book retired after its rename step ran and before its
					// tags were written. Files may have moved (or all been at
					// their targets already, which this step cannot tell apart),
					// so this is not "left alone": the job ran a step it owed and
					// then could not write the tags it owed. Counted failed, and
					// the line says which step ran and which did not, without
					// claiming a file moved.
					failed.Add(1)
					_ = progress.Log("warn", fmt.Sprintf("book %s: retired after its rename step, tags not written: %v", bookID, writeErr), nil)
					return
				}
				skipped.Add(1)
				_ = progress.Log("info", fmt.Sprintf("book %s: skipping write-back (retired: trashed or merged away): %v", bookID, writeErr), nil)
				return
			}
			failed.Add(1)
			_ = progress.Log("warn", fmt.Sprintf("book %s: write-back failed: %v", bookID, writeErr), nil)
			return
		}
		written.Add(1)
		if count > 0 && s.activityWriter != nil {
			activity.LogBatch(s.activityWriter, opID, "metadata-apply", "write-back",
				activity.BatchItem{Name: book.Title, Count: count})
		}
		return
	}

	for range workers {
		wg.Go(func() {
			for bookID := range jobCh {
				// Cancellation is checked per item inside the worker, not only in
				// the feeder: with a deep buffer the feeder can be finished long
				// before the workers are, so a feeder-only check would let a
				// canceled op keep writing files for the length of the backlog.
				// ScanStandDownCheckpoint also renews the scan stand-down per
				// book and fails once it is lost, so no file is written after.
				if ctx.Err() != nil || progress.IsCanceled() || opsregistry.ScanStandDownCheckpoint(ctx) != nil {
					canceled.Store(true)
					continue // drain, don't return — returning would deadlock the feeder
				}
				if !processOne(bookID) {
					continue
				}
				// onDone fires for EVERY outcome — written, failed and skipped
				// alike — so the caller's resume set is "books this run has
				// examined", not "books it wrote". A book that failed on a
				// transient fault therefore leaves the set and is not retried by
				// a resume; that is the batch-apply precedent
				// (batch_apply_op.go, CHECKPOINTING) and the alternative is a
				// permanently unwritable book being retried on every restart.
				if onDone != nil {
					onDone(bookID)
				}

				done := written.Load() + failed.Load() + skipped.Load()
				// UpdateProgress on EVERY item, unconditionally: this is what resets
				// the registry stuck-op watchdog (5-minute default ProgressTimeout).
				// The message is deliberately coarse-grained in shape but carries the
				// running tallies the operator needs.
				_ = progress.UpdateProgress(int(done), total,
					fmt.Sprintf("processing %d/%d (%d written, %d failed, %d skipped)", done, total, written.Load(), failed.Load(), skipped.Load()))
				if done%10 == 0 {
					ckptMu.Lock()
					_ = operations.SaveCheckpoint(ctx, store, opID, "bulk_write_back", "writing", int(done), total)
					ckptMu.Unlock()
				}
			}
		})
	}

	for i := startIdx; i < total; i++ {
		if ctx.Err() != nil || progress.IsCanceled() {
			canceled.Store(true)
			_ = progress.Log("info", fmt.Sprintf("canceled after feeding %d/%d books", i-startIdx, total-startIdx), nil)
			break
		}
		select {
		case jobCh <- bookIDs[i]:
		case <-ctx.Done():
		}
	}
	close(jobCh)
	wg.Wait()

	// Restate the final tally AFTER the pool has drained. Each worker computes
	// its `done` count and then calls UpdateProgress with no lock spanning the
	// two, so a worker holding an older count can report after a newer one and
	// the LAST progress row the registry (and the UI) sees can read 12/28 for a
	// run that examined all 28. The sibling pools in this file end the same way
	// (see the finalCount reports in runBookFetchPool's callers). On cancel the
	// tally is whatever the workers reached, which is the truthful number.
	finalDone := written.Load() + failed.Load() + skipped.Load()
	_ = progress.UpdateProgress(int(finalDone), total,
		fmt.Sprintf("processed %d/%d (%d written, %d failed, %d skipped)", finalDone, total, written.Load(), failed.Load(), skipped.Load()))

	if canceled.Load() {
		_ = progress.Log("info", "bulk write-back canceled before completing all books", nil)
	}

	_ = operations.ClearState(ctx, store, opID)
	summary := fmt.Sprintf("bulk write-back complete: %d written, %d failed, %d skipped out of %d", written.Load(), failed.Load(), skipped.Load(), total)
	_ = progress.Log("info", summary, nil)
	if !canceled.Load() {
		reportMetadataSummary(progress, writeBackRunSummary(written.Load(), failed.Load(), skipped.Load()))
	}
	if s.activityWriter != nil {
		activity.FlushOperation(s.activityWriter, opID)
	}
	return nil
}

// runMetadataRefreshScan reports books with incomplete metadata. Read-only,
// safe to re-run on restart with no state. This is the only copy: the
// scheduler.metadata-refresh body was merged into maintenance.metadata-refresh
// in 04-P4c.
func (s *Server) runMetadataRefreshScan(ctx context.Context, progress operations.ProgressReporter) error {
	store := s.Ops()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	_ = progress.Log("info", "Starting metadata refresh scan", nil)
	// Pre-load total is unknown; placeholder (0/1) avoids 0/0.
	_ = progress.UpdateProgress(0, 1, "Scanning books for incomplete metadata... (0/1 0.00%)")
	books, err := store.GetAllBooksCore(0, 0)
	if err != nil {
		return fmt.Errorf("failed to get books: %w", err)
	}
	_ = progress.Log("info", fmt.Sprintf("Checking %d books for incomplete metadata", len(books)), nil)
	incomplete := 0
	for i, book := range books {
		if err := opsregistry.ScanStandDownCheckpoint(ctx); err != nil {
			return err
		}
		if book.AuthorID == nil || book.Title == "" {
			incomplete++
			_ = progress.Log("debug", fmt.Sprintf("Incomplete: %q (id=%s)", book.Title, book.ID), nil)
		}
		if (i+1)%200 == 0 {
			_ = progress.UpdateProgress(i+1, len(books), fmt.Sprintf("Checked %d/%d books", i+1, len(books)))
		}
	}
	resultMsg := fmt.Sprintf("Found %d books with incomplete metadata out of %d total", incomplete, len(books))
	_ = progress.Log("info", resultMsg, nil)
	_ = progress.UpdateProgress(len(books), len(books), resultMsg)
	reportMetadataSummary(progress, metadataRefreshRunSummary(incomplete, len(books)))
	return nil
}

// Bulk continuations have distinct run IDs. Only a completion marker is
// shared across runs, in a separate namespace of the books decision family.
// A chain's first run holds the results it wrote before the markers existed
// (the side-records step made them core rows of that run).
func bulkFetchDone(ctx context.Context, store bulkMetadataFetchCommon, chain string) (map[string]bool, error) {
	rc := runrecords.Current(ctx)
	if rc == nil {
		return nil, runrecords.ErrNoRun
	}
	done := map[string]bool{}
	old, err := runrecords.New(runrecords.Client(ctx)).Results(ctx, chain)
	if err != nil {
		return nil, err
	}
	for _, v := range old {
		done[v.BookID] = true
	}
	key := "bulk-chain/" + chain
	marks, err := store.ReviewDecisions(key)
	if err != nil {
		return nil, err
	}
	for id := range marks {
		done[id] = true
	}
	rows, err := runrecords.New(runrecords.Client(ctx)).Results(ctx, string(rc.RunID()))
	if err != nil {
		return nil, err
	}
	for _, v := range rows {
		// Repair a crash between committing the row and saving its marker.
		if _, ok := marks[v.BookID]; !ok {
			if err := store.SetReviewDecision(key, v.BookID, database.ReviewDecision{Status: v.Status, At: v.CreatedAt}); err != nil {
				return nil, err
			}
		}
		done[v.BookID] = true
	}
	return done, nil
}

func saveBulkFetch(ctx context.Context, store bulkMetadataFetchCommon, v *database.OperationResult) error {
	rc := runrecords.Current(ctx)
	if rc == nil {
		return runrecords.ErrNoRun
	}
	chain := v.OperationID
	v.OperationID = string(rc.RunID())
	v.CreatedAt = time.Now()
	if err := runrecords.Put(rc, v); err != nil {
		return err
	}
	return store.SetReviewDecision("bulk-chain/"+chain, v.BookID, database.ReviewDecision{Status: v.Status, At: v.CreatedAt})
}

// Native task reporters can stage the counts until the scan hold is released.
// Legacy reporters keep their existing progress lines.
func reportMetadataSummary(progress operations.ProgressReporter, msg string) {
	if r, ok := progress.(interface{ SuccessSummary(string) }); ok {
		r.SuccessSummary(msg)
	}
}

func metadataFetchRunSummary(found, missing, skipped, failed int64) string {
	if found == 0 && missing == 0 && failed == 0 && skipped == 0 {
		return "no books need a metadata lookup"
	}
	return fmt.Sprintf("%d matches found, %d without matches, %d skipped, %d errors", found, missing, skipped, failed)
}

func metadataRefreshRunSummary(incomplete, total int) string {
	if total == 0 {
		return "no books to check"
	}
	if incomplete == 0 {
		return fmt.Sprintf("%d books checked, none missing metadata", total)
	}
	return fmt.Sprintf("%d of %d books have incomplete metadata", incomplete, total)
}

func writeBackRunSummary(written, failed, skipped int64) string {
	if written == 0 && failed == 0 && skipped == 0 {
		return "no books left to write"
	}
	return fmt.Sprintf("%d books written, %d failed, %d skipped", written, failed, skipped)
}

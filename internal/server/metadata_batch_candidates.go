// file: internal/server/metadata_batch_candidates.go
// guid: a1b2c3d4-e5f6-7a8b-9c0d-e1f2a3b4c5d6
//
// HTTP handlers for the metadata candidate batch fetch / apply pipeline.
// Pure service types and logic live in internal/metabatch.

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"net/http"
	"slices"
	"sort"
	"strings"
	"time"

	"github.com/gin-gonic/gin"
	"golang.org/x/time/rate"

	"github.com/falkcorp/audiobook-organizer/internal/applycap"
	"github.com/falkcorp/audiobook-organizer/internal/auth"
	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metabatch"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/querygrammar"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
)

// Re-export metabatch types under server-local aliases so existing
// JSON serialisation and test references continue to compile unchanged.
type CandidateBookInfo = metabatch.CandidateBookInfo
type CandidateResult = metabatch.CandidateResult

// batchFetchRequest is the JSON body for handleBatchFetchCandidates.
// One of BookIDs, Selection or Stale must be provided; OnlyUnmatched can be
// combined with any of them to exclude books that already have a "matched"
// candidate.
type batchFetchRequest = metabatch.BatchFetchRequest

// batchApplyRequest is the JSON body for handleBatchApplyCandidates.
type batchApplyRequest = metabatch.BatchApplyRequest

// batchFetchStartResponse is the body every outcome of handleBatchFetchCandidates
// answers with, the started op and each "nothing to do" path alike: one shape,
// so a count one path reports cannot be missing from another (the web client
// reads them all off the same type, BatchFetchStartResponse).
type batchFetchStartResponse struct {
	// Message says what happened, for a toast.
	Message string `json:"message"`
	// OperationID is empty when the server declined to start.
	OperationID string `json:"operation_id"`
	// TotalBooks repeats BookCount on the started path, for existing readers.
	TotalBooks int `json:"total_books"`
	// BookCount is the books the started op will fetch; 0 on every
	// "nothing to do" path.
	BookCount int `json:"book_count"`
	// Skipped is the books left to a fetch already running.
	Skipped int `json:"skipped"`
	// RetiredSkipped is the books left out because they are retired (trashed,
	// or merged into another book). Never in Skipped.
	RetiredSkipped int `json:"retired_skipped"`
}

var batchApplyCandidatesLog = logger.New("server.batch-apply-candidates")

var batchFetchCandidatesLog = logger.New("server.batch-fetch-candidates")

// handleBatchFetchCandidates creates a background operation that spawns parallel
// workers to fetch metadata candidates for the given book IDs.
func (s *Server) handleBatchFetchCandidates(c *gin.Context) {
	var req batchFetchRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body")
		return
	}

	store := s.Ops()

	if len(req.BookIDs) == 0 && req.Selection == nil && req.Stale {
		s.startStaleRefetch(c, req)
		return
	}

	// Resolve the target book IDs — from an explicit list or a SelectionSpec.
	candidateIDs := req.BookIDs
	force := req.Force
	if len(candidateIDs) == 0 && req.Selection != nil {
		// The signed-in user's own listening rows judge a per-user filter; with auth
		// off there is no one, and such a filter is refused rather than widened.
		viewerID := ""
		if u, ok := servermiddleware.CurrentUser(c); ok && u != nil {
			viewerID = u.ID
		}
		resolved, err := operations.ResolveBookIDs(*req.Selection, func(f operations.FilterSpec) ([]string, error) {
			return s.resolveFilterToBookIDs(c.Request.Context(), f, viewerID)
		})
		if busy, ok := errors.AsType[*querygrammar.BusyError](err); ok {
			// Load, not a bad request: the client may retry.
			c.Header("Retry-After", "2")
			httputil.RespondWithServiceUnavailable(c, "failed to resolve selection: "+busy.Error())
			return
		}
		if err != nil {
			httputil.RespondWithBadRequest(c, "failed to resolve selection: "+err.Error())
			return
		}
		candidateIDs = resolved
	}
	if len(candidateIDs) == 0 {
		httputil.RespondWithBadRequest(c, "book_ids, selection or stale is required")
		return
	}

	// Retired books (in the trash, or merged into another book) are not
	// searched: the fetch would spend provider quota on rows no apply accepts.
	// Reported separately from "skipped" below, which means "already being
	// fetched by another run".
	// A person's "Search again" on one book (singleBookSearch) is the owner
	// working on that book by hand and is not filtered.
	retiredSkipped := 0
	if !singleBookSearch(req, candidateIDs) {
		var dropErr error
		candidateIDs, retiredSkipped, dropErr = dropRetiredBookIDs(c.Request.Context(), s.storeForWiring(), candidateIDs)
		if dropErr != nil {
			httputil.InternalError(c, "failed to check the selected books for retirement", dropErr)
			return
		}
	}
	if len(candidateIDs) == 0 {
		httputil.RespondWithOK(c, batchFetchStartResponse{
			Message:        fmt.Sprintf("all %d selected books are retired (in the trash or merged into another book); nothing to fetch", retiredSkipped),
			RetiredSkipped: retiredSkipped,
		})
		return
	}

	// Optionally exclude books already having a "matched" candidate.
	if req.OnlyUnmatched {
		matched := metabatch.LatestMatchedBookIDs(c.Request.Context(), store, s.coreTaskClient())
		filtered := candidateIDs[:0]
		for _, id := range candidateIDs {
			if !matched[id] {
				filtered = append(filtered, id)
			}
		}
		candidateIDs = filtered
		if len(candidateIDs) == 0 {
			httputil.RespondWithOK(c, batchFetchStartResponse{
				Message:        "all selected books already have matched candidates",
				RetiredSkipped: retiredSkipped,
			})
			return
		}
	}

	// Exclude books already in an active metadata fetch to avoid duplicate API calls.
	//
	// This is a PER-BOOK guard and EnqueueOp's param dedup does not replace it:
	// that merges byte-identical requests, so asking for {C,D,E} while {A,B,C} is
	// running queues a second run that re-fetches C. This removes C instead and
	// proceeds with {D,E}.
	//
	// The book list now comes off the v2 row's own params, so the separate
	// GetOperationParams read the v1 path needed is gone.
	//
	// Read off the ACTIVE-operations index, not the capped history listing it
	// used to use: a long fetch could fall out of a 200-row history window
	// while still running, and the guard then waved every one of its books
	// through again. A failed read refuses rather than guessing "nothing is
	// running".
	//
	// force does NOT bypass this: forcing re-queries books whose cached answer
	// is still valid, but two runs fetching the same book at once would race
	// on its cache entry and pay the providers twice. A forced request for a
	// book already in flight waits for that run.
	alreadyFetching, err := s.activeCandidateFetchBookIDs(c.Request.Context())
	if err != nil {
		httputil.InternalError(c, "failed to check running metadata fetches", err)
		return
	}

	var bookIDs []string
	var skippedCount int
	for _, id := range candidateIDs {
		if alreadyFetching[id] {
			skippedCount++
		} else {
			bookIDs = append(bookIDs, id)
		}
	}

	if len(bookIDs) == 0 {
		httputil.RespondWithOK(c, batchFetchStartResponse{
			Message:        fmt.Sprintf("All %d books are already being fetched in another operation", skippedCount),
			Skipped:        skippedCount,
			RetiredSkipped: retiredSkipped,
		})
		return
	}

	totalBooks := len(bookIDs)

	params := metadataCandidateFetchOpParams{
		BookIDs:    bookIDs,
		TotalBooks: totalBooks,
		Force:      force,
		// "Search again" on ONE book is a person waiting on that book:
		// interactive for the daily quota budgets (owner decision
		// 2026-10-06). A selection, a stale refetch or several books stay
		// background.
		Interactive: singleBookSearch(req, bookIDs),
	}
	opID, enqErr := s.starter().Start(c.Request.Context(), taskstart.Request{
		Kind: "books.metadata.candidate-fetch", Params: params, Route: "metadata-batch-fetch-candidates",
	})
	if enqErr != nil {
		httputil.InternalError(c, "failed to enqueue operation", enqErr)
		return
	}

	// book_count and skipped are what the caller should report: the books this
	// op will fetch and the ones left to a fetch already running. total_books
	// repeats book_count for existing readers.
	httputil.RespondWithSuccess(c, http.StatusAccepted, batchFetchStartResponse{
		OperationID:    opID,
		TotalBooks:     totalBooks,
		BookCount:      totalBooks,
		Skipped:        skippedCount,
		RetiredSkipped: retiredSkipped,
		Message:        "metadata candidate fetch started",
	})
}

// startStaleRefetch starts the candidate fetch for every book the review
// summary counts as stale ({stale: true}) and answers at once.
//
// The stale set is NOT resolved here. Resolving it reads every metadata-cache
// row plus each book and its files, a whole-library read that took over two
// minutes on prod (2026-12-17) while bulk applies were writing: the browser
// gave up, the request context was canceled, the route answered 500 and no
// run was ever queued. The run selects the set itself (candidateFetchCore's
// Stale branch, the same SelectStale the nightly books.metadata.stale-refetch
// uses), with the same predicate as the summary count, drops retired books and
// books another fetch holds, forces the refetch so a known-empty row is
// re-asked, and checkpoints the selection before its first fetch so a resume
// never re-selects.
func (s *Server) startStaleRefetch(c *gin.Context, req batchFetchRequest) {
	if req.OnlyUnmatched {
		// The run does not apply the matched filter, and a stale row is stale
		// whether or not an older candidate matched: refuse the combination
		// rather than quietly ignore half of it.
		httputil.RespondWithBadRequest(c, "stale cannot be combined with only_unmatched")
		return
	}
	if s.metadataFetchService == nil {
		httputil.RespondWithInternalError(c, "metadata service not initialized")
		return
	}
	opID, err := s.starter().Start(c.Request.Context(), taskstart.Request{
		Kind:   "books.metadata.candidate-fetch",
		Params: metadataCandidateFetchOpParams{Stale: true, Force: true},
		Route:  "metadata-batch-fetch-candidates",
	})
	if err != nil {
		httputil.InternalError(c, "failed to enqueue stale metadata refetch", err)
		return
	}
	batchFetchCandidatesLog.Info("stale refetch started as %s; the run selects the stale books", opID)
	httputil.RespondWithSuccess(c, http.StatusAccepted, batchFetchStartResponse{
		OperationID: opID,
		Message:     "Refetching every stale book. The run picks the books itself; watch the operations list for the count and progress.",
	})
}

// Values of CandidateResult.Cached: the fetch answered the book from the
// candidate cache without asking any provider.
const (
	candidateCachedCandidates = "candidates"
	candidateCachedKnownEmpty = "known_empty"
)

// candidateSkipRetired is the per-book Error of a candidate fetch that skipped
// a retired book (in the trash, or merged into another book). Callers that map
// a "skipped" result to an outcome (identFetchResultOf) match on it, so it is
// one constant.
const candidateSkipRetired = "skipped: retired book"

// fetchCandidateForBook fetches metadata candidates for a single book, respecting
// the rate limiter. Returns a CandidateResult.
//
// Unless force is set, a book the candidate cache can already answer for its
// CURRENT inputs costs no provider call (metafetch.CachedBatchVerdict): fresh
// cached candidates are served as-is, and a book every enabled provider has
// already answered with nothing is reported as no_match straight away. Before
// this, every run of "search providers" re-asked all four providers the full
// query ladder for the same ~8,000 books they had answered with nothing on
// every previous run -- those books are never "matched", so the only-unmatched
// selection hands them back every time, and the per-provider fetch cache does
// not store empty answers.
//
// interactive is a person's "Search again" on this one book
// (metabatch.FetchOpParams.Interactive): the one case a retired book is still
// searched, because the owner is looking at that book.
func (s *Server) fetchCandidateForBook(
	ctx context.Context,
	mfs *metafetch.Service,
	store candidateFetchStore,
	limiter *rate.Limiter,
	opID, bookID string,
	force bool,
	googleCapped bool,
	folderMemo *metabatch.FolderMemo,
	interactive bool,
) CandidateResult {
	book, err := store.GetBookByID(bookID)
	if err != nil || book == nil {
		return CandidateResult{
			Book:   CandidateBookInfo{ID: bookID},
			Status: "error",
			Error:  fmt.Sprintf("book not found: %v", err),
		}
	}

	bookInfo := metabatch.BuildCandidateBookInfo(store, book)

	// A retired book (in the trash, or merged into another book) takes no
	// provider call: no apply will accept what the search finds. The id lists
	// that feed this op drop retired books before they get here
	// (dropRetiredBookIDs, handlers.cacheRowStale, unfetchedCandidateBookIDs);
	// this is the backstop for a list built earlier (a queued or resumed run)
	// and for a book retired since. A person's own single-book search is not
	// affected.
	if book.IsRetired() && !interactive {
		return CandidateResult{
			Book:   bookInfo,
			Status: "skipped",
			Error:  candidateSkipRetired,
		}
	}

	// The owner marked this book "no match": do not spend provider quota
	// searching for, or offer, a match they rejected. "skipped", not
	// "no_match": that status here means "the search found nothing".
	if metafetch.IsMarkedNoMatch(book.MetadataReviewStatus) {
		return CandidateResult{
			Book:   bookInfo,
			Status: "skipped",
			Error:  "skipped: marked no match",
		}
	}

	// A title not worth searching -- empty, a placeholder, a chapter number
	// or a chapter fragment of a shattered book ("06 Chapter 6";
	// metadata.IsUnsearchableTitle) -- is never searched as-is: the catalogs
	// answer it with whatever they rank first (two books titled "" matched
	// Audible's "Bad in Bed" while their intro said "Marvel's Planet Hulk";
	// "06 Chapter 6" matched a random entry at ~100%). The transcribed title
	// stands in when there is one, then the folder name; otherwise the book
	// is skipped. The stand-in is only a query: it is never written onto the
	// book. The resolved query is used for EVERY step below -- the cache
	// verdict, the fetch and the result -- because the cache verdict is keyed
	// on the query: checking it with the raw title would re-serve the junk
	// row an earlier "" search cached.
	//
	// This replaced a separate chapter-fragment skip here: every fragment is
	// unsearchable, and the resolver never returns one as a stand-in, so a
	// fragment with no fallback is now this skip, named by kind.
	//
	// With the transcript-first ladder on (the default,
	// metabatch.SettingTranscriptFirstSearch), the query is the PRIMARY rung
	// of metabatch.ResolveBatchSearchLadder: a trusted transcribed title ahead
	// of the book's own. The later rungs (own title, folder, file stem, and
	// the series rung added once the author is known) are asked below, into the same cache row (candidate_ladder.go).
	transcriptFirst := metabatch.TranscriptFirstSearchEnabled(s.settingReaderFor(store))
	ladder := metabatch.ResolveBatchSearchLadder(store, book, folderMemo, transcriptFirst)
	query := ladder.Primary()
	if !query.Usable {
		kind, _ := unsearchableQueryKind(query, book.Title)
		return CandidateResult{
			Book:   bookInfo,
			Status: "skipped",
			Error:  "skipped: " + kind + ", " + metabatch.SkipDetailNoUsableTitle,
		}
	}
	// searchAuthor is the author the ladder narrows by (set below, once the
	// hint is known); "" when the book has none or only a placeholder.
	searchAuthor := ""
	// chainFailed / chainCause: the sources the chain search could not ask or
	// hear from, and why (chainFailure). Set once the chain has run; every
	// result built after that carries them, so a book the other sources
	// answered is DEGRADED (FailedSources set), not silently clean.
	var chainFailed []string
	chainCause := ""
	// gaveUp names the chain sources whose last ask, in this run, used up the
	// row's asks (database.OwedMaxAsks): the book will not be asked again for
	// them until an owner retry, so the result says so.
	var gaveUp []string
	withQuery := func(r CandidateResult) CandidateResult {
		r.SearchQuery = query.Title
		r.SearchQuerySource = query.Source
		r.SearchAuthor = searchAuthor
		r.OwedGaveUp = gaveUp
		if len(chainFailed) > 0 {
			r.FailedSources = chainFailed
			if r.ErrorCause == "" {
				r.ErrorCause = chainCause
			}
		}
		return r
	}

	// The hint is the book's LIVE primary author (database.LiveBookAuthorNames:
	// AuthorID, then the join), not the Book.Author snapshot, which
	// GetBookByID does not fill: hashing that empty snapshot recorded "no
	// author" for nearly every book, and the apply gate could then not tell a
	// row fetched for the book's author from one fetched before it changed.
	// The author is recorded on the result too (bookInfo.Author), for the
	// op-result path's fetchTimeIdentity. A read failure fails the book
	// rather than hashing it as authorless.
	//
	// A placeholder author ("Unknown Author", "read by narrator") is not a
	// hint: it is never sent, and the row is hashed without it
	// (metafetch.SearchAuthorHint, which the ladder applies again to the
	// author it resolves from AuthorID).
	liveAuthors, lerr := database.LiveBookAuthorNames(store, book)
	if lerr != nil {
		return CandidateResult{Book: bookInfo, Status: "error", Error: "read book authors: " + lerr.Error()}
	}
	author := ""
	if book.Author != nil {
		author = book.Author.Name
	}
	if len(liveAuthors) > 0 {
		author = liveAuthors[0]
		if bookInfo.Author == "" {
			bookInfo.Author = author
		}
	}
	var authorHint []string
	if a := metafetch.SearchAuthorHint(author); a != "" {
		authorHint = append(authorHint, a)
	}

	// METADATA-CACHED-MATCHER: batch fetch always invalidates + writes
	// the persistent cache for each book. FetchAndCacheLimited runs the same
	// search chain and replaces the cache row in one call, so the
	// per-book Review UI hits a fresh top-10 next render.
	//
	// The shared limiter is threaded into the search core so it throttles ACTUAL
	// outbound requests (one token per live source call), not books — previously a
	// single limiter.Wait per book let each book fan out to many HTTP calls, so
	// "10/s" permitted 10 books/s = a large multiple of the intended request rate.
	authorForHash := ""
	if len(authorHint) > 0 {
		authorForHash = authorHint[0]
	}
	if transcriptFirst {
		ladder = metabatch.WithSeriesRung(store, book, authorForHash, ladder)
	}
	searchAuthor = mfs.SearchAuthorFor(book, query.Title, authorForHash)
	// PROVIDER FALLBACK (owner decisions 2026-10-06, candidate_fallback.go).
	// Open Library and Google Books are not asked alongside the rest of the
	// chain: they are asked, in that order, only when the chain left the book
	// without a usable candidate (metabatch.NoUsableCandidate) -- Google under the
	// shared daily budget. With neither enabled, plan is empty and this is
	// the single search it always was.
	nameByID := mfs.ActiveSourceNamesByID()
	chainNames := mfs.ActiveSourceNames()
	plan := candidateFallbackPlan(nameByID)
	active := activeFallbackPlan(plan)
	idByName := sourceIDsByName(nameByID)
	// carryFrom is the book's row when it was vouched for the book as it is
	// now (metafetch.Service.VouchedCachedRow, or the batch verdict's fresh
	// row): every write of this fetch, the chain's and the fallback's,
	// carries that row's candidates as a same-inputs row's are carried
	// (SearchOptions.CarryFrom). Without it a row hashed under other inputs
	// (a raw author credit, a pre-2026-09-28 no-author row, a search
	// dialog's plain fetch, a legacy row with no hash) was replaced by an
	// empty chain answer -- every scheduled tick, library-wide, for each
	// book whose candidates were all unusable, and on every forced refetch.
	var carryFrom *metafetch.MetadataCandidateCache
	// ladderOn: the ladder has stand-ins after the primary to ask.
	// A ladder needs a chain source to ask (ladderChainOnly): with none
	// active it does not run, and holds nothing back.
	ladderChain := ladderChainOnly(chainNames, plan)
	ladderOn := transcriptFirst && len(ladder.Rungs) > 1 && len(ladderChain) > 0
	// held: a book whose ladder is not fully answered is asked of no fallback
	// provider -- not Open Library, and never the shared Google Books budget
	// (owner ruling 2026-11-29). The fallback stage
	// is reached only after the ladder ran to its end or stopped on a usable
	// candidate, so this is the hard guard behind that ordering, not the
	// ordering itself: a ladder cut short (cancel, a rung that failed) leaves
	// unanswered rungs, and the fallback is then put off unasked and
	// unrecorded, like a budget deferral. One exception, primaryUnheard: the
	// primary question itself got no full answer because a source that only
	// answers identifiers is down. No row is written for it, so the ladder
	// cannot start, and holding Open Library too would leave the book without
	// a row and re-ask it every tick of a long outage. Google stays held.
	primaryUnheard := false
	fallback := func(entry *metafetch.MetadataCandidateCache, why, cached string) CandidateResult {
		held := ladderOn && !ladderRungsDone(entry, ladder.Rungs, func(asked []metabatch.SearchRung) bool {
			return ladderSatisfied(store, book, entry, asked)
		}, mfs.Now())
		return s.runCandidateFallback(ctx, mfs, candidateFallbackInput{
			store: store, limiter: limiter, book: book, bookInfo: bookInfo, query: query.Title, author: authorForHash,
			force: force, pending: fallbackOwed(entry, active), entry: entry, why: why, cached: cached, withQuery: withQuery,
			googleCapped: googleCapped || held, ladderHeld: held && !primaryUnheard, carryFrom: carryFrom,
		})
	}
	// runLadder asks the ladder's later rungs of the chain into the book's one
	// row (candidate_ladder.go) and returns the row as it then stands. A
	// non-nil result is the book's outcome when the ladder could not finish:
	// the rungs answered so far are stamped on the row, so the next run
	// resumes after them.
	runLadder := func(entry *metafetch.MetadataCandidateCache) (*metafetch.MetadataCandidateCache, *CandidateResult) {
		if !ladderOn {
			return entry, nil
		}
		next, lerr := s.runLadderRest(ctx, mfs, ladderRestInput{
			store: store, limiter: limiter, book: book, rungs: ladder.Rungs, primaryTitle: query.Title,
			tagAuthor: authorForHash, chainOnly: ladderChain, force: force, entry: entry,
			disagrees: standInDisagrees(store, book, query, folderMemo),
		})
		if lerr != nil {
			r := withQuery(CandidateResult{Book: bookInfo, Status: "error", Error: "search failed: " + lerr.Error()})
			return next, &r
		}
		// A rung still in its backoff stopped the ladder unasked. The book
		// waits for it, unless the row already holds something to review.
		now := mfs.Now()
		if ladderRungsDone(next, ladder.Rungs, func(asked []metabatch.SearchRung) bool {
			return ladderSatisfied(store, book, next, asked)
		}, now) {
			return next, nil
		}
		if rung, until, waiting := ladderWaiting(next, ladder.Rungs, now); waiting && !metabatch.NoUsableCandidate(store, store, book, next).Usable {
			r := withQuery(CandidateResult{Book: bookInfo, Status: candidateStatusDeferred,
				Error: fmt.Sprintf("deferred: search stand-in %s %q failed earlier and is asked again after %s",
					rung.Source, rung.Title, until.UTC().Format(time.RFC3339))})
			return next, &r
		}
		return next, nil
	}

	// askOnly: providers without a valid answer for these inputs. When the
	// cache holds an empty result that some providers already answered, only
	// the rest are asked (a quota-starved provider no longer drags the others
	// into every run); nil asks every provider.
	var askOnly []string
	// owedReask: the row holds candidates and the verdict named only the chain
	// sources it still owes an answer, whose backoff has run out
	// (database.MetadataCandidateCache.OwedSources). The re-ask asks those
	// alone and MERGES what they say into the row's candidates. The fallback
	// providers (and their budget) are not asked on their account: one is asked
	// only when the row is still without a usable candidate and that provider
	// itself owes the book an answer.
	owedReask := false
	if !force {
		cached, verdict, ask := mfs.CachedBatchVerdict(book, query.Title, authorForHash)
		askOnly = ask
		owedReask = verdict == metafetch.BatchVerdictNone && cached != nil && len(cached.Candidates) > 0 && len(ask) > 0
		switch verdict {
		case metafetch.BatchVerdictFreshCandidates:
			// Fresh candidates the owner cannot use (all rejected, all refused
			// by the ASIN checks, or below the apply floor) are not an answer:
			// a fallback provider that still owes one is asked. A row like this
			// was stuck before -- served from the cache forever, never selected.
			if ladderOn && !ladderRungsDone(cached, ladder.Rungs, func(asked []metabatch.SearchRung) bool {
				return ladderSatisfied(store, book, cached, asked)
			}, mfs.Now()) {
				// The row holds no usable candidate that answers a rung
				// already asked (the ladder's own stop rule, which the
				// selection reads too: a review-only find of a misfiled
				// transcript is "usable" but answers nothing), and later
				// rungs are unasked: they get their turn before any fallback
				// provider does.
				carryFrom = cached // the verdict vouched for it
				next, failed := runLadder(cached)
				if failed != nil {
					return *failed
				}
				cached = next
			}
			if len(active) > 0 {
				v := metabatch.NoUsableCandidate(store, store, book, cached)
				if !v.Usable && len(fallbackOwed(cached, active)) > 0 {
					carryFrom = cached // the verdict vouched for it
					return fallback(cached, v.Why, candidateCachedCandidates)
				}
				if v.Usable {
					// A usable candidate landed since a fallback lookup was
					// deferred (a dialog search, a chain refresh): the book
					// no longer waits on it.
					clearDeferral(mfs, bookID, cached)
				}
			}
			result := candidateResultFromEntry(store, bookInfo, bookID, query.Title, cached)
			result.Cached = candidateCachedCandidates
			return withQuery(result)
		case metafetch.BatchVerdictKnownEmpty:
			if ladderOn && !ladderRungsDone(cached, ladder.Rungs, func(asked []metabatch.SearchRung) bool {
				return ladderSatisfied(store, book, cached, asked)
			}, mfs.Now()) {
				// The primary question is known empty; the later rungs have
				// not been asked yet.
				carryFrom = cached
				next, failed := runLadder(cached)
				if failed != nil {
					return *failed
				}
				if next != nil && len(next.Candidates) > 0 {
					res := candidateResultFromEntry(store, bookInfo, bookID, query.Title, next)
					res.Cached = candidateCachedCandidates
					return withQuery(res)
				}
			}
			checked := "earlier"
			if cached.LastEmptyFetchAt != nil {
				checked = cached.LastEmptyFetchAt.UTC().Format("2006-01-02")
			}
			return withQuery(CandidateResult{
				Book:   bookInfo,
				Status: "no_match",
				Error: fmt.Sprintf("not refetched: every enabled provider returned nothing for this title/author (last checked %s); "+
					"edit the title or author, enable another provider, or force a refetch to ask again", checked),
				Cached: candidateCachedKnownEmpty,
			})
		}
	}

	ask := askOnly
	if len(ask) == 0 {
		ask = chainNames
	}
	primary := splitFallback(ask, plan)

	// The row this fetch writes over, when it still belongs to the book --
	// read here, not from the verdict: a forced refetch never asked the
	// verdict, and a None verdict also returns a row it did NOT vouch for
	// (another identity), whose candidates must be neither carried nor
	// merged into.
	//
	// A row found under another primary question is not vouched for, so when a
	// transcript becomes the primary the refused candidates of the old row go.
	// That is on purpose: the own-title rung asks for them again out of the
	// kept provider answers, unless the transcript already found the book, and
	// then they are other books' records on this one's review page.
	entry := mfs.VouchedCachedRow(book, query.Title)
	carryFrom = entry
	// recordOwed writes what the chain search learned about its sources onto
	// the book's row: a source that could not be asked or heard from is owed
	// (re-asked on a backoff, MetadataCandidateCache.OwedSources), one that
	// answered is not. A cancelled run says nothing about the providers.
	seenOwed := make(map[string]time.Time, len(chainNames))
	if entry != nil {
		for _, name := range chainNames {
			seenOwed[name] = entry.OwedSources[name].LastAttempt // zero: not owed
		}
	}
	recordOwed := func(resp *metafetch.SearchMetadataResponse) {
		if resp == nil || ctx.Err() != nil {
			return
		}
		u := metafetch.OwedUpdateOf(resp, chainNames)
		u.Reset = force // an explicit retry restarts a spent schedule
		// What the row said when this run decided to ask: a second op that asked
		// the same book in the same window charges it first, and one window is
		// one ask (metafetch.OwedUpdate.Seen).
		u.Seen = seenOwed
		exhausted, err := mfs.RecordChainOwed(bookID, metafetch.BatchSourceHash(bookID, query.Title, authorForHash),
			resp.InputFingerprint, u)
		if err != nil {
			candidateFetchLog.Warn("record owed sources: book=%s err=%v",
				logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
		}
		gaveUp = exhausted
	}
	if len(plan) == 0 || len(primary) > 0 {
		onlySources := askOnly
		if len(plan) > 0 {
			onlySources = primary
		}
		chainOpts := metafetch.SearchOptions{OnlySources: onlySources, BypassFetchCache: force, MergeWithCached: owedReask,
			// A refetch that keeps the fallback providers' candidates
			// ranks the union like the fallback's merge does.
			MergeRank: metabatch.MergeRanker(store, store, book)}
		primaryAsk := authorForHash
		if transcriptFirst {
			// The primary rung asks with the author it heard (query.Author,
			// set only for a transcript), the tag author when it heard none;
			// the row stays identified by the tag author (RowAuthor).
			chainOpts.StandInSource, chainOpts.StandInQuery = query.Source, query.Title
			chainOpts.StandInDisagrees = standInDisagrees(store, book, query, folderMemo)
			if a := strings.TrimSpace(query.Author); a != "" && a != authorForHash {
				primaryAsk = a
				chainOpts.RowQuery, chainOpts.RowAuthor = query.Title, authorForHash
			}
		}
		chainOpts.CarryFrom(carryFrom)
		fetched, resp, ferr := mfs.FetchAndCacheWithResponse(ctx, limiter, bookID, query.Title, primaryAsk, "", "", chainOpts)
		if ferr != nil {
			chainFailed, chainCause = chainFailure(resp, ferr)
			var r CandidateResult
			held := metabatch.NoUsableCandidate(store, store, book, entry) // what the row already holds
			switch {
			case owedReask && ctx.Err() == nil && entry != nil && held.Usable:
				// The re-ask of an owed source failed again. The book still
				// holds the candidates the other sources found, so it is
				// DEGRADED, not failed: it keeps them, the failure is
				// recorded on the row (the next re-ask waits longer), and
				// nothing else is asked.
				r = candidateResultFromEntry(store, bookInfo, bookID, query.Title, entry)
				r.Cached = candidateCachedCandidates
				r = withQuery(r)
			case len(active) > 0 && ctx.Err() == nil && onlyASINSourcesFailed(resp, ferr, idByName) &&
				len(fallbackOwed(entry, active)) > 0 && !held.Usable:
				// Only identifier-asked sources (Audnexus) failed: the
				// book's title was never refused, so the fallback providers
				// that still owe it an answer are asked now instead of
				// waiting behind a source that cannot answer. The chain's
				// own row is NOT written (nothing it asked answered); the
				// failed source is recorded as owed on the row the fallback
				// writes (recordOwed below), so it is asked again once its
				// backoff runs out even if the fallback found a candidate.
				// A book the fallback leaves without a candidate is an
				// error, not a clean "no match".
				primaryUnheard = true
				r = fallback(entry, held.Why, "")
				if r.Status == "no_match" {
					r.Status = "error"
					r.Error = chainIncompleteMessage(resp)
				}
			default:
				// A primary chain that failed is not a "no match": the
				// fallback is not asked, and the next run asks the chain
				// again.
				r = withQuery(CandidateResult{
					Book:   bookInfo,
					Status: "error",
					Error:  fmt.Sprintf("search failed: %v", ferr),
				})
			}
			recordOwed(resp)
			r.OwedGaveUp = gaveUp // set by the record above, after r was built
			return r
		}
		if resp != nil && len(resp.SourcesFailed) > 0 {
			chainFailed, chainCause = chainFailure(resp, nil)
		}
		// The chain wrote its row: the sources that failed are owed on it,
		// the ones that answered no longer are. This runs before the
		// fallback, whose own write carries the owed map across.
		recordOwed(resp)
		entry = fetched
		carryFrom = entry
		if next, failed := runLadder(entry); failed != nil {
			return *failed
		} else {
			entry = next
		}
		if len(active) == 0 {
			return withQuery(candidateResultFromEntry(store, bookInfo, bookID, query.Title, entry))
		}
		v := metabatch.NoUsableCandidate(store, store, book, entry)
		if v.Usable {
			clearDeferral(mfs, bookID, entry)
		}
		if v.Usable || len(fallbackOwed(entry, active)) == 0 {
			return withQuery(candidateResultFromEntry(store, bookInfo, bookID, query.Title, entry))
		}
		// A title-searching source of the chain FAILED (Audible down while
		// the ASIN-only Audnexus answered "no such ASIN"): the chain's
		// question went unanswered, so the fallback is not asked -- the next
		// run asks the chain again.
		if failed := failedTitleSource(resp, idByName); failed != "" {
			r := candidateResultFromEntry(store, bookInfo, bookID, query.Title, entry)
			if r.Status != "matched" {
				r.Status = "error"
				r.Error = "fallback not asked: the chain's " + failed
			}
			return withQuery(r)
		}
		return fallback(entry, v.Why, "")
	}
	if next, failed := runLadder(entry); failed != nil {
		return *failed
	} else {
		entry = next
	}
	if len(active) == 0 {
		return withQuery(candidateResultFromEntry(store, bookInfo, bookID, query.Title, entry))
	}
	return fallback(entry, metabatch.NoUsableCandidate(store, store, book, entry).Why, "")
}

// singleBookSearch reports the review page's "Search again" on one book: a
// request marked interactive for exactly one explicit book id (book_ids, no
// selection filter, not the stale refetch). The mark is required, not
// inferred from the count: a large selection's last chunk can hold one book.
func singleBookSearch(req metabatch.BatchFetchRequest, bookIDs []string) bool {
	return req.Interactive && len(req.BookIDs) == 1 && req.Selection == nil && !req.Stale && len(bookIDs) == 1
}

// candidateResultFromEntry turns a candidate-cache entry into the op's result
// row: the top candidate the owner has not already rejected, or no_match.
func candidateResultFromEntry(
	store candidateFetchStore,
	bookInfo CandidateBookInfo,
	bookID, title string,
	entry *metafetch.MetadataCandidateCache,
) CandidateResult {
	// Decode cached []json.RawMessage back into MetadataCandidate
	// for the OperationResult payload (back-compat with the progress UI).
	results := make([]metafetch.MetadataCandidate, 0, len(entry.Candidates))
	for _, raw := range entry.Candidates {
		var c metafetch.MetadataCandidate
		if jerr := json.Unmarshal(raw, &c); jerr == nil {
			results = append(results, c)
		}
	}
	resp := &metafetch.SearchMetadataResponse{Results: results, Query: title}

	if len(resp.Results) == 0 {
		return CandidateResult{
			Book:   bookInfo,
			Status: "no_match",
		}
	}

	// Load previously rejected candidates for this book (across all operations)
	// and filter them out so we pick the next best match.
	rejectedKeys := metabatch.LoadRejectedCandidateKeys(store, bookID)
	var filtered []metafetch.MetadataCandidate
	for _, c := range resp.Results {
		if !rejectedKeys.HasCandidate(&c) {
			filtered = append(filtered, c)
		}
	}
	if len(filtered) == 0 {
		return CandidateResult{
			Book:   bookInfo,
			Status: "no_match",
			Error:  "all candidates previously rejected",
		}
	}

	// Pick the top-scoring non-rejected candidate.
	topCandidate := filtered[0]
	return CandidateResult{
		Book:      bookInfo,
		Candidate: &topCandidate,
		Status:    "matched",
	}
}

// handleGetOperationResults returns a paginated page of candidate results for an operation.
// Query params: limit (default 100, 0=all), offset (default 0).
// Response includes total_count so the frontend can render correct pagination controls
// without loading all results.
//
// The id of a bulk-apply dry run answers its report instead
// (serveBulkApplyPreviewReport).
func (s *Server) handleGetOperationResults(c *gin.Context) {
	opID := c.Param("id")
	if opID == "" {
		httputil.RespondWithBadRequest(c, "operation id is required")
		return
	}

	preview, err := s.coreRunView(c.Request.Context(), opID, bulkApplyPreviewOpID)
	if err != nil {
		httputil.InternalError(c, "failed to get bulk apply preview", err)
		return
	}
	if preview != nil {
		s.serveBulkApplyPreviewReport(c, *preview)
		return
	}

	params := httputil.ParsePaginationParams(c)
	limit := params.Limit
	offset := params.Offset

	store := s.Ops()

	// A core-listed run may have no books operation row. Resolve it under
	// the same view rule as the picker, then read its results by run ID.
	view, err := s.coreRunView(c.Request.Context(), opID, metabatch.CandidateFetchDefID)
	if err != nil {
		httputil.InternalError(c, "failed to get candidate fetch", err)
		return
	}
	var op *database.Operation
	if view != nil {
		op = coreRunAsOperation(*view, "metadata_candidate_fetch")
	} else {
		op = metabatch.ResolveCandidateFetch(store, opID)
	}
	hidden, ok := s.namesHiddenFrom(c)
	if !ok {
		return
	}
	op = s.opTextFor(c, op, hidden)
	if op == nil {
		httputil.RespondWithNotFound(c, "operation", opID)
		return
	}

	allRaw, err := metabatch.ReviewedResults(c.Request.Context(), s.coreTaskClient(), store, opID)
	if err != nil {
		httputil.InternalError(c, "failed to get operation results", err)
		return
	}
	allRaw = slices.DeleteFunc(allRaw, func(r database.OperationResult) bool { return hidden.Has(r.BookID) })
	totalCount := len(allRaw)

	// Global counts by Status field — no JSON unmarshal needed.
	var totalMatched, totalNoMatch, totalErrors, totalDeferred, totalSkipped int
	for _, r := range allRaw {
		switch r.Status {
		case "matched":
			totalMatched++
		case "no_match":
			totalNoMatch++
		case "error":
			totalErrors++
		case candidateStatusDeferred:
			totalDeferred++
		case "skipped":
			totalSkipped++
		}
	}

	// Slice for the requested page.
	end := totalCount
	if limit > 0 && offset+limit < totalCount {
		end = offset + limit
	}
	var pageRaw []database.OperationResult
	if offset < totalCount {
		pageRaw = allRaw[offset:end]
	}

	candidateResults := make([]CandidateResult, 0, len(pageRaw))
	for _, r := range pageRaw {
		var cr CandidateResult
		if err := json.Unmarshal([]byte(r.ResultJSON), &cr); err != nil {
			slog.Warn("failed to unmarshal result for book in op", "r", r.BookID, "opID", logger.SanitizeLogValue(opID), "err", err)
			continue
		}
		candidateResults = append(candidateResults, cr)
	}

	httputil.RespondWithOK(c, struct {
		Operation    *database.Operation `json:"operation"`
		Results      []CandidateResult   `json:"results"`
		Total        int                 `json:"total"`
		TotalCount   int                 `json:"total_count"`
		Matched      int                 `json:"matched"`
		NoMatch      int                 `json:"no_match"`
		Errors       int                 `json:"errors"`
		Deferred     int                 `json:"deferred"`
		Skipped      int                 `json:"skipped"`
		TotalMatched int                 `json:"total_matched"`
		TotalNoMatch int                 `json:"total_no_match"`
		TotalErrors  int                 `json:"total_errors"`
		// TotalDeferred: books whose fallback lookup was put off (budget
		// spent, a throttle hold, a passing failure), waiting on a later run;
		// TotalSkipped: books the fetch did not search (marked no match, no
		// usable title). Neither is a no_match or an error.
		TotalDeferred int `json:"total_deferred"`
		TotalSkipped  int `json:"total_skipped"`
		Limit         int `json:"limit"`
		Offset        int `json:"offset"`
	}{
		Operation:     op,
		Results:       candidateResults,
		Total:         totalCount,
		TotalCount:    totalCount,
		Matched:       metabatch.CountByStatus(candidateResults, "matched"),
		NoMatch:       metabatch.CountByStatus(candidateResults, "no_match"),
		Errors:        metabatch.CountByStatus(candidateResults, "error"),
		Deferred:      metabatch.CountByStatus(candidateResults, candidateStatusDeferred),
		Skipped:       metabatch.CountByStatus(candidateResults, "skipped"),
		TotalMatched:  totalMatched,
		TotalNoMatch:  totalNoMatch,
		TotalErrors:   totalErrors,
		TotalDeferred: totalDeferred,
		TotalSkipped:  totalSkipped,
		Limit:         limit,
		Offset:        offset,
	})
}

// handleGetLatestMetadataFetch returns recent metadata candidate-fetch
// operations that have persisted results.
//
// The name in this comment used to be handleListMetadataFetchOperations, which
// exists nowhere in the repo — the same phantom-reader defect as the
// handleGetPendingReview one removed from this file.
//
// Returns up to the last 10 operations where:
//   - it is a metadata candidate fetch, in either keyspace
//   - status is completed OR running (the bullet here said "completed" only,
//     which the code below has contradicted deliberately since partial-review
//     was added)
//   - at least one persisted result row exists
//
// The frontend Resume Review dialog displays these so the user can
// pick which fetch to review. Without this, firing two fetches
// back-to-back without reviewing the first leaves the first's
// results invisible in the UI — the operation id is only held in
// React state, and only the latest gets tracked.
//
// 10 is a soft cap chosen as "enough to cover back-to-back fetches
// plus a review backlog without overwhelming the dialog".
func (s *Server) handleGetLatestMetadataFetch(c *gin.Context) {
	const maxOps = 10
	store := s.Ops()
	hidden, ok := s.booksHiddenFrom(c)
	if !ok {
		return
	}
	// Look past runs that have no readable results before limiting the picker.
	ops := metabatch.CandidateFetchOps(c.Request.Context(), s.coreTaskClient(), 5000)
	type fetchOpSummary struct {
		ID           string    `json:"id"`
		Type         string    `json:"type"`
		Status       string    `json:"status"`
		CreatedAt    time.Time `json:"created_at"`
		CompletedAt  time.Time `json:"completed_at"`
		ResultCount  int       `json:"result_count"`
		MatchedCount int       `json:"matched_count"`
		NoMatchCount int       `json:"no_match_count"`
		ErrorCount   int       `json:"error_count"`
		// DeferredCount / SkippedCount: see handleGetOperationResults.
		DeferredCount int `json:"deferred_count"`
		SkippedCount  int `json:"skipped_count"`
	}
	var out []fetchOpSummary
	for _, op := range ops {
		if len(out) >= maxOps {
			break
		}
		// Include both completed AND running operations so the
		// user can review partial results while a bulk fetch is
		// still in progress. Before this change, only completed
		// operations appeared in the picker — the user had to
		// wait for the full 10K-book fetch to finish before they
		// could start reviewing anything.
		if op.Status != "completed" && op.Status != "running" {
			continue
		}
		results, err := metabatch.ReviewedResults(c.Request.Context(), s.coreTaskClient(), store, op.ID)
		if err != nil {
			slog.Warn("list-metadata-fetches get results for", "op", op.ID, "err", err)
			continue
		}
		results = slices.DeleteFunc(results, func(r database.OperationResult) bool { return hidden.Has(r.BookID) })
		if len(results) == 0 {
			continue
		}
		var matched, noMatch, errCount, deferred, skipped int
		for _, r := range results {
			switch r.Status {
			case "matched":
				matched++
			case "no_match":
				noMatch++
			case "error":
				errCount++
			case candidateStatusDeferred:
				deferred++
			case "skipped":
				skipped++
			}
		}
		// Type is still reported as the v1 string. The frontend keys the Resume
		// Review dialog off it, and a run's kind did not change when its id did.
		summary := fetchOpSummary{
			ID:            op.ID,
			Type:          "metadata_candidate_fetch",
			Status:        op.Status,
			CreatedAt:     op.CreatedAt,
			ResultCount:   len(results),
			MatchedCount:  matched,
			NoMatchCount:  noMatch,
			ErrorCount:    errCount,
			DeferredCount: deferred,
			SkippedCount:  skipped,
		}
		if op.CompletedAt != nil {
			summary.CompletedAt = *op.CompletedAt
		}
		out = append(out, summary)
	}
	httputil.RespondWithOK(c, struct {
		Operations []fetchOpSummary `json:"operations"`
		Count      int              `json:"count"`
	}{Operations: out, Count: len(out)})
}

// batchApplyConcurrency bounds how many books handleBatchApplyCandidates applies
// at once. Mirrors the const of the same name in internal/server/handlers, which
// bounds the cache-backed sibling endpoint doing the same DB-bound apply work.
const batchApplyConcurrency = 4

// handleBatchApplyCandidates applies stored metadata candidates for the selected books.
func (s *Server) handleBatchApplyCandidates(c *gin.Context) {
	var req batchApplyRequest
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, "operation_id and book_ids are required")
		return
	}
	if len(req.BookIDs) == 0 {
		httputil.RespondWithBadRequest(c, "book_ids must not be empty")
		return
	}
	// Dry run unless the caller says dry_run:false: the preview works out, for
	// each selected book, the gate verdict, field changes and rename, and
	// applies nothing; the caller reads its summary from the op's message. It is read-only, so it takes neither the apply cap nor
	// the scan stand-down hold below.
	if req.DryRun == nil || *req.DryRun {
		s.enqueueBulkApplyPreview(c, bulkApplyPreviewParams{
			BookIDs: req.BookIDs, Source: previewSourceOpResults, OperationID: req.OperationID,
		})
		return
	}
	// Fail-safe cap (internal/applycap): refuse an implausibly large selection
	// before a single candidate is applied. Refusal, not truncation.
	if ex := applycap.Refuse("batch-apply-candidates", len(req.BookIDs), config.AppConfig.BulkApplyMaxItems); ex != nil {
		httputil.RespondWithApplyCapExceeded(c, ex)
		return
	}

	// Scan coordination is per BOOK (internal/scanlock), never library-wide:
	// each book is applied under its own scan lock, so only a book the library
	// scan is reading right now waits, and one it holds past the bound is
	// queued rather than refused. Until 2026-09-30 this whole request answered
	// 409 SCAN_RUNNING while any scan ran. See applyOpResultBooks.

	// The list this feeds is memoised; a status change must not keep offering a
	// candidate the user just acted on.
	defer invalidateMetadataResultsCache()

	// Whether these applies' file work MAY rename the files is decided here,
	// once, while the caller is known: library.edit_metadata does not grant
	// renaming, library.organize does. The decision rides on the context to the
	// applies running now and, recorded in each QueuedApply and file-I/O job, to
	// the ones that run after the scan or a restart.
	allowRename := s.mayOrganizeRequest(c)
	reqCtx := metafetch.WithRename(c.Request.Context(), allowRename)

	resultsByBook, claims, loadErr := s.loadOpResultApplyInputs(reqCtx, req.OperationID)
	if loadErr != nil {
		httputil.InternalError(c, "failed to load the operation's candidates", loadErr)
		return
	}

	outcomes := s.applyOpResultBooks(reqCtx, req.OperationID, req.BookIDs, resultsByBook, claims)

	applied := 0
	skipped := 0
	var errors, blocked, queued, queuedOps []string
	for i, o := range outcomes {
		switch {
		case o.applied:
			applied++
		case o.skipped:
			skipped++
		case o.queued:
			queued = append(queued, req.BookIDs[i])
			queuedOps = append(queuedOps, o.queuedOpID)
		case o.blocked:
			blocked = append(blocked, o.blockMsg)
		case o.errMsg != "":
			errors = append(errors, o.errMsg)
		}
	}

	httputil.RespondWithOK(c, struct {
		Applied int `json:"applied"`
		Skipped int `json:"skipped"`
		// Blocked lists books refused before any write, with the reason: the
		// certainty gate (the match was not certain enough to apply), or
		// file_work_would_fail (the rename after the apply is known to fail).
		// Not errors: nothing failed and nothing was written.
		Blocked      []string `json:"blocked"`
		BlockedCount int      `json:"blocked_count"`
		Errors       []string `json:"errors"`
		ErrorCount   int      `json:"error_count"`
		OperationID  string   `json:"operation_id"`
		// UnreadableBooks counts books of the operation the sibling-part
		// index could not read; the same field as the preview summary's.
		UnreadableBooks int `json:"unreadable_books"`
		// QueuedBookIDs lists books the library scan was reading for longer
		// than the wait bound. Nothing was refused: each is handed to a
		// metadata.apply-when-scanned operation (QueuedOperationIDs, same
		// order) that applies it as soon as the scan moves on.
		QueuedBookIDs      []string `json:"queued_book_ids"`
		QueuedCount        int      `json:"queued_count"`
		QueuedOperationIDs []string `json:"queued_operation_ids"`
		// RenameSkipped is true when the library renames applied files
		// (auto_rename_on_apply) and the caller may not (no library.organize):
		// the metadata and tags are written, the files keep their names.
		RenameSkipped       bool   `json:"rename_skipped,omitempty"`
		RenameSkippedReason string `json:"rename_skipped_reason,omitempty"`
	}{
		Applied:             applied,
		Skipped:             skipped,
		Blocked:             blocked,
		BlockedCount:        len(blocked),
		Errors:              errors,
		ErrorCount:          len(errors),
		OperationID:         req.OperationID,
		UnreadableBooks:     claims.Unreadable(),
		QueuedBookIDs:       queued,
		QueuedCount:         len(queued),
		QueuedOperationIDs:  queuedOps,
		RenameSkipped:       metafetch.AutoRenamePolicy() && !allowRename,
		RenameSkippedReason: renameSkippedReason(allowRename),
	})
}

// mayOrganizeRequest reports whether the request's caller holds
// library.organize, the permission the file-moving side of an apply needs and
// the metadata routes (library.edit_metadata) do not grant. It asks what the
// route middleware would.
func (s *Server) mayOrganizeRequest(c *gin.Context) bool {
	return s.permHolds()(c, auth.PermLibraryOrganize)
}

// renameSkippedReason is the reason an apply's rename was skipped for a caller
// who may not organize, "" when it was not skipped.
func renameSkippedReason(allowRename bool) string {
	if allowRename || !metafetch.AutoRenamePolicy() {
		return ""
	}
	return "permission denied: " + string(auth.PermLibraryOrganize)
}

// handleRejectCandidates stores rejected candidates so future fetches exclude them.
// The rejection is stored as a review decision, and
// as the owner's rejection key (metafetch.RejectedCandidateStoreKey), which
// every apply path refuses whatever op or pin it comes from; the book's
// cached row is then re-ordered so the rejected candidate leaves slot 0.
func (s *Server) handleRejectCandidates(c *gin.Context) {
	// The list this feeds is memoised; a status change must not keep offering a
	// candidate the user just acted on.
	defer invalidateMetadataResultsCache()

	var req struct {
		OperationID string   `json:"operation_id" binding:"required"`
		BookIDs     []string `json:"book_ids" binding:"required"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	store := s.Ops()

	// Read the original candidate for the owner rejection key.
	results, err := runrecords.New(s.coreTaskClient()).Results(c.Request.Context(), req.OperationID)
	if err != nil {
		httputil.InternalError(c, "failed to load results", err)
		return
	}

	rejectSet := make(map[string]bool, len(req.BookIDs))
	for _, id := range req.BookIDs {
		rejectSet[id] = true
	}

	rejected := 0
	var touched []string
	for _, r := range results {
		if !rejectSet[r.BookID] {
			continue
		}
		var cr CandidateResult
		if err := json.Unmarshal([]byte(r.ResultJSON), &cr); err != nil {
			continue
		}
		if err := store.SetReviewDecision(req.OperationID, r.BookID, reviewDecision(c.Request.Context(), "rejected")); err != nil {
			s.rerankAfterRejection(c, "reject", touched)
			httputil.InternalError(c, "failed to save rejection", err)
			return
		}

		// Store the owner's rejection: the batch fetch's pick skips it, the
		// apply gate refuses it (applygate.ReasonOwnerRejected), and the
		// book's cached row is re-ordered below so it leaves slot 0.
		if cr.Candidate != nil {
			if err := metafetch.RecordRejection(s.storeForWiring(), r.BookID, cr.Candidate); err != nil {
				// The rejections already written still re-rank their rows.
				s.rerankAfterRejection(c, "reject", touched)
				httputil.InternalError(c, "failed to record rejection", err)
				return
			}
			touched = append(touched, r.BookID)
		}
		rejected++
	}
	// Slot 0 of the cached row is what the review lane shows and every bulk
	// apply reads; move the rejected candidate out of it (owner_rejected_rerank.go).
	s.rerankAfterRejection(c, "reject", touched)

	httputil.RespondWithOK(c, struct {
		Rejected int `json:"rejected"`
	}{Rejected: rejected})
}

// handleUnrejectCandidates reverses a rejection — restores the candidate to "matched" status
// and removes the fast-lookup rejection key so it can be fetched again.
func (s *Server) handleUnrejectCandidates(c *gin.Context) {
	// The list this feeds is memoised; a status change must not keep offering a
	// candidate the user just acted on.
	defer invalidateMetadataResultsCache()

	var req struct {
		OperationID string   `json:"operation_id"`
		BookIDs     []string `json:"book_ids"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	store := s.Ops()

	original, err := runrecords.New(s.coreTaskClient()).Results(c.Request.Context(), req.OperationID)
	if err != nil {
		httputil.InternalError(c, "failed to load results", err)
		return
	}
	decisions, err := store.ReviewDecisions(req.OperationID)
	if err != nil {
		httputil.InternalError(c, "failed to load review decisions", err)
		return
	}
	results, err := metabatch.WithReviewDecisions(original, decisions)
	if err != nil {
		httputil.InternalError(c, "failed to load results", err)
		return
	}

	unrejectSet := make(map[string]bool, len(req.BookIDs))
	for _, id := range req.BookIDs {
		unrejectSet[id] = true
	}

	unrejected := 0
	var touched []string
	for i, r := range results {
		if !unrejectSet[r.BookID] {
			continue
		}
		var cr CandidateResult
		if err := json.Unmarshal([]byte(r.ResultJSON), &cr); err != nil {
			continue
		}
		if cr.Status != "rejected" {
			continue
		}
		// A legacy rejection lives in the fetch row itself. Removing the
		// decision would expose it again, so explicitly restore matched.
		if original[i].Status == "matched" {
			err = store.DeleteReviewDecision(req.OperationID, r.BookID)
		} else {
			err = store.SetReviewDecision(req.OperationID, r.BookID, reviewDecision(c.Request.Context(), "matched"))
		}
		if err != nil {
			s.rerankAfterRejection(c, "unreject", touched)
			httputil.InternalError(c, "failed to clear review rejection", err)
			return
		}

		// Remove the rejection: every stored key that matches it, whatever
		// case it was written in (metafetch.RemoveRejection), or the
		// candidate would stay rejected.
		if cr.Candidate != nil {
			if _, err := metafetch.RemoveRejection(s.storeForWiring(), r.BookID, cr.Candidate); err != nil {
				s.rerankAfterRejection(c, "unreject", touched)
				httputil.InternalError(c, "failed to remove rejection", err)
				return
			}
			touched = append(touched, r.BookID)
		}
		unrejected++
	}
	// The un-rejected candidate ranks by its score again in the cached row.
	s.rerankAfterRejection(c, "unreject", touched)

	httputil.RespondWithOK(c, struct {
		Unrejected int `json:"unrejected"`
	}{Unrejected: unrejected})
}

// handleUnrejectCandidate handles POST /metadata/unreject-candidate: the
// owner's way back from a rejection, by book and candidate alone. The batch
// un-reject (handleUnrejectCandidates) needs the operation the rejection
// was made in; the metadata search windows show a rejected candidate with
// no such id at hand, and a rejection with no way back locks the owner out
// of that record everywhere (applies refuse it, owner_rejected).
//
// It removes the candidate's own rejection (metafetch.RemoveRejection):
// every stored key of its source+title gives the record up, and a rejection
// of the same ASIN under another source (the Audible rejection behind an
// Audnexus row) goes with it. Another record the owner rejected -- of the
// same title by its own ASIN or ISBN, or under another source sharing only
// an ISBN with this one -- stays rejected. still_rejected says the
// candidate is refused anyway, by one of those other rejections (it carries
// an ISBN another rejection names, or its source+title has another legacy
// title-wide key); the owner undoes that one too to apply it. The book's
// cached row is re-ranked. A batch operation's result row that recorded the
// rejection keeps its "rejected" status: it is that operation's history,
// and its own un-reject still works. unrejected is false when no rejection
// of the candidate was found (nothing to do).
func (s *Server) handleUnrejectCandidate(c *gin.Context) {
	defer invalidateMetadataResultsCache()

	var req struct {
		BookID    string                       `json:"book_id"`
		Candidate *metafetch.MetadataCandidate `json:"candidate"`
	}
	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}
	if req.BookID == "" || req.Candidate == nil || req.Candidate.Source == "" || req.Candidate.Title == "" {
		httputil.RespondWithBadRequest(c, "book_id and a candidate with source and title are required")
		return
	}
	store := s.storeForWiring()
	book, err := store.GetBookByID(req.BookID)
	if err != nil {
		httputil.InternalError(c, "failed to read book", err)
		return
	}
	if book == nil {
		httputil.RespondWithError(c, http.StatusNotFound, "audiobook not found", "NOT_FOUND")
		return
	}
	// Everything below acts on book.ID, the id of the row the store returned,
	// never on the request's own book_id string: the id that keys the
	// rejection reads and writes, the book write lock and the re-rank is then
	// one the store vouched for, not text the client typed.
	changed, err := metafetch.RemoveRejection(store, book.ID, req.Candidate)
	if changed {
		// Re-rank whatever was removed, even when a later key failed.
		s.rerankAfterRejection(c, "unreject", []string{book.ID})
	}
	if err != nil {
		httputil.InternalError(c, "failed to remove rejection", err)
		return
	}
	// Re-read after the write: another rejection can still refuse the
	// candidate (see above). Read outside the write lock; a rejection made
	// in between is the owner's newer decision either way.
	after, err := metafetch.LoadRejectedCandidates(store, book.ID)
	if err != nil {
		httputil.InternalError(c, "rejection removed; failed to re-read the remaining rejections", err)
		return
	}
	httputil.RespondWithOK(c, struct {
		Unrejected    bool `json:"unrejected"`
		StillRejected bool `json:"still_rejected"`
	}{Unrejected: changed, StillRejected: after.HasCandidate(req.Candidate)})
}

// latestMetadataResultsByBook returns the LATEST OperationResult per book_id
// across the metadata_candidate_fetch runs (metabatch.LatestFetchResults:
// core's rows-by-subject index when complete, else a scan of the recent
// runs), plus a status histogram across the deduplicated set. The same
// helper backs both the unified GET /library/metadata-results endpoint and
// the legacy POST /metadata/pending-review endpoint, so the filter logic
// stays in one place.
//
// Returns (results-by-bookID, status-counts, error).
func latestMetadataResultsByBook(store metadataResultsReader, client metabatch.RunLister) (map[string]database.OperationResult, map[string]int, error) {
	// The cache is shared by the boot warmer, maintenance, and library
	// readers. Build as the books module even when a request starts a refresh.
	out := metabatch.LatestFetchResults(context.Background(), store, client)
	counts := map[string]int{}
	for _, r := range out {
		counts[r.Status]++
	}
	return out, counts, nil
}

// handleListMetadataResults implements GET /api/v1/library/metadata-results.
// Returns every book's latest metadata-fetch result joined with book
// metadata, plus a by_status histogram for filter-toggle counts.
//
// Query params:
//
//	status= (repeatable) — filter to specific status values
//	                       (matched / no_match / applied / rejected / error /
//	                       deferred / skipped / unfetched).
//	                       If omitted, all books with any result are returned.
//	limit / offset       — pagination (defaults: limit=100, offset=0; limit=0 → all).
//	include_unfetched=true — include books that have NEVER been fetched
//	                         (status=unfetched). Off by default to keep the
//	                         payload focused on the review-relevant set.
func (s *Server) handleListMetadataResults(c *gin.Context) {
	store := s.Ops()

	// Parse filters.
	statusFilter := map[string]bool{}
	for _, v := range c.QueryArray("status") {
		if v != "" {
			statusFilter[v] = true
		}
	}
	includeUnfetched := c.Query("include_unfetched") == "true"
	pp := httputil.ParsePaginationParams(c)

	latest, counts, err := latestMetadataResultsByBookCached(store, s.coreTaskClient())
	if err != nil {
		httputil.InternalError(c, "failed to load metadata results", err)
		return
	}
	hidden, ok := s.booksHiddenFrom(c)
	if !ok {
		return
	}
	// The cache's maps are shared between requests.
	counts = maps.Clone(counts)
	for id := range hidden {
		if r, ok := latest[id]; ok {
			counts[r.Status]--
		}
	}

	// Optionally add an `unfetched` synthetic bucket. We populate the count
	// without loading every book record (that's expensive); the actual rows
	// only get streamed when the caller asks for include_unfetched=true.
	var unfetchedBookIDs []string
	if includeUnfetched || statusFilter["unfetched"] {
		// Use ListBookIDs (key-only projection) instead of GetAllBooks —
		// we only need the ID set to diff against `latest`. Avoids
		// materializing ~50K Book structs (~50x memory reduction). H4.
		allIDs, err := store.ListBookIDs()
		if err == nil {
			for _, id := range allIDs {
				if _, ok := latest[id]; !ok && !hidden.Has(id) {
					unfetchedBookIDs = append(unfetchedBookIDs, id)
				}
			}
			counts["unfetched"] = len(unfetchedBookIDs)
		}
	}

	// Build response item list, applying status filter.
	type item struct {
		BookID      string `json:"book_id"`
		Status      string `json:"status"`
		ResultJSON  string `json:"result_json,omitempty"`
		OperationID string `json:"operation_id,omitempty"`
		FetchedAt   string `json:"fetched_at,omitempty"`
	}
	keep := func(status string) bool {
		if len(statusFilter) == 0 {
			return status != "unfetched" || includeUnfetched
		}
		return statusFilter[status]
	}

	all := make([]item, 0, len(latest))
	for bookID, r := range latest {
		if !keep(r.Status) || hidden.Has(bookID) {
			continue
		}
		all = append(all, item{
			BookID:      bookID,
			Status:      r.Status,
			ResultJSON:  r.ResultJSON,
			OperationID: r.OperationID,
			FetchedAt:   r.CreatedAt.UTC().Format(time.RFC3339),
		})
	}
	if includeUnfetched || statusFilter["unfetched"] {
		for _, id := range unfetchedBookIDs {
			all = append(all, item{BookID: id, Status: "unfetched"})
		}
	}

	// latest is a map, so without a sort every request walked it in a new
	// random order and offset paging returned an arbitrary slice each time:
	// pages repeated some books and never reached others. Book ID is the
	// key, not fetch time: the cached set is refreshed in the background
	// while a client pages, and a newest-first order would shift every later
	// offset each time a fetch landed. A new result for a book already
	// listed keeps its place.
	sort.Slice(all, func(i, j int) bool { return all[i].BookID < all[j].BookID })

	total := len(all)

	// Apply pagination.
	start := min(pp.Offset, total)
	end := total
	if pp.Limit > 0 {
		end = min(start+pp.Limit, total)
	}
	page := all[start:end]

	httputil.RespondWithOK(c, gin.H{
		"items":     page,
		"total":     total,
		"by_status": counts,
		"limit":     pp.Limit,
		"offset":    pp.Offset,
	})
}

// rerankAfterRejection re-ranks the cached rows of the books a reject or
// un-reject request changed. It is not cancelled with the request: a client
// that disconnects must not leave a rejected candidate in slot 0 (the
// one-time pass has already run by then).
func (s *Server) rerankAfterRejection(c *gin.Context, what string, bookIDs []string) {
	if len(bookIDs) == 0 {
		return
	}
	counts := rerankCachedRows(context.WithoutCancel(c.Request.Context()), s.storeForWiring(), s.metadataFetchService, bookIDs)
	ownerRejectedLog.Info("%s: re-ranked cached rows: %s", what, counts)
}

func reviewDecision(ctx context.Context, status string) database.ReviewDecision {
	d := database.ReviewDecision{Status: status, At: time.Now().UTC()}
	if u, ok := auth.UserFromContext(ctx); ok {
		d.Actor = u.ID
	}
	return d
}

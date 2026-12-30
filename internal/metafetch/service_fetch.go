// file: internal/metafetch/service_fetch.go
// guid: b24c7a25-2efa-4b85-adb0-2d591218eff2

package metafetch

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
)

// autoFetchLog carries the auto-fetch chain's new log lines; the file's
// older direct slog calls are ratcheted by logger.TestGuard_NoDirectSlogCalls.
var autoFetchLog = logger.New("metafetch.auto-fetch")

// ErrReviewOnlyCandidatesNotApplied is returned by FetchMetadataForBook and
// FetchMetadataForBookByTitle when the only sources that found a match are
// review-only (IsReviewOnlyCandidateSource: Open Library, Google Books).
// Owner decision 2026-10-06, "fetch but don't apply": both functions apply
// with nobody picking the candidate (organize, the iTunes import enrichment,
// the production-company resolvers), so such a source is still searched --
// FetchMetadataForBook caches its answer in the per-provider fetch cache,
// which the batch candidate fetch replays into the review list -- but its
// candidate is never applied. Nothing was written to the book.
var ErrReviewOnlyCandidatesNotApplied = errors.New("metadata: only review-only sources (Open Library, Google Books, the local catalog) matched; not applied, left for review")

// ReviewOnlyNotAppliedError is the ErrReviewOnlyCandidatesNotApplied a fetch
// returns, naming the review-only sources that matched (errors.As).
type ReviewOnlyNotAppliedError struct {
	Title   string
	Sources []string
}

func (e *ReviewOnlyNotAppliedError) Error() string {
	return fmt.Sprintf("%s: '%s' matched only on %s", ErrReviewOnlyCandidatesNotApplied, e.Title, strings.Join(e.Sources, ", "))
}

// Is makes errors.Is(err, ErrReviewOnlyCandidatesNotApplied) hold.
func (e *ReviewOnlyNotAppliedError) Is(target error) bool {
	return target == ErrReviewOnlyCandidatesNotApplied
}

// ErrOwnerRejectedNotApplied is returned by FetchMetadataForBook and
// FetchMetadataForBookByTitle when every record that would otherwise have
// been applied is one the owner rejected for the book
// (RejectedSet.HasMetadata). Nothing was written to the book.
var ErrOwnerRejectedNotApplied = errors.New("metadata: owner_rejected: every match is one the owner rejected for this book; not applied")

// ErrOwnerRejectionCheckFailed is returned by FetchMetadataForBook and
// FetchMetadataForBookByTitle when the book's rejections cannot be read.
// The fetch fails closed, before any source is searched: it cannot tell
// whether the owner rejected what it would apply.
var ErrOwnerRejectionCheckFailed = errors.New("metadata: owner_rejection_check_failed: the owner's rejections could not be read; not applied")

// OwnerRejectedNotAppliedError is the ErrOwnerRejectedNotApplied a fetch
// returns, naming the sources whose records the owner rejected (errors.As).
type OwnerRejectedNotAppliedError struct {
	Title   string
	Sources []string
}

func (e *OwnerRejectedNotAppliedError) Error() string {
	return fmt.Sprintf("%s: '%s' matched only records rejected on %s", ErrOwnerRejectedNotApplied, e.Title, strings.Join(e.Sources, ", "))
}

// Is makes errors.Is(err, ErrOwnerRejectedNotApplied) hold.
func (e *OwnerRejectedNotAppliedError) Is(target error) bool {
	return target == ErrOwnerRejectedNotApplied
}

// loadFetchRejections reads bookID's rejections for an auto-fetch. A failed
// read is ErrOwnerRejectionCheckFailed: the fetch fails closed.
func (mfs *Service) loadFetchRejections(bookID string) (RejectedSet, error) {
	rejected, err := LoadRejectedCandidates(mfs.db, bookID)
	if err != nil {
		return RejectedSet{}, fmt.Errorf("%w: %v", ErrOwnerRejectionCheckFailed, err)
	}
	return rejected, nil
}

// refuseOwnerRejected re-reads bookID's rejections and refuses source's
// record (its title and identifiers as the provider gave them, before any
// field strip zeroes them) when the owner rejected it:
// OwnerRejectedNotAppliedError, or ErrOwnerRejectionCheckFailed when the
// list cannot be read. It is the check an apply runs just before it writes,
// and again under the book's write stripe as its commit guard, so a
// rejection made while the providers were searched (seconds to minutes) is
// honoured. RecordRejection writes under the same stripe, which orders the
// two. It does one prefix scan of the owner's manual rejections, cheap
// enough under the stripe.
func (mfs *Service) refuseOwnerRejected(bookID, source, title string, ids []string) error {
	rejected, err := mfs.loadFetchRejections(bookID)
	if err != nil {
		return err
	}
	if rejected.Matches(source, title, ids) {
		return &OwnerRejectedNotAppliedError{Title: title, Sources: []string{source}}
	}
	return nil
}

// dropOwnerRejected removes from results the records of source the owner
// rejected for the book, keeping the order of the rest.
func dropOwnerRejected(results []metadata.BookMetadata, rejected RejectedSet, source string) []metadata.BookMetadata {
	kept := make([]metadata.BookMetadata, 0, len(results))
	for i := range results {
		if rejected.HasMetadata(source, &results[i]) {
			continue
		}
		kept = append(kept, results[i])
	}
	return kept
}

// pickNotRejected is the auto-fetch's pick for one source with the owner's
// rejections applied. pick scores results and returns the best record (or
// none); when that record is one the owner rejected, the pick is made again
// without the source's rejected records, so it falls through to the next
// acceptable record. ownerRejected is true when the source's best match was
// rejected and no other record is acceptable: the caller moves on to the
// next source and reports the rejection if nothing is applied. A
// review-only source is never applied, so its pick is left as it is.
func pickNotRejected(results []metadata.BookMetadata, rejected RejectedSet, source string,
	pick func([]metadata.BookMetadata) []metadata.BookMetadata) (scored []metadata.BookMetadata, ownerRejected bool) {
	scored = pick(results)
	if len(scored) == 0 || rejected.Empty() || IsReviewOnlyCandidateSource(source) ||
		!rejected.HasMetadata(source, &scored[0]) {
		return scored, false
	}
	scored = pick(dropOwnerRejected(results, rejected, source))
	return scored, len(scored) == 0
}

// fetchNotApplied is the error for an auto-fetch that applied nothing:
// owner-rejected matches first (an applicable source matched, and the
// owner's no is why it was not applied), then review-only ones; nil when
// neither happened.
func fetchNotApplied(title string, ownerRejected, reviewOnly []string) error {
	if len(ownerRejected) > 0 {
		return &OwnerRejectedNotAppliedError{Title: title, Sources: ownerRejected}
	}
	if len(reviewOnly) > 0 {
		return reviewOnlyNotApplied(title, reviewOnly)
	}
	return nil
}

// reviewOnlyNotApplied is the error for a fetch whose only matches came from
// the review-only sources in found.
func reviewOnlyNotApplied(title string, found []string) error {
	return &ReviewOnlyNotAppliedError{Title: title, Sources: found}
}

// FetchMetadataForBook fetches and applies metadata for a single audiobook,
// trying each configured source in priority order until one succeeds. A
// review-only source (Open Library, Google Books) is searched and cached but
// never applied: the chain moves on to the next source, and when nothing
// else matches it returns ErrReviewOnlyCandidatesNotApplied.
//
// ctx is threaded end-to-end into every source Search* call and the Audnexus
// ASIN lookup, so a batch/import cancel (or timeout) aborts an in-flight
// external fetch promptly instead of waiting out the ~90s Audnexus region-loop
// bound. Callers with no natural context may pass context.Background().
//
// intent says who asked (FetchIntent): an Unattended caller gets
// ErrBookRetired for a retired book before any source is searched, and again
// under the write lock if the book was retired while the search ran.
func (mfs *Service) FetchMetadataForBook(ctx context.Context, id string, intent FetchIntent) (*FetchMetadataResponse, error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}

	book, err := mfs.db.GetBookByID(id)
	if err != nil || book == nil {
		return nil, fmt.Errorf("audiobook not found")
	}
	if err := checkFetchIntent(intent, book); err != nil {
		return nil, err
	}

	if IsMarkedNoMatch(book.MetadataReviewStatus) {
		return nil, fmt.Errorf("book %q is marked as no-match; use search-metadata to re-evaluate: %w", book.Title, ErrMarkedNoMatch)
	}

	var sources []metadata.MetadataSource
	if len(mfs.overrideSources) > 0 {
		sources = mfs.overrideSources
	} else {
		sources = mfs.BuildSourceChain()
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("no metadata sources enabled")
	}
	if intent == Unattended {
		if sources, err = BackgroundChain(ctx, sources); err != nil {
			return nil, err
		}
	}

	searchTitle := stripChapterFromTitle(book.Title)

	// Resolve current author and narrator for search refinement and scoring
	currentAuthor := ""
	if book.Author != nil {
		currentAuthor = book.Author.Name
	} else if book.AuthorID != nil {
		if author, aErr := mfs.db.GetAuthorByID(*book.AuthorID); aErr == nil && author != nil {
			currentAuthor = author.Name
		}
	}
	// A placeholder ("Unknown Author", "read by narrator") is never sent as a
	// search author or narrator (SearchAuthorHint): it narrows the query to
	// nothing, or to books by an author literally named that.
	currentAuthor = SearchAuthorHint(currentAuthor)
	currentNarrator := ""
	if book.Narrator != nil {
		currentNarrator = SearchAuthorHint(*book.Narrator)
	}

	// Transcription fallback: when the curated title/author/narrator is missing
	// or garbage, fall back to what Whisper heard in the book's own intro
	// ("TITLE by AUTHOR. Read by NARRATOR."). These are stored separately so a
	// noisy transcript never overwrites curated metadata, but for discovery they
	// are the best available query terms for an otherwise-unsearchable book.
	th := hintsFromBook(book)
	if IsGarbageValue(searchTitle) || strings.TrimSpace(searchTitle) == "" {
		if th.title != "" {
			searchTitle = th.title
		}
	}
	if currentAuthor == "" {
		currentAuthor = SearchAuthorHint(th.author)
	}
	if currentNarrator == "" {
		currentNarrator = SearchAuthorHint(th.narrator)
	}

	// The owner's rejections, read once and before any source is searched:
	// a rejected record is never the one applied, and a list that cannot be
	// read fails the book closed without spending provider quota.
	rejected, rejErr := mfs.loadFetchRejections(id)
	if rejErr != nil {
		return nil, rejErr
	}

	// Score all results and pick the best; reject if below quality threshold.
	// Pass the transcribed title too (when present) so its significant
	// words contribute to F1 base scoring alongside the curated title.
	scoreTitles := []string{searchTitle, book.Title}
	if th.title != "" {
		scoreTitles = append(scoreTitles, th.title)
	}
	bestMatch := func(rs []metadata.BookMetadata) []metadata.BookMetadata {
		return mfs.bestTitleMatchForBook(book, rs, currentAuthor, currentNarrator, scoreTitles...)
	}

	var lastErr error
	var reviewOnlyFound, ownerRejectedFound []string
	for _, src := range sources {
		// Stop promptly if the caller cancelled — don't start another source.
		if err := ctx.Err(); err != nil {
			return nil, err
		}

		var results []metadata.BookMetadata
		var searchErr error

		// Check the persistent fetch cache before hitting the external API.
		// The cache is shared with the search-dialog path — a bulk library
		// fetch or a prior search dialog populates it, so a subsequent single-
		// book fetch can return immediately without another network round-trip.
		// The row is only replayed when it was fetched for the book's CURRENT
		// identity (A3#14): a result cached under a garbage title must not
		// survive the user correcting the title or author.
		maxAge := fetchCacheMaxAge()
		searchIdentity := mfs.fetchCacheIdentity(book)
		if cached, _, cerr := database.CachedMetadataForProvider(mfs.db, id, metadata.ProviderIDOf(src), src.Name(), searchIdentity, maxAge); cerr == nil && cached != nil {
			var cachedResults []metadata.BookMetadata
			if jerr := json.Unmarshal(cached.Results, &cachedResults); jerr == nil && len(cachedResults) > 0 &&
				// A row old enough to ask again is replayed only when it holds the book.
				(!answerPastUnmatchedAge(cached.CachedAt) || len(bestMatch(cachedResults)) > 0) {
				// Self-correct stale entries: the fetch cache stores parsed
				// []BookMetadata, and entries cached BEFORE the year-kind flag
				// (PublishYearIsAudiobookRelease, #1940) shipped deserialize with
				// it defaulting to false — so an Audible/Audnexus RELEASE year
				// would wrongly route to PrintYear on replay for one TTL window.
				// The cache key includes src.Name(), so we re-derive the flag from
				// the source here (cheap, self-healing, no re-fetch). This is the
				// load-bearing site — results below feed ApplyMetadataToBook, which
				// reads meta.PublishYearIsAudiobookRelease directly.
				isRelease := metadata.SourceProducesAudiobookReleaseYear(src.Name())
				for i := range cachedResults {
					cachedResults[i].PublishYearIsAudiobookRelease = isRelease
				}
				results = cachedResults
				slog.Debug("metadata-fetch cache HIT for ( ) — results, age", "id", logger.SanitizeLogValue(id), "name", src.Name(), "count", len(cachedResults), "value", time.Since(cached.CachedAt).Round(time.Second))
			}
		}
		if len(results) > 0 {
			metrics.IncMetadataFetch(metadata.ProviderKey(src), metrics.FetchSourceCacheHit)
		} else {
			metrics.IncMetadataFetch(metadata.ProviderKey(src), metrics.FetchSourceCacheMiss)
		}

		if len(results) == 0 {
			// Try the ContextualSearch path first if the source implements
			// it. This hands richer context (ASIN, ISBN, narrator) to
			// sources that can use it — Audnexus uses the ASIN for a direct
			// lookup that works when title search can't, Hardcover uses
			// the ISBN for a more precise match than the fuzzy GraphQL
			// search. Sources that don't implement the interface just
			// fall through to the title/author path below.
			if ctxSearch, ok := src.(metadata.ContextualSearch); ok {
				sctx := mfs.buildSearchContext(book, searchTitle, currentAuthor, currentNarrator)
				results, searchErr = mfs.cachedSearchByContext(ctx, id, src, ctxSearch, sctx)
				if searchErr != nil {
					slog.Warn("context search failed for", "name", src.Name(), "value", book.Title, "error", searchErr)
					// Context search failure is non-fatal — fall through
					// to the regular title/author path in case that works.
				}
			}

			// Try title+author search first for better match quality
			if len(results) == 0 && currentAuthor != "" {
				results, searchErr = src.SearchByTitleAndAuthor(ctx, searchTitle, currentAuthor)
				if searchErr != nil {
					slog.Warn("title+author search failed for by", "name", src.Name(), "searchTitle", searchTitle, "currentAuthor", currentAuthor, "error", searchErr)
				}
			}

			// Fall back to title-only search
			if len(results) == 0 {
				results, searchErr = src.SearchByTitle(ctx, searchTitle)
				if searchErr != nil {
					slog.Warn("failed for", "name", src.Name(), "value", searchTitle, "error", searchErr)
					lastErr = searchErr
				}
			}

			// Try original title if cleaned title returned nothing
			if len(results) == 0 && searchTitle != book.Title {
				results, searchErr = src.SearchByTitle(ctx, book.Title)
				if searchErr != nil {
					lastErr = searchErr
					continue
				}
			}

			// Try with subtitle stripped (e.g. "Title: Subtitle" → "Title")
			if len(results) == 0 {
				strippedTitle := stripSubtitle(searchTitle)
				if strippedTitle != searchTitle && strippedTitle != book.Title {
					results, searchErr = src.SearchByTitle(ctx, strippedTitle)
					if searchErr != nil {
						lastErr = searchErr
						continue
					}
				}
			}

			// Last resort: the audio-derived (transcribed) title, when it differs
			// from everything tried above. For books with bad/empty curated titles
			// the intro narration ("TITLE by AUTHOR") is often the only term that
			// finds the right edition. Pair it with the transcribed author when we
			// have one for a tighter match.
			if len(results) == 0 && th.title != "" && th.title != searchTitle && th.title != book.Title {
				if th.author != "" {
					results, searchErr = src.SearchByTitleAndAuthor(ctx, th.title, th.author)
				}
				if len(results) == 0 {
					results, searchErr = src.SearchByTitle(ctx, th.title)
				}
				if searchErr != nil {
					lastErr = searchErr
				}
			}

			// Write non-empty results to cache so future fetch/search calls
			// for this book+source can skip the external API entirely.
			if len(results) > 0 {
				if blob, merr := json.Marshal(results); merr == nil {
					if perr := database.PutCachedMetadataFetch(mfs.db, id, metadata.ProviderKey(src), searchIdentity, blob, 0); perr != nil {
						slog.Warn("metadata-fetch cache put failed for ( )", "id", logger.SanitizeLogValue(id), "name", src.Name(), "error", perr)
					}
				}
			}
		}

		if len(results) == 0 {
			slog.Debug("returned 0 results for", "name", src.Name(), "value", searchTitle)
		}
		if len(results) > 0 {
			// The owner's rejections: a rejected best record falls through to
			// the source's next acceptable record, then to the next source.
			scored, ownerRejected := pickNotRejected(results, rejected, src.Name(), bestMatch)
			if ownerRejected {
				autoFetchLog.Debug("auto-fetch: every acceptable %s match for %q is one the owner rejected; not applied",
					src.Name(), logger.SanitizeLogValue(searchTitle))
				ownerRejectedFound = append(ownerRejectedFound, src.Name())
				continue
			}
			if len(scored) == 0 {
				slog.Debug("all results rejected by quality scorer for", "name", src.Name(), "count", len(results), "value", searchTitle)
				continue // try next source
			}
			// Apply series position filter if the book's position is already known.
			if book.SeriesSequence != nil {
				scored = ApplySeriesPositionFilter(scored, *book.SeriesSequence)
				if len(scored) == 0 {
					slog.Debug("best result rejected by series position filter for", "name", src.Name(), "value", searchTitle)
					continue
				}
			}
			meta := scored[0]
			// The record as the provider gave it, for the owner-rejection
			// re-check before the write (the title may be replaced and the
			// identifiers stripped below).
			pickedTitle, pickedIDs := meta.Title, CandidateIdentifiers(meta.ASIN, meta.ISBN, meta.ISBN10, meta.ISBN13)
			NormalizeMetaSeries(&meta)

			// When the book has an audio-derived (transcribed) title, require the
			// chosen candidate's title to agree before auto-applying. Otherwise a
			// high-scoring same-author / wrong-title candidate would overwrite good
			// data ("matches the author but not the actual book"). Defer to the next
			// source (and ultimately manual review) rather than apply a wrong book.
			if th.title != "" && !transcribedTitleAgrees(meta.Title, meta.SeriesPosition, th.title) {
				slog.Debug("auto-fetch: candidate title disagrees with transcribed title; skipping auto-apply",
					"name", src.Name(), "candidate_title", meta.Title, "transcribed_title", th.title)
				continue
			}

			// The audio intro alone identified this candidate (the book's own
			// title does not agree), and its runtime does not fit the book's
			// files: a fragment of a long book carries the same intro. Not
			// applied; the cached candidate stays for review, flagged.
			if chk := mfs.transcriptionOnlyIdentification(book, meta, th); chk != nil {
				autoFetchLog.Debug("auto-fetch: %s candidate %q agrees only by the audio intro and its runtime does not fit the book's files (%s); not applied",
					src.Name(), logger.SanitizeLogValue(meta.Title), chk.Verdict)
				continue
			}

			// Review-only source (owner decision 2026-10-06, "fetch but
			// don't apply"): its answer is cached above for review, never
			// applied. The next source in the chain may still apply its own
			// best candidate.
			if IsReviewOnlyCandidateSource(src.Name()) {
				autoFetchLog.Debug("auto-fetch: review-only source %s matched %q; in the fetch cache, not applied",
					src.Name(), logger.SanitizeLogValue(meta.Title))
				reviewOnlyFound = append(reviewOnlyFound, src.Name())
				continue
			}

			// Safety: never apply empty/untitled metadata
			if meta.Title == "" || strings.ToLower(meta.Title) == "untitled" {
				meta.Title = book.Title // keep original
			}

			// The owner's rejections again, read now rather than before the
			// search: a rejection made while the providers answered must be
			// honoured, and the series filter above can promote a record the
			// pick never compared. A rejected record moves on to the next
			// source like the pick's own refusal; an unreadable list fails
			// the book closed.
			if rErr := mfs.refuseOwnerRejected(id, src.Name(), pickedTitle, pickedIDs); rErr != nil {
				if errors.Is(rErr, ErrOwnerRejectedNotApplied) {
					ownerRejectedFound = append(ownerRejectedFound, src.Name())
					continue
				}
				return nil, rErr
			}

			// Record history, strip the user's locked fields, and apply with
			// downgrade protection. `fetched` keeps the full provider record for
			// provenance; `meta` is what actually landed on the book, so the
			// write-back and cover steps below never carry a refused value.
			fetched := meta
			// A position the provider gave WITHOUT a series name is not
			// written: nobody selected it, and it would be pinned onto
			// whatever series the book already has. With a series name the
			// position lands together with that series, so they agree.
			if strings.TrimSpace(meta.Series) == "" {
				meta.SeriesPosition = ""
			}
			previousCoverURL := book.CoverURL
			// Snapshot before the apply: history is recorded from the
			// committed diff after UpdateBook, never from the candidate.
			historyBefore, snapErr := database.SnapshotBook(book)
			if snapErr != nil {
				return nil, snapErr
			}
			// Auto-fetch is fill-only (StripFilledFields): it never overwrites a
			// filled descriptive field.
			meta, _ = StripFilledFields(book, meta)
			// credits: the author join read and written under the store's lock.
			meta, skippedLocked, credits, applyErr := mfs.guardedApply(book, meta, src.Name())
			if applyErr != nil {
				return nil, applyErr
			}
			// Same guard as ApplyMetadataCandidateWithOptions: keep serving the previous
			// cover until the new one is on disk. The UI cannot render the
			// provider's remote url, so a failed or pending download used to
			// leave a blank cover.
			book.CoverURL = renderableCoverURL(previousCoverURL, book.CoverURL, meta.CoverURL)

			// Only the fields this apply changed land, on the row as it stands
			// now: the provider search above is slow, and a whole-row UpdateBook
			// of the earlier read reverted any write that landed meanwhile.
			// History is recorded from the committed row (commitApply). A
			// book with an error means the write stands and its history did
			// not land; commitApply logged it and undo refuses that apply.
			//
			// The commit guard checks the owner's rejections once more under
			// the book's write stripe, the stripe RecordRejection writes
			// under, so a rejection and this write are ordered.
			//
			// The fetch also records that it filled the book
			// (recordAutoFill): the status is written in the same commit, so
			// it is one history batch with the fields and undone with them.
			recordAutoFill(book)
			updatedBook, updateErr := mfs.commitApply(id, historyBefore, book, credits, src.Name(), "",
				composeCommitGuards(retiredCommitGuard(intent, id),
					func(*database.Book) error { return mfs.refuseOwnerRejected(id, src.Name(), pickedTitle, pickedIDs) },
					autoFillCommitGuard(id, historyBefore, book)))
			if updatedBook == nil {
				return nil, updateErr
			}

			mfs.persistFetchedMetadata(id, fetched)

			// File side. The cover is downloaded with the file work, and only
			// when the book has no local cover yet (downloadAutoFetchCover); the
			// audio files are touched only for a book that ALREADY has a library
			// copy under root_dir (auto-fetch never creates one), and only through
			// the file-I/O pool. The file work takes the path lock itself, on the
			// library copy's path, like every other apply (FinishAutoFetchFileWork).
			// meta.CoverURL is post-lock-guard, so a locked cover is not fetched.
			pendingCover := meta.CoverURL
			writeBack := config.AppConfig.WriteBackMetadata
			if sched := mfs.fileWorkScheduler; sched != nil {
				// The job carries the fetch's own intent: the Fetch button
				// (Interactive) writes a retired book's files like any other's;
				// an Unattended fetch never reaches here for a retired book
				// (the fetch refused it), and the job refuses one retired after.
				sched(id, intent, func() {
					// ctx reaches the pool job for its values only: a bulk
					// caller (the iTunes import's enrichment) wraps it with
					// tagger.WithoutBackup; the per-book Fetch button does not.
					err := mfs.FinishAutoFetchFileWork(ctx, id, pendingCover, writeBack, intent)
					// The download logs its own failure; this line is about the rest.
					if _, err := SplitCoverError(err); err != nil {
						slog.Warn("auto-fetch: file-side apply failed; the metadata is in the database", "id", logger.SanitizeLogValue(id), "error", logger.SanitizeLogValue(err.Error()))
					}
				})
			} else {
				// No pool wired (organize's per-call service, tests): no audio
				// file is touched outside the pool, so only the cover is fetched,
				// and only when the book has none.
				// saveCover logs a failure; the fetch itself succeeded.
				_ = mfs.downloadAutoFetchCover(id, pendingCover)
				if fresh, ferr := mfs.db.GetBookByID(id); ferr == nil && fresh != nil {
					updatedBook = fresh
				}
			}

			// A book still missing an ASIN or ISBN goes to
			// metafetch.asin-backfill (Audible only).
			if updatedBook != nil {
				mfs.queueIdentifierBackfill(id, updatedBook)
			}

			return &FetchMetadataResponse{
				Message:             "metadata fetched and applied",
				Book:                updatedBook,
				Source:              src.Name(),
				SkippedLockedFields: skippedLocked,
			}, nil
		}
	}

	if err := fetchNotApplied(book.Title, ownerRejectedFound, reviewOnlyFound); err != nil {
		return nil, err
	}
	if lastErr != nil {
		return nil, fmt.Errorf("no metadata found from any source (last error: %v)", lastErr)
	}
	return nil, fmt.Errorf("no metadata found for '%s' from any source", book.Title)
}

// FetchMetadataForBookByTitle searches metadata sources using only the book's title,
// suppressing the author name. This is useful when the current author is a production
// company and we want to discover the real author from external sources.
//
// ctx bounds the provider searches and gates the apply: a cancelled ctx (a user
// cancel, the op's Timeout, or a lost scan stand-down lease, which cancels the
// holder's ctx) stops the search loop, and the write is refused when the cancel
// lands before the apply starts. A cancel that lands during the apply itself
// (guardedApply/commitApply) does not interrupt it: that one write completes.
//
// intent says who asked, as for FetchMetadataForBook.
func (mfs *Service) FetchMetadataForBookByTitle(ctx context.Context, id string, intent FetchIntent) (*FetchMetadataResponse, error) {
	book, err := mfs.db.GetBookByID(id)
	if err != nil || book == nil {
		return nil, fmt.Errorf("audiobook not found")
	}
	if err := checkFetchIntent(intent, book); err != nil {
		return nil, err
	}
	// Searches AND applies with nobody picking the candidate (the
	// production-company resolvers loop over it), so it refuses a book the
	// owner marked "no match", as FetchMetadataForBook does.
	if IsMarkedNoMatch(book.MetadataReviewStatus) {
		return nil, fmt.Errorf("book %q is marked as no-match: %w", book.Title, ErrMarkedNoMatch)
	}

	var sources []metadata.MetadataSource
	if len(mfs.overrideSources) > 0 {
		sources = mfs.overrideSources
	} else {
		sources = mfs.BuildSourceChain()
	}
	if len(sources) == 0 {
		return nil, fmt.Errorf("no metadata sources enabled")
	}
	if intent == Unattended {
		if sources, err = BackgroundChain(ctx, sources); err != nil {
			return nil, err
		}
	}

	searchTitle := stripChapterFromTitle(book.Title)

	// Resolve narrator for scoring (author intentionally suppressed in this path)
	titleOnlyNarrator := ""
	if book.Narrator != nil && *book.Narrator != "" && !IsGarbageValue(*book.Narrator) {
		titleOnlyNarrator = *book.Narrator
	}

	// Read once, before any source is searched (see FetchMetadataForBook).
	rejected, rejErr := mfs.loadFetchRejections(id)
	if rejErr != nil {
		return nil, rejErr
	}

	var lastErr error
	var reviewOnlyFound, ownerRejectedFound []string
	for _, src := range sources {
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		results, searchErr := src.SearchByTitle(ctx, searchTitle)
		if searchErr != nil {
			lastErr = searchErr
			continue
		}
		if len(results) == 0 && searchTitle != book.Title {
			results, searchErr = src.SearchByTitle(ctx, book.Title)
			if searchErr != nil {
				lastErr = searchErr
				continue
			}
		}
		if len(results) == 0 {
			strippedTitle := stripSubtitle(searchTitle)
			if strippedTitle != searchTitle {
				results, searchErr = src.SearchByTitle(ctx, strippedTitle)
				if searchErr != nil {
					lastErr = searchErr
					continue
				}
			}
		}
		if len(results) == 0 {
			continue
		}

		scored, ownerRejected := pickNotRejected(results, rejected, src.Name(), func(rs []metadata.BookMetadata) []metadata.BookMetadata {
			return mfs.bestTitleMatchForBook(book, rs, "", titleOnlyNarrator, searchTitle, book.Title)
		})
		if ownerRejected {
			ownerRejectedFound = append(ownerRejectedFound, src.Name())
			continue
		}
		if len(scored) == 0 {
			continue
		}
		meta := scored[0]
		pickedTitle, pickedIDs := meta.Title, CandidateIdentifiers(meta.ASIN, meta.ISBN, meta.ISBN10, meta.ISBN13)
		NormalizeMetaSeries(&meta)

		// Review-only source (owner decision 2026-10-06, "fetch but don't
		// apply"): never applied here. Not written to the fetch cache
		// either: these are title-only results, and the cache row is keyed
		// by the book's identity, so the batch fetch would replay them as
		// the answer to its own title-and-author question.
		if IsReviewOnlyCandidateSource(src.Name()) {
			reviewOnlyFound = append(reviewOnlyFound, src.Name())
			continue
		}

		// Re-read the owner's rejections just before the write (see
		// FetchMetadataForBook).
		if rErr := mfs.refuseOwnerRejected(id, src.Name(), pickedTitle, pickedIDs); rErr != nil {
			if errors.Is(rErr, ErrOwnerRejectedNotApplied) {
				ownerRejectedFound = append(ownerRejectedFound, src.Name())
				continue
			}
			return nil, rErr
		}

		// The searches are slow; the caller may have given up meanwhile.
		// Nothing is written on a cancelled ctx.
		if ctx.Err() != nil {
			return nil, context.Cause(ctx)
		}
		fetched := meta
		// Snapshot before the apply: history is recorded from the
		// committed diff after UpdateBook, never from the candidate.
		historyBefore, snapErr := database.SnapshotBook(book)
		if snapErr != nil {
			return nil, snapErr
		}
		// Auto-fetch is fill-only (StripFilledFields): it never overwrites a
		// filled descriptive field.
		meta, _ = StripFilledFields(book, meta)
		// credits: the author join read and written under the store's lock.
		meta, skippedLocked, credits, applyErr := mfs.guardedApply(book, meta, src.Name())
		if applyErr != nil {
			return nil, applyErr
		}

		// Only the fields this apply changed land, on the row as it stands
		// now: the provider search above is slow, and a whole-row UpdateBook
		// of the earlier read reverted any write that landed meanwhile.
		// History is recorded from the committed row (commitApply). A book
		// with an error means the write stands and its history did not land;
		// commitApply logged it and undo refuses that apply. The guard is
		// the owner-rejection check under the write stripe.
		//
		// Like FetchMetadataForBook it records the fill (recordAutoFill).
		recordAutoFill(book)
		updatedBook, updateErr := mfs.commitApply(id, historyBefore, book, credits, src.Name(), "",
			composeCommitGuards(retiredCommitGuard(intent, id),
				func(*database.Book) error { return mfs.refuseOwnerRejected(id, src.Name(), pickedTitle, pickedIDs) },
				autoFillCommitGuard(id, historyBefore, book)))
		if updatedBook == nil {
			return nil, updateErr
		}

		mfs.persistFetchedMetadata(id, fetched)

		// Mirror of ApplyMetadataCandidateWithOptions: tag the book with the
		// source and language so downstream filters (review dialog,
		// upgrade jobs) have provenance to key on.
		mfs.ApplyMetadataSystemTags(id, src.Name(), meta.Language)

		return &FetchMetadataResponse{
			Message:             "metadata fetched by title only",
			Book:                updatedBook,
			Source:              src.Name(),
			SkippedLockedFields: skippedLocked,
		}, nil
	}

	if err := fetchNotApplied(book.Title, ownerRejectedFound, reviewOnlyFound); err != nil {
		return nil, err
	}
	if lastErr != nil {
		return nil, fmt.Errorf("no metadata found from any source (last error: %v)", lastErr)
	}
	return nil, fmt.Errorf("no metadata found for '%s' from any source (title-only search)", book.Title)
}

// SearchContextQuestion is the shared-cache question of one SearchByContext
// call: every field the call sends -- title, the ordered author credits,
// narrator, series, both ISBNs and the ASIN -- so two books that differ in any
// of them (only in series, say) never share an answer.
func SearchContextQuestion(sc *metadata.SearchContext) Question {
	if sc == nil {
		return Question{}
	}
	return Question{
		Title: sc.Title, Authors: CreditsFromFlat(sc.Author), Narrator: sc.Narrator, Series: sc.Series,
		ISBN10: sc.ISBN10, ISBN13: sc.ISBN13, ASIN: sc.ASIN,
	}
}

// cachedSearchByContext is the SearchByContext call FetchMetadataForBook
// makes, behind the shared provider-answer cache (P1, endpoint
// search_context) when metadata_fetch.shared_cache is on: the key hashes the
// FULL SearchContext, the raw answer is stored (empty included) only when the
// call returned no error, and the key is recorded on the book's pointer row.
// Off, it is the bare call.
func (mfs *Service) cachedSearchByContext(ctx context.Context, bookID string, src metadata.MetadataSource, cs metadata.ContextualSearch, sc *metadata.SearchContext) ([]metadata.BookMetadata, error) {
	if !sharedCacheEnabled() || !supportsContextSearch(src) {
		return cs.SearchByContext(ctx, sc)
	}
	provider := metadata.ProviderKey(src)
	endpoint := endpointWithMarketplace(provider, EndpointSearchContext)
	key := NormalizeQuestion(provider, endpoint, SearchContextQuestion(sc))
	rs, cachedAt, err := cachedCall(mfs.db, provider, endpoint, key, cacheUse{}, func() ([]metadata.BookMetadata, error) {
		return cs.SearchByContext(ctx, sc)
	})
	if err != nil {
		return rs, err
	}
	if !cachedAt.IsZero() {
		markReleaseYear(rs, src.Name())
	}
	if perr := database.RecordPCachePointer(mfs.db, bookID, map[string][]string{provider: {key}}, pcacheNow()); perr != nil {
		pcacheLog.Warn("pointer row write failed: book=%s err=%v", logger.SanitizeLogValue(bookID), perr)
	}
	return rs, nil
}

// supportsContextSearch reports whether src really searches by context. A
// ProtectedSource always has the method but answers (nil, nil) when the
// source it wraps has none; that is not an answer and is never cached.
func supportsContextSearch(src metadata.MetadataSource) bool {
	if w, ok := src.(interface{ SupportsContextSearch() bool }); ok {
		return w.SupportsContextSearch()
	}
	_, ok := src.(metadata.ContextualSearch)
	return ok
}

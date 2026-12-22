// file: internal/metabatch/candidates.go
// guid: b2c3d4e5-f6a7-8b9c-0d1e-2f3a4b5c6d7e
//
// Package metabatch contains pure service types and logic for the
// metadata candidate batch fetch / apply pipeline. HTTP handlers live
// in internal/server and import from here; this package has no
// dependency on *Server or gin.

package metabatch

import (
	"context"
	"encoding/json"
	"fmt"
	"runtime"
	"slices"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/books/runrecords"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/mediacore/tasks"
	"golang.org/x/sync/errgroup"
)

// BookFilesGetter is the narrow interface needed by BuildCandidateBookInfo
// to look up file records for a book. Satisfied by database.Store and any
// type that embeds it.
type BookFilesGetter interface {
	GetBookFiles(bookID string) ([]database.BookFile, error)
}

// CandidateBookInfo contains summary info about a book used in candidate results.
type CandidateBookInfo struct {
	ID         string `json:"id"`
	Title      string `json:"title"`
	Author     string `json:"author"`
	FilePath   string `json:"file_path"`
	ITunesPath string `json:"itunes_path,omitempty"`
	CoverURL   string `json:"cover_url,omitempty"`
	Format     string `json:"format,omitempty"`
	FileSize   int64  `json:"file_size_bytes,omitempty"`
	// Duration is the book's canonical runtime (database.ComputeBookRuntime:
	// the sum over its files) when that runtime is COMPLETE, else 0. It used
	// to be Book.Duration, which for a multi-file book with unprobed chapters
	// is a partial sum the review UI showed as the book's length.
	Duration int `json:"duration_seconds,omitempty"`
	// RuntimeStatus is complete | book_aggregate | partial | unknown
	// (database.BookRuntime.Status).
	RuntimeStatus string `json:"runtime_status,omitempty"`
	// RuntimeFilesKnown of RuntimeFilesCounted files carried a duration.
	RuntimeFilesKnown   int `json:"runtime_files_known,omitempty"`
	RuntimeFilesCounted int `json:"runtime_files_counted,omitempty"`
	// AllFilesMissing: every file row of the book is flagged missing, so there
	// is no audio behind it. A book missing only some rows is not reported: an
	// m4b made from mp3s that were then deleted looks the same.
	AllFilesMissing bool `json:"all_files_missing,omitempty"`
	// RuntimeLowerBoundSec is the known-file sum of a PARTIAL runtime: a
	// lower bound for display, never a total to compare.
	RuntimeLowerBoundSec int `json:"runtime_lower_bound_seconds,omitempty"`
	// RuntimeUpperBoundSec is the most a PARTIAL runtime can be, from the
	// files' total size (database.BookRuntime.EstimatedUpperSeconds); 0 when
	// no estimate is possible. A candidate longer than this cannot be the
	// book, which the apply gate refuses as runtime_mismatch.
	RuntimeUpperBoundSec int `json:"runtime_upper_bound_seconds,omitempty"`
	// Language is the book's current language as stored on the
	// Book row (ISO code or full name, whatever was last applied).
	// Used by the review dialog's language filter to hide
	// candidates whose language disagrees with the book's — the
	// motivating Spanish/English "Ancillary Sword" screenshot fix.
	// Empty when the book has no language set, in which case the
	// filter is a no-op for that row.
	Language string `json:"language,omitempty"`
	// TranscribedTitle is the Whisper-parsed title from the book's audio intro.
	// Non-empty means transcription data was available during candidate scoring.
	// Lets the review UI offer a "has transcription" filter to focus on books
	// where audio-derived metadata could confirm or reject the match.
	TranscribedTitle string `json:"transcribed_title,omitempty"`
	// StoredDurationSec is Book.Duration exactly as stored, served only on
	// rows built by BuildCandidateBookInfoNoFiles. It is NOT the canonical
	// runtime -- for a multi-file book it may be a partial sum -- which is
	// why it does not share duration_seconds: those rows are built without
	// reading the book's files, so no canonical runtime exists to report.
	StoredDurationSec int `json:"stored_duration_seconds,omitempty"`
	// Narrator, Series, SeriesPosition, ASIN and ISBN are the book's current
	// values, served so every review card can show what an apply would
	// change (the review page's book-info block). Empty when unset. Series
	// is the embedded Series object's name; a book whose series is held only
	// by SeriesID leaves it empty here and the handler resolves it
	// (ResolveSeriesNames).
	Narrator       string `json:"narrator,omitempty"`
	Series         string `json:"series,omitempty"`
	SeriesPosition string `json:"series_position,omitempty"`
	ASIN           string `json:"asin,omitempty"`
	ISBN           string `json:"isbn,omitempty"`
	// SeriesID is carried (not serialized) so a caller can resolve Series
	// when the book row holds only the id.
	SeriesID *int `json:"-"`
	// AuthorUnread: the book's author could not be read, so an empty Author
	// does not mean the book has none (ResolveAuthorNames).
	AuthorUnread bool `json:"author_unread,omitempty"`
	// OtherAuthors are the book's current authors the match does not name, and
	// what applying the match does with each (metafetch.OtherAuthors).
	OtherAuthors []metafetch.OtherAuthor `json:"other_authors,omitempty"`
	// FileCount is how many book_file rows the book has. Zero (omitted) on
	// rows built without reading files (BuildCandidateBookInfoNoFiles), where
	// the count is unknown rather than zero.
	FileCount int `json:"file_count,omitempty"`
}

// CandidateResult holds the metadata candidate search result for a single book.
type CandidateResult struct {
	Book      CandidateBookInfo            `json:"book"`
	Candidate *metafetch.MetadataCandidate `json:"candidate,omitempty"`
	Status    string                       `json:"status"` // "matched", "no_match", "skipped", "deferred", "error"
	Error     string                       `json:"error_message,omitempty"`
	// FetchedAt is when the cached candidate was written, and IsFresh whether
	// that is still inside database.MetadataCacheTTL.
	//
	// Both are pointers so a path that is not serving from cache omits them
	// entirely. That matters: absent means "this result has no age", which is
	// not the same claim as "this result is stale", and a reviewer acting on a
	// three-month-old candidate needs to be able to tell those apart.
	FetchedAt *time.Time `json:"fetched_at,omitempty"`
	IsFresh   *bool      `json:"is_fresh,omitempty"`
	// Stale is whether the metadata review summary counts this row in its
	// `stale` total (handlers.cacheRowStale): past the TTL AND a refetch would
	// search it. Not the negation of IsFresh -- a no-match-marked book or one
	// with no usable search title can be old without being stale. The review
	// page's stale chip lists exactly the rows with Stale true, so the chip's
	// number and its rows come from one server predicate. Pointer for the
	// same reason as IsFresh: absent means "not served from the cache".
	Stale *bool `json:"stale,omitempty"`
	// FallbackDeferred is set (cache review list only) when a fallback
	// provider's last attempt for the book's row was deferred
	// (MetadataCandidateCache.FallbackDeferred): Google Books' budget was
	// spent, a throttle held it, or it failed for a passing reason, and the
	// book waits for a later run.
	FallbackDeferred bool `json:"fallback_deferred,omitempty"`
	// CandidateHash is metafetch.CandidateHash(*Candidate), served by the
	// cache review list so every review-page apply button can pin exactly the
	// record the owner looked at (metafetch.CandidatePin.ContentHash). Empty
	// elsewhere.
	CandidateHash string `json:"candidate_hash,omitempty"`
	// OwnerRejected: the owner rejected Candidate for this book (POST
	// /metadata/batch-reject-candidates). Served on the review list so the
	// lane can say why every apply button refuses it: a rejected candidate
	// is never applied, whatever pin is sent (applygate.ReasonOwnerRejected).
	OwnerRejected bool `json:"owner_rejected,omitempty"`
	// ReviewStatus is the book's raw MetadataReviewStatus ("" when nobody
	// has ruled on it). Served on the review list's unreviewable bucket, where
	// Status names the bucket rather than the verdict.
	ReviewStatus string `json:"review_status,omitempty"`
	// Cached is set when the batch fetch answered this book from the
	// candidate cache instead of asking the providers: "candidates" for a
	// fresh cached candidate list, "known_empty" for a durable verdict that
	// every enabled provider already answered these inputs with nothing.
	Cached string `json:"cached,omitempty"`
	// SearchQuery is the title the fetch searched by, and SearchQuerySource
	// where it came from (SearchQuerySource* constants: the book's title, or
	// its transcribed title when the title is empty or a placeholder). Empty
	// when no search was attempted.
	SearchQuery       string `json:"search_query,omitempty"`
	SearchQuerySource string `json:"search_query_source,omitempty"`
	// SearchAuthor is the author the search narrowed providers by
	// (metafetch.Service.SearchAuthorFor). Empty when it searched with no
	// author: the book has none, or only a placeholder, which is never sent.
	SearchAuthor string `json:"search_author,omitempty"`
	// Fallback is each fallback provider's turn for this book
	// (metafetch.CandidateFallbackProviderIDs: Open Library, then Google
	// Books), in order, when the rest of the chain left the book without a
	// usable candidate (none, all owner-rejected, all refused by the ASIN /
	// identity checks, or the best below the apply score floor). Empty when
	// the chain had a usable candidate or no fallback provider was due.
	Fallback []FallbackStep `json:"fallback,omitempty"`
	// FailedSources names the chain sources the search could NOT ask or hear
	// from (a timeout, a 5xx, a throttle), whatever the book's Status: a
	// matched or no_match row with FailedSources set is DEGRADED -- the other
	// sources answered, these did not. The cache row records them as owed
	// (database.MetadataCandidateCache.OwedSources), and the batch fetch asks
	// them again, alone, on a bounded backoff (database.OwedBackoff) that ends
	// after database.OwedMaxAsks asks; the row's candidates are kept meanwhile.
	// Named apart from the search response's sources_failed (a map of source
	// to message): this is a list of names.
	//
	// ErrorCause is why, in one stable word (metadata.FailureCause:
	// bad_asin, timeout, rate_limited, quota, provider_held, upstream_5xx,
	// client_4xx, canceled, transport, other) -- for a Status "error" row the
	// cause of the failure, for a degraded row the cause of its failed source.
	// The run's refresh summary counts by it. Both omitted when every source
	// answered.
	FailedSources []string `json:"failed_sources,omitempty"`
	// OwedGaveUp names the chain sources whose ask in this run used up the
	// row's asks (database.OwedMaxAsks): the book is left alone for them until an
	// owner retry (a forced refetch) or the row's TTL refetch starts a fresh
	// schedule. Additive; rows from before it decode with none.
	OwedGaveUp []string `json:"owed_gave_up,omitempty"`
	// OwedPending and OwedExhausted are what the book's cache row says NOW about
	// the chain sources it owes an answer (database.MetadataCandidateCache.
	// OwedSources), served on the review lane's rows (not a fetch run's):
	// pending ones will be asked again on the backoff (database.OwedBackoff),
	// exhausted ones used all database.OwedMaxAsks asks and are left alone until
	// an owner retry or the row's TTL refetch. Source display names, sorted;
	// additive, omitted when empty.
	OwedPending   []string `json:"owed_pending,omitempty"`
	OwedExhausted []string `json:"owed_exhausted,omitempty"`
	ErrorCause    string   `json:"error_cause,omitempty"`
}

// FallbackStep outcomes.
const (
	// FallbackMatched: the provider returned candidates (merged into the
	// book's cached ones); the chain stops once the book has a usable one.
	FallbackMatched = "matched"
	// FallbackNoMatch: the provider answered with nothing for this search
	// identity; it is remembered (the cache's EmptyAnswers) and not asked
	// again for the same identity until the answer ages out.
	FallbackNoMatch = "no_match"
	// FallbackDeferred: not answered for a passing reason -- the Google Books
	// daily budget is spent, the provider is held by a throttle, it answered
	// 429/5xx or timed out, or the owner-manual check could not be read. The
	// book is left for the next run, never recorded as no_match.
	FallbackDeferred = "deferred"
	// FallbackError: the provider refused for good (a 4xx other than a quota
	// or rate refusal), or failed in a way no retry is known to fix. For Open
	// Library the fallback moves on to Google Books; for Google Books the
	// book's result is an error, and a permanent refusal is remembered on the
	// cache row (FallbackAttempts) so it is not re-asked every run.
	FallbackError = "error"
	// FallbackSkipped: the fetch-side gates refused the fallback for this
	// book (metadata applied; owner-manual-only skips Google Books only).
	FallbackSkipped = "skipped"
)

// FallbackStep is one fallback provider's turn for one book.
type FallbackStep struct {
	// Provider is the provider id ("openlibrary", "google-books").
	Provider string    `json:"provider"`
	Outcome  string    `json:"outcome"`
	At       time.Time `json:"at"`
	Detail   string    `json:"detail,omitempty"`
}

// BatchFetchRequest is the JSON body for the batch candidate fetch handler.
// One of BookIDs, Selection or Stale must be provided; OnlyUnmatched can be
// combined with any of them to exclude books that already have a "matched"
// candidate.
type BatchFetchRequest struct {
	BookIDs       []string                  `json:"book_ids"`
	Selection     *operations.SelectionSpec `json:"selection"`
	OnlyUnmatched bool                      `json:"only_unmatched"`
	// Force bypasses the candidate-cache skip in the fetch op (see
	// FetchOpParams.Force). Default false: an unchanged book is not refetched.
	Force bool `json:"force"`
	// Stale, with no BookIDs and no Selection, targets every book the metadata
	// review summary counts as `stale` (handlers.StaleCachedBookIDs), resolved
	// on the server so the count the UI shows and the set that is refetched
	// come from one predicate. It implies Force: a stale zero-candidate row
	// whose providers all answered empty 30-90 days ago would otherwise be
	// served as known-empty (MetadataKnownEmptyTTL is 90 days) and stay stale.
	Stale bool `json:"stale"`
	// Interactive is the review page's "Search again" on ONE book: a person
	// waiting on that book, so its lookups may use the Google Books quota
	// background work leaves reserved (owner decision 2026-10-06). Honored
	// only for exactly one explicit book id (server.singleBookSearch): the
	// last 1-book chunk of a large selection does not send it, and no
	// selection or stale refetch is ever interactive.
	Interactive bool `json:"interactive,omitempty"`
}

// BatchApplyRequest is the JSON body for the batch candidate apply handler.
type BatchApplyRequest struct {
	// DryRun defaults to TRUE when absent: an API caller that does not say
	// dry_run:false gets a preview (metadata.bulk-apply-preview), not an apply.
	// The web UI's Apply button sends dry_run:false explicitly.
	DryRun      *bool    `json:"dry_run,omitempty"`
	OperationID string   `json:"operation_id" binding:"required"`
	BookIDs     []string `json:"book_ids" binding:"required"`
}

// LatestMatchedBookIDs returns the set of book IDs whose most-recent
// metadata_candidate_fetch result has status "matched". Used to exclude
// already-matched books when OnlyUnmatched is requested.
func LatestMatchedBookIDs(ctx context.Context, store operationResultReader, client RunLister) map[string]bool {
	latest := LatestFetchResults(ctx, store, client)
	matched := make(map[string]bool, len(latest))
	for bookID, r := range latest {
		if r.Status == "matched" {
			matched[bookID] = true
		}
	}
	return matched
}

// LatestFetchResults returns each book's most recent candidate-fetch result,
// with review decisions applied. It reads core's rows-by-subject index when
// the store's index is complete (TASK-08h), else every fetch run's results.
// A failed listing yields what was read before it, as it always has: callers
// treat a missing book as never fetched.
func LatestFetchResults(ctx context.Context, store operationResultReader, client RunLister) map[string]database.OperationResult {
	if latest, ok := latestFetchResultsIndexed(ctx, store, client); ok {
		return latest
	}
	return latestFetchResultsScanned(ctx, store, client)
}

// latestFetchResultsScanned reads every result of up to 5,000 fetch runs and
// keeps the newest per book. Without an index this is the only complete
// answer; it reads every pre-index source runrecords knows.
func latestFetchResultsScanned(ctx context.Context, store operationResultReader, client RunLister) map[string]database.OperationResult {
	latest := map[string]database.OperationResult{}
	// Spans both keyspaces — see CandidateFetchOps. This gates OnlyUnmatched,
	// so a v2-only scan would report every historically-matched book as
	// unmatched and re-fetch the lot.
	for _, op := range CandidateFetchOps(ctx, store, client, 5000) {
		results, err := ReviewedResults(ctx, client, store, op.ID)
		if err != nil {
			continue
		}
		mergeLatest(latest, results)
	}
	return latest
}

// latestFetchResultsIndexed answers from core's index: the newest fetch row
// filed under each book. ok is false when the client has no index or the
// store's index is incomplete (rows from before it exist outside it), and
// the caller scans instead. Every result is a core row once the side-records
// step has run (it also writes the index's complete mark).
func latestFetchResultsIndexed(ctx context.Context, store operationResultReader, client RunLister) (map[string]database.OperationResult, bool) {
	idx, ok := client.(tasks.SubjectRows)
	if !ok {
		return nil, false
	}
	latest := map[string]database.OperationResult{}
	decisions := map[tasks.RunID]map[string]database.ReviewDecision{}
	q := tasks.SubjectRowQuery{
		Subject: runrecords.BookSubject(""),
		Kinds:   []tasks.Kind{candidateFetchKind, candidateFetchRetiredKind},
		Latest:  true,
	}
	for rr, err := range idx.RowsBySubject(ctx, q) {
		if err != nil {
			return nil, false
		}
		var v database.OperationResult
		if json.Unmarshal(rr.Row.Data, &v) != nil || v.BookID == "" || v.OperationID != string(rr.Run) {
			continue // ReviewedResults would refuse it too
		}
		d, seen := decisions[rr.Run]
		if !seen {
			if d, err = store.ReviewDecisions(string(rr.Run)); err != nil {
				return nil, false
			}
			decisions[rr.Run] = d
		}
		reviewed, err := WithReviewDecisions([]database.OperationResult{v}, d)
		if err != nil {
			return nil, false
		}
		latest[v.BookID] = reviewed[0]
	}
	return latest, true
}

// mergeLatest keeps, per book, the result with the latest CreatedAt.
func mergeLatest(latest map[string]database.OperationResult, results []database.OperationResult) {
	for _, r := range results {
		if ex, ok := latest[r.BookID]; !ok || r.CreatedAt.After(ex.CreatedAt) {
			latest[r.BookID] = r
		}
	}
}

// BuildCandidateBookInfo builds a CandidateBookInfo from a database.Book.
// store is used to look up BookFile.ITunesPath (the authoritative field).
func BuildCandidateBookInfo(store BookFilesGetter, book *database.Book) CandidateBookInfo {
	return BuildCandidateBookInfoWithFacts(book, ReadBookFileFacts(store, book))
}

// BookFileFacts is everything BuildCandidateBookInfo takes from a book's file
// rows: the first row's iTunes path and the canonical runtime, plus the read
// error (a failed read reports the runtime as unknown, see applyRuntimeInfo).
// A listing that reads every book's rows once can keep these few fields per
// book instead of the rows, and build the info again from a fresher book row
// later without another file read.
type BookFileFacts struct {
	ITunesPath string
	Runtime    database.BookRuntime
	// FileCount is len(rows) of a successful read; 0 when the read failed.
	FileCount int
	Err       error
}

// ReadBookFileFacts reads book's file rows from store and reduces them to
// BookFileFacts.
func ReadBookFileFacts(store BookFilesGetter, book *database.Book) BookFileFacts {
	bfs, bfErr := store.GetBookFiles(book.ID)
	var f BookFileFacts
	if bfErr == nil && len(bfs) > 0 {
		f.ITunesPath = bfs[0].ITunesPath
	}
	if bfErr == nil {
		f.FileCount = len(bfs)
	}
	f.Runtime = database.ComputeBookRuntime(book, bfs)
	f.Err = bfErr
	return f
}

// BuildCandidateBookInfoWithFacts is BuildCandidateBookInfo with the file
// rows already reduced to facts (ReadBookFileFacts).
func BuildCandidateBookInfoWithFacts(book *database.Book, facts BookFileFacts) CandidateBookInfo {
	info := bookRowInfo(book)
	info.ITunesPath = facts.ITunesPath
	info.FileCount = facts.FileCount
	applyRuntimeInfo(&info, facts.Runtime, facts.Err)
	return info
}

// BuildCandidateBookInfoNoFiles builds a CandidateBookInfo from the book row
// alone, with no file read. It is for listings that span thousands of books
// already fetched in one batch (the review list's unreviewable bucket), where
// BuildCandidateBookInfo's per-book GetBookFiles would be an N+1.
//
// Without the files there is no canonical runtime, so duration_seconds and
// runtime_status stay empty and the stored Book.Duration is reported as
// StoredDurationSec instead -- labelled for what it is rather than passed off
// as the book's length.
func BuildCandidateBookInfoNoFiles(book *database.Book) CandidateBookInfo {
	info := bookRowInfo(book)
	if book.Duration != nil && *book.Duration > 0 {
		info.StoredDurationSec = *book.Duration
	}
	return info
}

// bookRowInfo copies the fields of CandidateBookInfo that come from the book
// row itself; the two builders above differ only in what they add after it.
func bookRowInfo(book *database.Book) CandidateBookInfo {
	info := CandidateBookInfo{
		ID:       book.ID,
		Title:    book.Title,
		FilePath: book.FilePath,
		Format:   book.Format,
	}
	if book.Author != nil {
		info.Author = book.Author.Name
	}
	if book.CoverURL != nil {
		info.CoverURL = *book.CoverURL
	}
	if book.FileSize != nil {
		info.FileSize = *book.FileSize
	}
	if book.Language != nil {
		info.Language = *book.Language
	}
	if book.TranscribedTitle != nil && *book.TranscribedTitle != "" {
		info.TranscribedTitle = *book.TranscribedTitle
	}
	info.Narrator = derefString(book.Narrator)
	info.ASIN = derefString(book.ASIN)
	info.ISBN = derefString(book.ISBN13)
	if info.ISBN == "" {
		info.ISBN = derefString(book.ISBN10)
	}
	info.SeriesID = book.SeriesID
	if book.Series != nil && book.SeriesID != nil && book.Series.ID == *book.SeriesID {
		info.Series = book.Series.Name
	}
	if raw := derefString(book.SeriesPositionRaw); raw != "" {
		info.SeriesPosition = raw
	} else if book.SeriesSequence != nil && *book.SeriesSequence > 0 {
		info.SeriesPosition = fmt.Sprintf("%d", *book.SeriesSequence)
	}
	return info
}

// SeriesBatchGetter is the read ResolveSeriesNames needs.
type SeriesBatchGetter interface {
	GetSeriesByIDs(ids []int) (map[int]*database.Series, error)
}

// ResolveSeriesNames fills Book.Series on every result whose book row held
// only a SeriesID (the embedded Series object is dropped when it cannot be
// kept consistent; reads then fall back to the series table). The review
// listing serves whole buckets (the lane sends all=true), so this is ONE
// batch read for every missing id across results, never a read per row, and
// none at all when no row needs one. A nil store or a failed read leaves those
// names empty.
func ResolveSeriesNames(store SeriesBatchGetter, results []CandidateResult) {
	if store == nil {
		return
	}
	seen := map[int]bool{}
	var ids []int
	for i := range results {
		b := &results[i].Book
		if b.Series == "" && b.SeriesID != nil && !seen[*b.SeriesID] {
			seen[*b.SeriesID] = true
			ids = append(ids, *b.SeriesID)
		}
	}
	if len(ids) == 0 {
		return
	}
	byID, err := store.GetSeriesByIDs(ids)
	if err != nil {
		return
	}
	for i := range results {
		b := &results[i].Book
		if b.Series != "" || b.SeriesID == nil {
			continue
		}
		if s := byID[*b.SeriesID]; s != nil {
			b.Series = s.Name
		}
	}
}

// ResolveAuthorNames sets Book.OtherAuthors, and Book.Author on every result to
// the book's live primary author (database.LiveBookAuthorNames). The Author object embedded in a
// book row is a snapshot: empty on most books and stale on some, so a review
// card built from it said an apply "fills" an author the book already had.
// books[i] is results[i]'s row. A read that fails sets AuthorUnread instead of
// leaving a blank that reads as "no author"; so does a nil store.
//
// Whole buckets are served here (all=true), so the point reads run on a bounded
// pool. Each worker writes only its own row. Call it after ResolveSeriesNames:
// an author credit that is only the series' name is judged by it.
func ResolveAuthorNames(store database.BookAuthorReader, books []*database.Book, results []CandidateResult) {
	people, _ := authorcredit.CurrentAuthority(store)
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for i := range results {
		g.Go(func() error {
			b := &results[i].Book
			b.Author, b.AuthorUnread, b.OtherAuthors = "", true, nil
			if store == nil {
				return nil
			}
			names, err := database.LiveBookAuthorNames(store, books[i])
			if err != nil {
				return nil
			}
			c := results[i].Candidate
			if c != nil && books[i] != nil && len(names) > 0 && !(len(names) == 1 && strings.EqualFold(names[0], c.Author)) {
				others, err := metafetch.OtherAuthors(store, books[i], *c, b.Series, people)
				if err != nil {
					return nil
				}
				b.OtherAuthors = others
			}
			b.AuthorUnread = false
			if len(names) > 0 {
				b.Author = names[0]
			}
			return nil
		})
	}
	_ = g.Wait()
}

func derefString(p *string) string {
	if p == nil {
		return ""
	}
	return *p
}

// CountByStatus counts CandidateResults with the given status.
func CountByStatus(results []CandidateResult, status string) int {
	n := 0
	for _, r := range results {
		if r.Status == status {
			n++
		}
	}
	return n
}

// RejectedCandidateReader is what LoadRejectedCandidateKeys reads: the
// owner's rejections under their key prefix (metafetch.RejectedCandidatePrefix).
type RejectedCandidateReader = metafetch.RejectedCandidateReader

// LoadRejectedCandidateKeys is bookID's rejections in matching form
// (metafetch.LoadRejectedCandidates; look one up with RejectedSet.Has). A
// failed read answers an empty set: use it only where a missed rejection
// cannot apply anything (ranking, counting). An apply path reads
// metafetch.LoadRejectedCandidates and refuses the book on its error.
func LoadRejectedCandidateKeys(store RejectedCandidateReader, bookID string) metafetch.RejectedSet {
	keys, err := metafetch.LoadRejectedCandidates(store, bookID)
	if err != nil {
		return metafetch.RejectedSet{}
	}
	return keys
}

// applyRuntimeInfo copies a canonical runtime onto info. A file-read error
// leaves the runtime unknown rather than trusting Book.Duration.
func applyRuntimeInfo(info *CandidateBookInfo, rt database.BookRuntime, readErr error) {
	if readErr != nil {
		rt = database.BookRuntime{Source: database.RuntimeSourceNone, BookAggregateSec: rt.BookAggregateSec}
	}
	info.RuntimeStatus = rt.Status()
	info.AllFilesMissing = rt.AllFilesMissing
	info.RuntimeFilesKnown, info.RuntimeFilesCounted = rt.FilesKnown, rt.FilesCounted
	if sec, ok := rt.KnownSeconds(); ok {
		info.Duration = sec
	} else if rt.Partial() {
		info.RuntimeLowerBoundSec = rt.Seconds
		if upper, ok := rt.EstimatedUpperSeconds(); ok {
			info.RuntimeUpperBoundSec = upper
		}
	}
}

// ReviewedResults returns the current review view. The raw fetch rows remain
// available to run history and migration callers, including legacy decisions.
func ReviewedResults(ctx context.Context, client RunLister, store database.ReviewDecisionReader, runID string) ([]database.OperationResult, error) {
	rows, err := runrecords.New(client).Results(ctx, runID)
	if err != nil || len(rows) == 0 {
		return rows, err
	}
	decisions, err := store.ReviewDecisions(runID)
	if err != nil {
		return nil, err
	}
	return WithReviewDecisions(rows, decisions)
}

// WithReviewDecisions keeps list counts and the JSON used by apply in sync.
// Copy on write and preserve fields unknown to CandidateResult.
func WithReviewDecisions(rows []database.OperationResult, decisions map[string]database.ReviewDecision) ([]database.OperationResult, error) {
	if len(decisions) == 0 {
		return rows, nil
	}
	out := slices.Clone(rows)
	for i, r := range out {
		d, ok := decisions[r.BookID]
		if !ok {
			continue
		}
		out[i].Status = d.Status
		// A row whose JSON does not decode keeps its JSON: the readers already
		// skip such rows, and one bad row must not hide the whole run.
		var payload map[string]json.RawMessage
		if err := json.Unmarshal([]byte(r.ResultJSON), &payload); err != nil || payload == nil {
			continue
		}
		payload["status"], _ = json.Marshal(d.Status)
		data, err := json.Marshal(payload)
		if err != nil {
			return nil, err
		}
		out[i].ResultJSON = string(data)
	}
	return out, nil
}

// file: internal/metafetch/cache.go
// guid: a4f33a2e-3b4d-4306-bdce-476758e39120
//
// Cache-layer on top of metafetch.Service. The persisted record type
// lives in internal/books/store (MetadataCandidateCache) — re-exported
// here via a type alias so existing metafetch callers keep their
// import path. The forbidden direction (database → metafetch) is
// preserved: metafetch imports database, never the other way.

package metafetch

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"hash/fnv"
	"log/slog"
	"maps"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/authority"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"golang.org/x/time/rate"
)

// ErrStaleMetadataCache is returned by ValidateCachedIdentity when the cache
// entry's stored SourceHash does not match a hash recomputed over the book's
// CURRENT search inputs — i.e. the book's identity drifted since the cache was
// written. Callers treat a non-nil error as "skip + log" (fail-closed).
var ErrStaleMetadataCache = errors.New("metadata cache stale: source hash mismatch")

// ErrCandidateRowStale is CandidateIdentityStale's refusal for a row marked
// Stale: the book was retitled or re-credited after the row's candidates were
// fetched, so they answer another question. Like ErrCandidateASINReplaced it
// does not wrap ErrStaleMetadataCache, so no transcription lifts it.
var ErrCandidateRowStale = errors.New("metadata cache stale: the book's search identity changed after these candidates were fetched")

// ErrCandidateASINReplaced is CandidateIdentityStale's refusal: the book's ASIN
// was replaced or cleared after its cached candidates were fetched, and the
// candidate does not carry the book's current ASIN. It deliberately does NOT
// wrap ErrStaleMetadataCache: the gate's transcription lift explains a stale
// QUERY (cachedTranscribedSearch keys on that sentinel), and nothing about a
// transcription explains a book now identified by another record.
var ErrCandidateASINReplaced = errors.New("metadata cache stale: the book's ASIN changed after these candidates were fetched")

// CandidateIdentityStale reports whether candidate c, cached in entry, is for
// an identity the book no longer has. Two things make it so. The row is marked
// Stale (MetadataCandidateCache.Stale: the book was retitled or re-credited
// after the fetch): every candidate of the row is refused with
// ErrCandidateRowStale, whatever it carries. Otherwise the candidate was
// fetched for an ASIN book no longer carries (MetadataCandidateCache.
// ASINReplaced) and does not carry the book's current one. A candidate whose
// ASIN equals the book's current ASIN is current whatever the row says: it
// is the record the book now holds, typically the one just applied. A
// candidate naming a different ASIN is stale here too; the gate's
// asin_conflict check refuses it as well.
//
// nil when the row is not marked stale and records no replacement. Callers: the bulk-apply planner
// (identity leg, never lifted by a transcription), the transcription
// auto-apply, the single-book dialog's candidate flags.
func CandidateIdentityStale(entry *MetadataCandidateCache, book *database.Book, c *MetadataCandidate) error {
	if entry == nil || book == nil || c == nil {
		return nil
	}
	if entry.Stale {
		return fmt.Errorf("%w: book %s: the book was retitled or re-credited after these candidates were fetched (question %s)",
			ErrCandidateRowStale, book.ID, entry.StaleQuestionFP)
	}
	was, replaced := entry.ASINReplaced(book.ASIN)
	if !replaced {
		return nil
	}
	cur := trimmedASIN(book)
	if cur != "" && strings.EqualFold(strings.TrimSpace(c.ASIN), cur) {
		return nil
	}
	if cur == "" {
		return fmt.Errorf("%w: book %s: fetched for ASIN %s, which the book no longer carries", ErrCandidateASINReplaced, book.ID, was)
	}
	return fmt.Errorf("%w: book %s: fetched for ASIN %s, the book now carries %s", ErrCandidateASINReplaced, book.ID, was, cur)
}

// MetadataCandidateCache is a re-export of the persistence type so
// metafetch callers don't need to know about internal/books/store.
type MetadataCandidateCache = database.MetadataCandidateCache

// MetadataCacheSummary is the lightweight enumeration record.
type MetadataCacheSummary = database.MetadataCacheSummary

// metadataCacheTopN caps how many candidates we persist per book.
// Matches the existing default response size.
const metadataCacheTopN = 10

// nowClock is the overriding clock tests install (SetClockForTesting); nil is
// the wall clock. An atomic pointer, because ops and workers of an earlier test
// can still be reading the time while a later test installs its own.
var nowClock atomic.Pointer[func() time.Time]

// nowUTC is the time the cache's freshness and the owed-source backoff read.
// Overridable for tests through SetClockForTesting.
func nowUTC() time.Time {
	if fn := nowClock.Load(); fn != nil {
		return (*fn)()
	}
	return time.Now().UTC()
}

// GetCachedCandidates returns the cached entry for bookID plus a
// freshness flag (entry.IsFresh()). Returns (nil, false, nil) for
// cache-miss. Errors are real I/O failures.
//
// A row an earlier search version wrote comes back with its candidates
// filtered by this version's position rules (filterLegacyCandidates): the
// apply paths read candidates here, and a sibling the old ladder pooled must
// not be applyable. The stored row is not rewritten, and nothing is
// refetched. Only such a row costs more than the cache read: a row this
// version wrote is recognized by its stamp (isCurrentFingerprint) and
// returned as stored, with no book read.
func (mfs *Service) GetCachedCandidates(bookID string) (*MetadataCandidateCache, bool, error) {
	if mfs == nil || mfs.db == nil {
		return nil, false, nil
	}
	entry, err := mfs.db.GetMetadataCache(bookID)
	if err != nil {
		return nil, false, err
	}
	if entry == nil {
		return nil, false, nil
	}
	if len(entry.Candidates) > 0 && !isCurrentFingerprint(entry.SearchFingerprint) {
		book, berr := mfs.db.GetBookByID(bookID)
		if berr != nil {
			return nil, false, berr
		}
		if book != nil {
			filtered, ferr := mfs.filterLegacyForBook(entry, book, mfs.db, mfs.bookRuntime(book))
			if ferr != nil {
				return nil, false, ferr
			}
			entry = filtered
		}
	}
	return entry, entry.IsFresh(), nil
}

// GetCachedCandidatesPreloaded is GetCachedCandidates for a caller that has
// already read the book (nil when it no longer resolves) and holds its file
// rows: a listing over the whole cache (the review page's loader) reads every
// book in one batch and every book's files in one batch, and the per-row
// GetBookByID plus the per-book GetBookFiles range scan behind the legacy
// filter's runtime were 38% of a 119 s review request on production.
//
// The result is identical to GetCachedCandidates for the same store state:
// the same stamp gate, the same live-author hint (read through authors), and
// the same runtime rule (database.LoadBookRuntime over files).
func (mfs *Service) GetCachedCandidatesPreloaded(bookID string, book *database.Book, files database.BookFilesGetter, authors database.BookAuthorReader) (*MetadataCandidateCache, bool, error) {
	if mfs == nil || mfs.db == nil {
		return nil, false, nil
	}
	entry, err := mfs.db.GetMetadataCache(bookID)
	if err != nil {
		return nil, false, err
	}
	if entry == nil {
		return nil, false, nil
	}
	if len(entry.Candidates) > 0 && !isCurrentFingerprint(entry.SearchFingerprint) && book != nil {
		rt, rerr := database.LoadBookRuntime(files, book)
		if rerr != nil {
			cachePreloadLog.Warn("book files unreadable; runtime treated as unknown: book_id=%s err=%v", book.ID, rerr)
		}
		filtered, ferr := mfs.filterLegacyForBook(entry, book, authors, localRuntimeOf(rt))
		if ferr != nil {
			return nil, false, ferr
		}
		entry = filtered
	}
	return entry, entry.IsFresh(), nil
}

var cachePreloadLog = logger.New("metafetch.cache")

// filterLegacyForBook is the GetCachedCandidates legacy filter for a resolved
// book: the search author hint is the book's first live author, read through
// authors, and runtime is the book's local runtime (bookRuntime).
func (mfs *Service) filterLegacyForBook(entry *MetadataCandidateCache, book *database.Book, authors database.BookAuthorReader, runtime localRuntime) (*MetadataCandidateCache, error) {
	live, err := database.LiveBookAuthorNames(authors, book)
	if err != nil {
		return nil, err
	}
	author := ""
	if len(live) > 0 {
		author = SearchAuthorHint(live[0])
	}
	return mfs.filterLegacyCandidatesRuntime(entry, book, book.Title, author, runtime), nil
}

// filterLegacyCandidates returns entry with its candidates filtered by this
// version's position rules when an earlier search version wrote it (its
// stamp is not isCurrentFingerprint: a version "1" fingerprint, or none),
// else entry itself. The criteria are the ones a search for query builds now
// (newStrongCriteria), so a legacy sibling ("Rogue Ascension 7" pooled for
// book 8) is dropped exactly as a fresh search would drop it. A copy is
// returned; the stored row is untouched.
//
// The gate is the stamp, not a fingerprint match, on purpose: a row a
// user-typed query wrote carries the legacy fingerprint of THAT query, which
// the book's title never reproduces, so a match-based gate let it through
// unfiltered. Such a row is filtered by the book's own title, the identity
// the apply paths write to. If the typed query named another position on
// purpose (a mislabeled book), its candidate is held back until the user
// searches again under this version, whose row is not re-filtered.
func (mfs *Service) filterLegacyCandidates(entry *MetadataCandidateCache, book *database.Book, query, author string) *MetadataCandidateCache {
	if entry == nil || len(entry.Candidates) == 0 || isCurrentFingerprint(entry.SearchFingerprint) {
		return entry
	}
	return mfs.filterLegacyCandidatesRuntime(entry, book, query, author, mfs.bookRuntime(book))
}

// filterLegacyCandidatesRuntime is filterLegacyCandidates with the book's
// runtime already known, for a caller that holds the book's file rows.
func (mfs *Service) filterLegacyCandidatesRuntime(entry *MetadataCandidateCache, book *database.Book, query, author string, runtime localRuntime) *MetadataCandidateCache {
	if entry == nil || len(entry.Candidates) == 0 || isCurrentFingerprint(entry.SearchFingerprint) {
		return entry
	}
	in := mfs.resolveSearchInputs(book, query, author, "")
	c := newStrongCriteria(in.parsed, in.title, in.literal, in.asin, in.author, runtime)
	cp := *entry
	cp.Candidates = c.filterCarried(entry.Candidates)
	return &cp
}

// ValidateCachedIdentity closes the metadata-cache TOCTOU window (INIT-3-T5):
// the cache is keyed only by book ID, so an entry can be refreshed between the
// gate read and the apply. This recomputes the existing hashSearchInputs over
// the book's CURRENT fields and compares it to the SourceHash stored at write
// time. It reuses hashSearchInputs exactly — no second hashing scheme — and
// does not touch mfs.db, so it is safe on a minimal Service.
//
// Three-case semantics (mirrored in the tests):
//   - stored hash EMPTY (legacy row predating the field being load-bearing) →
//     fail-OPEN: slog.Warn + nil, so an UNCHANGED book still applies via the
//     existing slot-0 identity guard;
//   - hash MISMATCH → fail-CLOSED: ErrStaleMetadataCache (wrapped with book ID);
//   - hash MATCH → nil.
//
// Note: the two production cache writers hash different input shapes — the batch
// path (metadata_batch_candidates.go) passes narrator/series as empty strings;
// the UI handler path passes user-typed values. Recomputing over the book's
// current fields therefore fails CLOSED for a row whose stored hash came from
// inputs that differ from the book's fields (e.g. a book with a narrator cached
// via the batch path). That is intentional and conservative: refusing an apply
// never mutates data — it only declines to reuse a cache row whose provenance
// no longer matches the book.
func (mfs *Service) ValidateCachedIdentity(entry *MetadataCandidateCache, bookID, query, author, narrator, series string) error {
	if entry == nil {
		return nil
	}
	if entry.SourceHash == "" {
		// Legacy row written before SourceHash was load-bearing. Fail open so
		// an unchanged book still applies; the slot-0 identity guard remains.
		slog.Warn("metafetch ValidateCachedIdentity: legacy cache row has empty SourceHash, applying (fail-open)", "id", bookID)
		return nil
	}
	want := hashSearchInputs(bookID, query, author, narrator, series)
	if entry.SourceHash != want {
		return fmt.Errorf("%w: book %s (stored %s, current %s)", ErrStaleMetadataCache, bookID, entry.SourceHash, want)
	}
	return nil
}

// ValidateCachedIdentityForBook is ValidateCachedIdentity for a caller holding
// the book, and it knows the two input shapes the cache writers use.
//
// The batch fetch (fetchCandidateForBook) hashes (title, author, "", ""): it
// never searched by narrator or series. Recomputing over the book's CURRENT
// narrator and series, as the transcription path does, would fail closed on
// every batch-cached book that has either one, which is most of a library, and
// a bulk-apply gate built on that would read as mass identity drift that never
// happened. So a row passes when its hash matches either the full shape
// (title, author, narrator, series — the UI writer for an untyped search) or
// the batch shape (title, author, "", ""). Both are "the book's current
// fields"; a row matching neither was fetched for a title or author the book
// no longer has, and fails closed with ErrStaleMetadataCache. A legacy row
// with no hash keeps ValidateCachedIdentity's fail-open.
//
// "The book's current author" is any form a writer could have hashed
// (CurrentAuthorForms): the Book.Author snapshot and the live author
// (liveAuthors, database.LiveBookAuthorNames), which the batch fetch hashes
// since 2026-09-28 and the certainty gate judges by. A row fetched for the
// live author was fetched for the book as it is, so it is not stale.
//
// A row the batch fetch wrote BEFORE that change was hashed with no author:
// GetBookByID leaves Book.Author unhydrated, so the hint was "" even for a
// book with an author. Such a row passes only through cachedQueryMatches'
// fingerprint leg -- its stored search fingerprint, which bound the author
// resolved from AuthorID, must equal the fingerprint of a search for the
// live author now. A no-author row with no fingerprint stays stale, and so
// does one whose author has since changed.
//
// A search dialog's plain fetch hashed no inputs at all until 2026-12-30
// (FetchAndCache now hashes the title and author the search resolves). Such a
// row passes on its search fingerprint alone (noInputsRowMatches).
//
// CachedBatchVerdict validates with this same function and the same live
// authors, so a row the batch fetch reuses is a row the apply gate accepts.
func (mfs *Service) ValidateCachedIdentityForBook(entry *MetadataCandidateCache, book *database.Book, liveAuthors []string) error {
	if entry == nil {
		return nil
	}
	if book == nil {
		return fmt.Errorf("%w: book %s no longer exists", ErrStaleMetadataCache, entry.BookID)
	}
	narrator, series := "", ""
	if book.Narrator != nil {
		narrator = *book.Narrator
	}
	if book.Series != nil {
		series = book.Series.Name
	}
	forms := CurrentAuthorForms(book, liveAuthors)
	if entry.SourceHash != "" {
		if mfs.cachedQueryMatches(entry, book, liveAuthors, forms, book.Title) {
			return nil
		}
		for _, author := range forms[1:] {
			if mfs.ValidateCachedIdentity(entry, book.ID, book.Title, author, narrator, series) == nil {
				return nil
			}
		}
		// A blank title is no identity for a fingerprint to prove.
		if strings.TrimSpace(book.Title) != "" && mfs.noInputsRowMatches(entry, book, liveAuthors, book.Title) {
			return nil
		}
	}
	// The first form's error is the one reported: it names the snapshot, the
	// input every earlier refusal named.
	return mfs.ValidateCachedIdentity(entry, book.ID, book.Title, forms[0], narrator, series)
}

// CachedQueryMatchesIdentity reports whether entry was written by a batch
// fetch that searched book by query, with the book's CURRENT author: its
// SourceHash equals the batch shape (query, author, "", "") for some current
// author form (CurrentAuthorForms, plus the stripped "" hint when a form is a
// placeholder -- see SearchAuthorHint), or it is a pre-2026-09-28 no-author
// row whose search fingerprint proves the live author (cachedQueryMatches). A
// legacy row with no hash never matches.
//
// It is the proof the certainty gate needs before it accepts a candidate
// found by searching a stand-in title (the book's transcribed title): the
// row's identity differs from the book's in the query ONLY. A row fetched for
// another author, or for any other title, does not match and stays
// identity_stale.
func (mfs *Service) CachedQueryMatchesIdentity(entry *MetadataCandidateCache, book *database.Book, liveAuthors []string, query string) bool {
	if entry == nil || book == nil || entry.SourceHash == "" || strings.TrimSpace(query) == "" {
		return false
	}
	return mfs.cachedQueryMatches(entry, book, liveAuthors, CurrentAuthorForms(book, liveAuthors), query)
}

// cachedQueryMatches is the hash comparison behind CachedQueryMatchesIdentity
// and the batch-shape leg of ValidateCachedIdentityForBook. A placeholder
// author form also matches as "": the batch fetch sends (and hashes) no author
// hint for a placeholder author, so without this every such book's row would
// read as identity drift at apply time.
//
// For a book with a real author, a row hashed with no author matches only by
// its search fingerprint. The batch fetch hashed "" for every book until
// 2026-09-28 (GetBookByID leaves Book.Author unhydrated), so the hash alone
// says nothing about the author -- but the fingerprint it stored bound the
// author the search resolved from AuthorID. When that fingerprint equals the
// one a search by the live primary author would record now, the row asked
// exactly the questions a fresh fetch would, and it is the book's. A row with
// no fingerprint, or one fetched before the author changed, does not match.
func (mfs *Service) cachedQueryMatches(entry *MetadataCandidateCache, book *database.Book, liveAuthors, forms []string, query string) bool {
	noAuthor := hashSearchInputs(book.ID, query, "", "", "")
	for _, author := range forms {
		// The batch fetch sends and hashes SearchAuthorHint(author), which
		// cleans a credit ("zzJane Example" -> "Jane Example"); a row written
		// before that cleaning hashed the raw form. Both are the book's
		// current author, so both match.
		if entry.SourceHash == hashSearchInputs(book.ID, query, author, "", "") {
			return true
		}
		if hint := SearchAuthorHint(author); hint != "" && hint != author &&
			entry.SourceHash == hashSearchInputs(book.ID, query, hint, "", "") {
			return true
		}
		// A placeholder credit has always been sent and hashed as no
		// author. A real credit that only cleans to "" ("[XYZ]") is not
		// proof of the author: it proves itself through the fingerprint
		// leg below, which binds the author the search resolved.
		if author != "" && isPlaceholderCredit(author) && entry.SourceHash == noAuthor {
			return true
		}
	}
	if entry.SourceHash != noAuthor || entry.SearchFingerprint == "" || len(liveAuthors) == 0 {
		return false
	}
	// A row fetched by the version "1" ladder for the same inputs vouches
	// for its candidates as well as a current one (legacyFingerprint): the
	// searchInputVersion bump changed which questions are asked, not which
	// book the row's candidates were fetched for.
	return mfs.matchSearchFingerprint(entry.SearchFingerprint, book, query, SearchAuthorHint(liveAuthors[0]), "") != fingerprintStale
}

// BatchSourceHash is the SourceHash the batch candidate fetch writes for a
// row it searched by (query, author hint): the batch shape of
// hashSearchInputs, which the identity checks above compare against. It lets
// a caller outside this package build a row the checks judge exactly as a
// real one.
func BatchSourceHash(bookID, query, authorHint string) string {
	return hashSearchInputs(bookID, query, authorHint, "", "")
}

// CurrentAuthorForms lists every string a cache writer could have recorded as
// book's author, first the Book.Author snapshot, then the live primary author
// and all live authors joined with " & " (the API's author_name), without
// repeats. It is never empty.
//
// The empty form ("no author") is listed only when the book has no author at
// all -- no snapshot and no live author. GetBookByID does not fill
// Book.Author, so an empty snapshot is the normal case, and listing "" for a
// book with a live author let a row hashed with no author prove the author
// half of the identity for ANY author: a row fetched before the author
// changed still matched. (A placeholder live author still matches a
// no-author row through cachedQueryMatches' placeholder leg: the fetch sends
// and hashes no hint for it.)
//
// It exists for the identity checks only: they compare a recorded input with
// the book NOW, and the recorded input came from whichever form its writer
// read. Judging the book by its author (the certainty gate) uses the live
// authors alone.
func CurrentAuthorForms(book *database.Book, liveAuthors []string) []string {
	snapshot := ""
	if book != nil && book.Author != nil {
		snapshot = book.Author.Name
	}
	var forms []string
	if strings.TrimSpace(snapshot) != "" || len(liveAuthors) == 0 {
		forms = append(forms, snapshot)
	}
	add := func(a string) {
		if slices.Contains(forms, a) {
			return
		}
		forms = append(forms, a)
	}
	if len(liveAuthors) > 0 {
		add(liveAuthors[0])
		add(strings.Join(liveAuthors, " & "))
	}
	return forms
}

// ErrNoSourceAnswered is returned by FetchAndCache and FetchAndCacheLimited
// when a search found nothing AND no source's query ladder completed: every
// provider errored, was throttled, or was cancelled. The search core returns a
// nil error in that case, and recording it as an empty answer stamped
// LastEmptyFetchAt = now, so one provider outage or quota exhaustion during a
// forced stale refetch marked the whole backlog as freshly checked for 30 days
// (MetadataCacheTTL) without anyone having been asked anything. Nothing is
// written; the entry stays exactly as it was, stale if it was stale.
var ErrNoSourceAnswered = errors.New("metadata search: no source answered (every provider errored, was throttled or was cancelled)")

// noSourceAnswered reports the ErrNoSourceAnswered case for resp, naming the
// failures so the caller's result row says what happened.
//
// A response WITH provider results is never this case: the candidates came
// from a source that returned them, so dating them now is true even if that
// source's later ladder steps failed. Candidates of the local catalog stage
// (Source == metadata.CatalogSourceName) are not a provider's answer: they
// are there whether or not any provider was reachable, so a search whose
// every provider failed is this case however many catalog candidates it
// holds, and the cached row is left as it was.
//
// When the response names the sources it asked (SourcesAsked), only an
// answered source that was ASKED counts: a source with nothing to be asked
// (Audnexus, asked only by ASIN, for a book with none) is "answered" so the
// batch does not re-ask it forever, but it said nothing about the book, and a
// search whose every asked source errored must still refuse to cache
// "nothing found". A search that asked nobody (a partial re-ask of only
// Audnexus) counts its answered sources as before.
func noSourceAnswered(resp *SearchMetadataResponse) error {
	if resp == nil {
		return nil
	}
	for i := range resp.Results {
		if resp.Results[i].Source != metadata.CatalogSourceName {
			return nil
		}
	}
	asked := make(map[string]bool, len(resp.SourcesAsked))
	for _, n := range resp.SourcesAsked {
		asked[n] = true
	}
	for _, n := range resp.SourcesAnswered {
		if len(asked) == 0 || asked[n] {
			return nil
		}
	}
	if len(resp.SourcesFailed) == 0 {
		return ErrNoSourceAnswered
	}
	names := make([]string, 0, len(resp.SourcesFailed))
	for name := range resp.SourcesFailed {
		names = append(names, name)
	}
	slices.Sort(names)
	parts := make([]string, 0, len(names))
	errs := make([]error, 0, len(names)+1)
	for _, name := range names {
		parts = append(parts, name+": "+resp.SourcesFailed[name])
		if e := resp.sourceErrs[name]; e != nil {
			errs = append(errs, e)
		}
	}
	// The sources' own errors ride along (errors.Join), so a caller can ask
	// errors.Is / errors.As what refused -- a spent daily budget, a throttle
	// hold, a 429 -- instead of parsing this message.
	errs = append([]error{fmt.Errorf("%w: %s", ErrNoSourceAnswered, strings.Join(parts, "; "))}, errs...)
	return &noAnswerError{msg: errs[0].Error(), errs: errs}
}

// noAnswerError is ErrNoSourceAnswered carrying the failed sources' errors.
// Its message is the summary alone (errors.Join would repeat every source's
// error under it).
type noAnswerError struct {
	msg  string
	errs []error
}

func (e *noAnswerError) Error() string   { return e.msg }
func (e *noAnswerError) Unwrap() []error { return e.errs }

// FetchAndCache runs the existing search pipeline, writes top-N to
// the cache (always replaces), and returns the resulting entry.
//
// This is the "manual = invalidate" path — every call overwrites
// whatever was there. Use GetCachedCandidates for cache-respecting
// reads.
func (mfs *Service) FetchAndCache(ctx context.Context, bookID, query, author, narrator, series string, opts SearchOptions) (*MetadataCandidateCache, error) {
	if mfs == nil {
		return nil, fmt.Errorf("FetchAndCache: nil Service")
	}
	hashQuery, hashAuthor := query, author
	if query == "" && author == "" && narrator == "" && series == "" {
		hashQuery, hashAuthor = mfs.plainFetchIdentity(bookID, &opts)
	}
	resp, err := mfs.SearchMetadataForBookWithOptions(bookID, query, author, narrator, series, opts)
	if err != nil {
		return nil, err
	}
	if err := noSourceAnswered(resp); err != nil {
		return nil, err
	}
	entry := mfs.cacheSearchResponse(bookID, hashQuery, hashAuthor, narrator, series, resp)
	// The search dialog's plain fetch is this method's caller, and no op wraps
	// it: so what it learned about the chain's sources is recorded here -- a
	// source that failed owes the row an answer (the fetch op re-asks it on its
	// backoff), one that answered does not -- or the dialog would write a row
	// that forgets a debt the op had recorded. A dialog refresh (BypassFetchCache)
	// is an owner retry: it restarts a spent schedule (OwedUpdate.Reset). A
	// failed record leaves the row as it was and is not the owner's error.
	if oerr := mfs.recordSearchOwed(entry, resp, opts.BypassFetchCache); oerr != nil {
		cachePreloadLog.Warn("owed sources not recorded: book_id=%s err=%v", logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(oerr.Error()))
	}
	return entry, nil
}

// plainFetchIdentity is the title and author a search with nothing typed
// stands for: the inputs the batch fetch would hash for the book. Its row then
// passes the apply's identity check, and is the same row to a later batch fetch.
// It also makes the write carry the book's row when that is the book's as it is
// now, so an answer with no results does not wipe candidates hashed another way.
// Read before the search: a title edited meanwhile leaves the row stale, not
// vouched for. A book that cannot be read, or has no title, records no inputs.
func (mfs *Service) plainFetchIdentity(bookID string, opts *SearchOptions) (title, author string) {
	if mfs.db == nil {
		return "", ""
	}
	book, err := mfs.db.GetBookByID(bookID)
	if err != nil || book == nil || strings.TrimSpace(book.Title) == "" {
		return "", ""
	}
	live, err := database.LiveBookAuthorNames(mfs.db, book)
	if err != nil {
		return "", ""
	}
	if row := mfs.VouchedCachedRow(book, book.Title); row != nil && !row.Stale {
		opts.CarryFrom(row)
	}
	return book.Title, firstAuthorHint(live)
}

// FetchAndCacheLimited is FetchAndCache for batch callers that must throttle
// ACTUAL outbound requests: the limiter is threaded into the search core so each
// live source call (not each book) acquires a token, and ctx is propagated so a
// batch cancel aborts in-flight requests. Cache hits consume no tokens. A nil
// limiter behaves exactly like FetchAndCache.
func (mfs *Service) FetchAndCacheLimited(ctx context.Context, limiter *rate.Limiter, bookID, query, author, narrator, series string, opts SearchOptions) (*MetadataCandidateCache, error) {
	entry, _, err := mfs.FetchAndCacheWithResponse(ctx, limiter, bookID, query, author, narrator, series, opts)
	return entry, err
}

// FetchAndCacheWithResponse is FetchAndCacheLimited that also returns the
// search's response, for a caller that must know which sources failed
// (SourcesFailed, SourceErrors) even when the search wrote a row: the batch
// candidate fetch refuses its provider fallback when a title-searching
// source of the chain failed. When no source answered, the error is
// returned WITH the response (and no row is written).
func (mfs *Service) FetchAndCacheWithResponse(ctx context.Context, limiter *rate.Limiter, bookID, query, author, narrator, series string, opts SearchOptions) (*MetadataCandidateCache, *SearchMetadataResponse, error) {
	if mfs == nil {
		return nil, nil, fmt.Errorf("FetchAndCacheLimited: nil Service")
	}
	resp, err := mfs.searchMetadataForBook(ctx, limiter, bookID, query, author, narrator, series, opts)
	if err != nil {
		return nil, nil, err
	}
	if err := noSourceAnswered(resp); err != nil {
		return nil, resp, err
	}
	// A ladder rung writes the row under the PRIMARY question's identity
	// (SearchOptions.RowQuery); every other search under its own.
	hashQuery, hashAuthor := query, author
	if strings.TrimSpace(opts.RowQuery) != "" {
		hashQuery, hashAuthor = opts.RowQuery, opts.RowAuthor
	}
	return mfs.cacheSearchResponse(bookID, hashQuery, hashAuthor, narrator, series, resp), resp, nil
}

// cacheSearchResponse writes the top-N candidates from a search response to the
// candidate cache and returns the resulting entry. Shared by FetchAndCache and
// FetchAndCacheLimited so both persist results identically.
//
// A search that comes back EMPTY does not erase candidates an earlier search
// found. This write was unconditional until 2026-09-08 — the doc comment here
// said "always replaces" — so a single empty provider response overwrote a good
// entry with `Candidates: []` and a fresh FetchedAt. That silently moved a book
// out of the review queue and into the "unreviewable" bucket, and because a
// book's review verdict is stored separately from its candidates, the verdict
// outlived the evidence it was based on. Production on 2026-09-08 held 212 books
// carrying a matched/no_match/audio_confirmed verdict with zero candidates to
// justify it, and 8,714 zero-candidate entries stamped "fresh" — an empty
// refetch marks itself current on the way past.
//
// Dropping candidates because the book changed underneath us is a real need, but
// it is not this function's job: the store marks the row Stale when a write
// changes the book's title or author (database candidateSearchIdentityChanged;
// the apply gate then refuses its candidates and the batch fetch refetches
// it), and InvalidateCachedCandidates deletes it for the undo and revert paths.
// A Stale row is not wiped by an empty refetch either: carryStaleCandidates
// keeps its candidates, still Stale.
//
// SourceHash is the discriminator, and this is its first non-diagnostic use.
// Same inputs + zero results means the providers had nothing to say this time
// and the stored candidates are still the best answer anyone has, so they stay
// and only LastEmptyFetchAt moves. Different inputs means the title/author/
// series the candidates answer to no longer exists, so replacing them is right.
//
// Callers must rule out noSourceAnswered first: an empty response nobody
// answered is not a look, and recording it would date the row as checked.
func (mfs *Service) cacheSearchResponse(bookID, query, author, narrator, series string, resp *SearchMetadataResponse) *MetadataCandidateCache {
	// The row's read and write are one step for this book: a merge or a
	// carried attempt read from a row another search replaces meanwhile
	// would write the older row's state back over it. The ranking below is
	// inside that step too: MergeRank reads the owner's rejections when it
	// first ranks (metabatch.MergeRanker), and a rejection's re-rank
	// (RerankCachedCandidates) takes the same lock, so the row is never
	// written in an order computed from rejections older than one a re-rank
	// already applied.
	defer mfs.lockRow(bookID)()

	// A search that REPLACES the row ranks its answer with the caller's
	// MergeRank too, before the top-N cap, as the merge paths below do: the
	// owner-rejected tier goes last and is evicted first. Until 2026-10-10 a
	// plain replace kept the search's order, so a refetch put a candidate
	// the owner had rejected straight back into slot 0, where the review
	// lane and every bulk apply read. Within a tier the search's own order
	// stands (the ranking is the search's business); resp.Results, which
	// callers still hold, is not reordered.
	//
	// The local catalog stage's candidates are not a provider's answer: every
	// decision below (replace, merge, carry a fallback's, preserve on empty)
	// is made on the PROVIDERS' candidates alone, and the catalog's are merged
	// into the row last, ranked after them. Otherwise a search whose providers
	// all answered "nothing" would replace the book's earlier provider
	// candidates with the catalog's and date the row fresh -- the 2026-09-08
	// empty-refetch bug through a side door.
	var providerResults, catalogResults []MetadataCandidate
	for i := range resp.Results {
		if resp.Results[i].Source == metadata.CatalogSourceName {
			catalogResults = append(catalogResults, resp.Results[i])
		} else {
			providerResults = append(providerResults, resp.Results[i])
		}
	}
	marshalRows := func(cands []MetadataCandidate) []json.RawMessage {
		rows := make([]json.RawMessage, 0, len(cands))
		for _, c := range cands {
			b, jerr := json.Marshal(c)
			if jerr != nil {
				// Skip a single corrupt candidate rather than fail.
				continue
			}
			rows = append(rows, b)
		}
		return rows
	}
	candidates := rankCandidatesByTier(providerResults, resp.mergeRank)
	if len(candidates) > metadataCacheTopN {
		candidates = candidates[:metadataCacheTopN]
	}
	raw := marshalRows(candidates)
	catalogRaw := marshalRows(rankCandidatesByTier(catalogResults, resp.mergeRank))

	sourceHash := hashSearchInputs(bookID, query, author, narrator, series)
	entry := &MetadataCandidateCache{
		BookID:            bookID,
		Candidates:        raw,
		FetchedAt:         nowUTC(),
		SourceHash:        sourceHash,
		SearchFingerprint: resp.InputFingerprint,
		// The ASIN these candidates were fetched for (ASINReplaced reads it).
		FetchedForASIN: resp.BookASIN,
	}

	// prev is the row for the same inputs -- or the row the caller read and
	// vouched for under other hashed inputs (SearchOptions.CarryFromSourceHash):
	// its candidates are merged, preserved on an empty answer, or carried
	// exactly as a same-inputs row's are, instead of being replaced.
	var prev, existing *MetadataCandidateCache
	if mfs.db != nil {
		if p, perr := mfs.db.GetMetadataCache(bookID); perr == nil && p != nil {
			existing = p
			if p.SourceHash == sourceHash || (resp.carryFromRow && p.SourceHash == resp.carryFromHash) {
				prev = p
			}
		}
	}
	// Same inputs, the same questions and the same ASIN: the fallback
	// attempts recorded for them still stand, whatever this search found
	// (FallbackAttempts). With another ASIN they say nothing about the book
	// as it is identified now, and are dropped (the fallback asks again).
	// A row with no FetchedForASIN (written before 2026-10-05) counts as
	// fetched for the ASIN the book holds now -- the preserve-on-empty rule
	// below: any replacement since was stamped on the row by the store.
	sameASIN := prev != nil && rowFetchedForASIN(prev, resp.BookASIN)
	sameQuestions := prev != nil && prev.SearchFingerprint != "" && prev.SearchFingerprint == entry.SearchFingerprint
	if sameQuestions && sameASIN {
		entry.FallbackAttempts = prev.FallbackAttempts
	}
	// The debt a row owes a chain source (OwedSources) belongs to the book's
	// QUESTIONS and ASIN, not to the hashed hints of whichever caller wrote the
	// row: the search dialog's plain fetch hashes no inputs and a batch fetch
	// hashes the query, yet both ask the same questions. So it is carried from
	// the book's existing row whenever the fingerprints and the ASIN match,
	// whatever hash that row carries, or the owner opening the dialog would
	// silently forgive Audnexus and park the book again. A source this search
	// asked and heard from no longer owes its answer; the others still do. With
	// other questions or another ASIN the debt is another one and is dropped
	// (the batch fetch asks everything again), and so is the debt of a row past
	// its TTL: a source that fails in the refetch of one starts its schedule
	// afresh (OwedSource.Exhausted).
	if ex := existing; ex != nil && len(ex.OwedSources) > 0 && ex.SearchFingerprint != "" &&
		ex.SearchFingerprint == entry.SearchFingerprint && rowFetchedForASIN(ex, resp.BookASIN) &&
		nowUTC().Sub(ex.FetchedAt) < database.MetadataCacheTTL {
		entry.OwedSources = owedAfterSearch(ex.OwedSources, resp)
		if resp.ladderRung {
			// A later ladder rung asked another question: a source it heard
			// from has not answered the primary one it owes.
			entry.OwedSources = ex.OwedSources
		}
	}
	// carriedPrev: this write kept every candidate prev held (a merge, or an
	// empty answer that preserved them). Any other write over a row with
	// candidates REPLACED them, the ones the later rungs found included, so
	// the rung stamps vouching for those candidates go with them
	// (rungAttemptsAfter below) and the ladder asks those rungs again.
	carriedPrev := false

	switch {
	case len(raw) > 0 && resp.mergeCached && sameASIN && len(prev.Candidates) > 0 && !prev.Stale:
		// Merge (SearchOptions.MergeWithCached): an answer with results is
		// added to the candidates the row holds for the same inputs and ASIN
		// instead of replacing them. The earlier candidates are carried by
		// the preserve-on-empty rules: a row not stamped by this search
		// version is filtered by this search's position rules first
		// (carryFilter), so a sibling filterLegacyCandidates drops never
		// comes back. Carried candidates that answered OTHER questions (a
		// legacy, prior-rule or unstamped row) keep the row's FetchedAt --
		// they are not this search's fresh answer -- and a legacy row keeps
		// its fingerprint, so the readers go on filtering it. Ranked usable
		// first (MergeRank), then by score.
		carried, legacy := carryCandidates(prev, resp)
		if resp.catalogAnswered {
			// The stage's fresh answer replaces the stored catalog rows
			// below; they must not take a place in this merge's top-N meanwhile
			// (a ranker that puts a provider tier after review-only rows would
			// see them evict provider rows).
			carried = withoutCatalogRows(carried)
		}
		if resp.ladderRung && sameQuestions {
			raw = keepBetterReadings(raw, carried)
		}
		entry.Candidates = mergeCandidateRows(raw, carried, resp.mergeRank)
		carriedPrev = true
		if len(carried) > 0 && !sameQuestions {
			entry.FetchedAt = prev.FetchedAt
			if legacy {
				entry.SearchFingerprint = prev.SearchFingerprint
			}
		}
		if sameQuestions {
			entry.EmptyAnswers = mergeEmptyAnswers(prev.EmptyAnswers, nil, nowUTC())
		}
	case len(raw) > 0 && len(entry.FallbackAttempts) > 0 && len(prev.Candidates) > 0 && !prev.Stale:
		// A search of the chain that REPLACES the row (a forced or stale
		// refetch) keeps the candidates a fallback provider found for the
		// same questions and ASIN: the fallback asked that provider only
		// because the chain had nothing usable, and the carried attempt says
		// it answered -- dropping its candidates here while keeping that
		// attempt would leave the book without them until the attempt aged
		// out. Only providers this search did not ask are kept from the old
		// row; one it asked answered afresh.
		entry.Candidates = mergeCandidateRows(raw, candidatesFromSources(prev.Candidates,
			fallbackAnswered(entry.FallbackAttempts, resp.SourcesTried)), resp.mergeRank)
	}

	// A source this search could not ask or hear from (resp.SourcesFailed)
	// says nothing about the candidates the row already holds from it for the
	// same questions and ASIN: a refetch whose other sources answered must not
	// replace them (the forced refetch while Audnexus was failing used to drop
	// the book's own-ASIN candidate and leave only the others'). They are
	// carried, ranked with the new answer like every other merge, so a
	// review-only candidate from a fallback provider still ranks after them.
	if len(raw) > 0 && sameQuestions && sameASIN && len(resp.SourcesFailed) > 0 && len(prev.Candidates) > 0 && !prev.Stale {
		failed := make(map[string]bool, len(resp.SourcesFailed))
		for name := range resp.SourcesFailed {
			failed[name] = true
		}
		if kept := candidatesFromSources(prev.Candidates, failed); len(kept) > 0 {
			entry.Candidates = mergeCandidateRows(entry.Candidates, kept, resp.mergeRank)
		}
	}

	// Preserve-on-empty. A search WITH results always replaces, exactly as
	// before, and leaves LastEmptyFetchAt nil -- the invariant is "the last time
	// a search for these inputs came back with nothing", so a search that found
	// something clears it rather than carrying a stale one forward.
	staleCarried := false // entry holds a Stale row's candidates kept across a retitle
	if len(raw) == 0 {
		now := nowUTC()
		entry.LastEmptyFetchAt = &now
		entry.EmptyAnswers = emptyAnswers(resp, now)
		{
			// A Stale row (the store marks a retitled or re-credited book's
			// row Stale and keeps it) is the stored row of the book's OLD
			// identity: its candidates answer that title. An empty answer for
			// the new one says nothing against them, and replacing the row
			// with `Candidates: []` lost them (until 2026-11-29). They are
			// carried and stay Stale, so every gate still refuses them
			// (carryStaleCandidates). Two shapes reach here: the row has
			// another hash (prev is nil), or it already carries this
			// search's hash because an earlier empty answer stamped it.
			var staleSrc *MetadataCandidateCache
			switch {
			case prev != nil && prev.Stale:
				staleSrc = prev
			case prev == nil && existing != nil && existing.Stale:
				staleSrc = existing
			}
			// A catalog answer for the book as it is now (catalogRaw) is an
			// answer, not an empty one: nothing of the old title is carried
			// into it, and its rows carry no stamp of the old row's.
			staleKept := staleSrc != nil && len(staleSrc.Candidates) > 0 && len(catalogRaw) == 0
			if staleKept {
				carryStaleCandidates(entry, staleSrc)
				staleCarried = true
			}
			if prev != nil {
				if len(prev.Candidates) > 0 && !prev.Stale {
					carried, legacy := carryCandidates(prev, resp)
					if len(carried) > 0 {
						entry.Candidates = carried
						carriedPrev = true
						// The carried candidates were fetched for the
						// earlier row's ASIN, not this search's. A row with
						// none recorded (written before 2026-10-05) takes
						// this search's: any replacement since was stamped
						// on the row by the store, so an unstamped row was
						// last vouched for the ASIN the book holds now.
						if prev.FetchedForASIN != "" {
							entry.FetchedForASIN = prev.FetchedForASIN
						}
						// NOT bumped: FetchedAt dates the CANDIDATES, and these are
						// the ones the previous search returned. Moving it would
						// relabel month-old candidates as freshly fetched.
						entry.FetchedAt = prev.FetchedAt
						// Nor re-stamped: stamping the current fingerprint would
						// pass legacy candidates off as this version's answers.
						if legacy {
							entry.SearchFingerprint = prev.SearchFingerprint
						}
					}
				}
				// Same questions (fingerprint): a source that answered "nothing"
				// earlier and was not asked, or could not be asked, this time still
				// answered "nothing" -- keep its answer with ITS timestamp, so each
				// answer ages on its own. A different fingerprint means different
				// questions, and the old answers say nothing about them.
				if prev.SearchFingerprint != "" && prev.SearchFingerprint == entry.SearchFingerprint {
					entry.EmptyAnswers = mergeEmptyAnswers(prev.EmptyAnswers, entry.EmptyAnswers, now)
				}
			}
		}
	}

	// The catalog's candidates join last: after the providers' (and the ones
	// carried), deduplicated, ranked with review-only candidates after usable
	// ones and capped. They never move FetchedAt, which dates the providers'
	// answer, and never clear LastEmptyFetchAt.
	// A stage that answered replaces the stored catalog rows even with nothing
	// found (the catalog no longer has them); one that was not asked, or
	// failed, says nothing about them and they stay.
	if len(catalogRaw) > 0 || resp.catalogAnswered {
		entry.Candidates = joinCatalogRows(entry.Candidates, catalogRaw, resp.mergeRank)
	}
	if staleCarried && len(entry.Candidates) == 0 {
		// The catalog answered with nothing and removed the only rows there
		// were: nothing is kept, so nothing is Stale.
		entry.Stale, entry.StaleQuestionFP = false, ""
		staleCarried = false
	}

	if resp.ladderRung {
		// A later ladder rung's answer is not the primary question's: the
		// row's dates and per-source empty answers stay the primary's
		// (SearchOptions.LadderRung). Its empty Audible answer would
		// otherwise settle the primary as known-empty for Audible -- even
		// when Audible FAILED the primary -- and re-date candidates the
		// primary found weeks ago as fresh. With no row of the primary's
		// to keep them from, it records none.
		entry.EmptyAnswers, entry.LastEmptyFetchAt = nil, nil
		if prev != nil {
			entry.EmptyAnswers, entry.LastEmptyFetchAt = prev.EmptyAnswers, prev.LastEmptyFetchAt
			if len(prev.Candidates) > 0 {
				entry.FetchedAt = prev.FetchedAt
			}
		}
	}
	// A rung is answered only when every chain source it asked answered: a
	// stamp is what lets the ladder skip the rung and Google Books spend its
	// shared budget (ladderRungsDone), so a rung Audible failed (a 5xx, a
	// throttle hold, a timeout) stays unstamped and is asked again.
	stamp := resp.standIn
	if len(resp.SourcesFailed) > 0 {
		stamp = ""
	}
	stampsFrom := existing
	// A Stale row's kept candidates vouch for nothing, and the stamps are the
	// book's own as it is now (the fingerprint test in rungAttemptsAfter), so
	// they stay: dropping them here left each stand-in's write with only its
	// own stamp, and the ladder of such a book was never finished.
	if existing != nil && len(existing.Candidates) > 0 && !carriedPrev && !staleCarried {
		stampsFrom = nil
	}
	entry.RungAttempts = rungAttemptsAfter(stampsFrom, entry.SearchFingerprint, stamp, resp.standInQuery, nowUTC())
	entry.RungOwed = rungOwedAfter(stampsFrom, entry.SearchFingerprint, stamp)

	if mfs.db != nil {
		if err := mfs.db.PutMetadataCache(entry); err != nil {
			// Cache failure should not break the user's fetch; log and
			// continue (callers can still consume the in-memory entry).
			slog.Warn("metafetch FetchAndCache write", "id", logger.SanitizeLogValue(bookID), "error", logger.SanitizeLogValue(err.Error()))
			return staleAnswerView(entry, staleCarried)
		}
	}
	return staleAnswerView(entry, staleCarried)
}

// staleAnswerView is what a caller of the search sees as ITS answer. The
// stored row keeps the candidates carried across a retitle (so the review list
// can show them), but the search found nothing for the book as it is now, and
// a caller that turns the returned entry's candidates into a result (the batch
// op's "matched" row) must not present the old title's candidate as that
// answer. The view shares everything but the candidate list.
func staleAnswerView(entry *MetadataCandidateCache, staleCarried bool) *MetadataCandidateCache {
	if !staleCarried {
		return entry
	}
	view := *entry
	view.Candidates = nil
	return &view
}

// carryStaleCandidates makes entry (a new row an answer of nothing is about to
// write) keep the candidates of src, a row the store marked Stale because the
// book was retitled or re-credited after they were fetched. They are kept, not
// dropped: the review list can still show them, and an empty refetch of the
// NEW title says nothing against a record found for the old one (this write
// replaced the row with `Candidates: []` until 2026-11-29, which lost them).
//
// They stay Stale (and keep StaleQuestionFP, the OLDEST question, and the
// FetchedForASIN stamp): every apply gate refuses a Stale row's candidates
// (CandidateIdentityStale), so nothing is auto-applied against a title they
// were not fetched for. entry keeps the NEW hash, fingerprint and empty answers,
// which is what lets CachedBatchVerdict settle the refetch as known-empty
// instead of asking every provider again on every run. FetchedAt stays the
// candidates' own date, never relabelled as a fresh look.
//
// The candidates are carried as stored: the position filter (carryCandidates)
// judges a candidate against the book's current title, which is not the
// question these answered, and a Stale row is never applied anyway. Only a
// search WITH results replaces the row and clears Stale, as it always did.
func carryStaleCandidates(entry, src *MetadataCandidateCache) {
	entry.Candidates = src.Candidates
	entry.FetchedAt = src.FetchedAt
	if src.FetchedForASIN != "" {
		entry.FetchedForASIN = src.FetchedForASIN
	}
	entry.Stale = true
	entry.StaleQuestionFP = src.StaleQuestionFP
	if entry.StaleQuestionFP == "" {
		entry.StaleQuestionFP = src.SearchFingerprint
	}
}

// carryCandidates returns the candidates of prev (the row for the same
// inputs) a new write may carry: candidates an earlier search version cached
// answered ITS questions, unfiltered by this version's position rules, so a
// sibling it pooled is dropped here (strongCriteria.filterCarried), with the
// same criteria this search used. Any row not stamped by this version is
// filtered, not only one whose legacy fingerprint matches
// (filterLegacyCandidates says why). legacy reports a prev whose fingerprint
// is this search's legacy one: the write keeps that fingerprint.
func carryCandidates(prev *MetadataCandidateCache, resp *SearchMetadataResponse) (carried []json.RawMessage, legacy bool) {
	carried = prev.Candidates
	legacy = resp.LegacyFingerprint != "" && prev.SearchFingerprint == resp.LegacyFingerprint
	if !isCurrentFingerprint(prev.SearchFingerprint) && resp.carryFilter != nil {
		carried = resp.carryFilter(carried)
	}
	return carried, legacy
}

// cacheRowLocks serializes the read-modify-write of one book's candidate
// cache row (cacheSearchResponse, RecordFallbackAttempt,
// ClearDeferredFallbackAttempts), striped by book id: a merge or an attempt
// stamp must not undo a concurrent write for the same book (the search
// dialog's fetch racing the batch op). Process-wide, not per Service: every
// Service in the process writes the same store (organize builds its own).
var cacheRowLocks [64]sync.Mutex

// lockRow locks bookID's candidate-cache row stripe and returns the unlock.
func (mfs *Service) lockRow(bookID string) func() {
	h := fnv.New32a()
	_, _ = h.Write([]byte(bookID))
	m := &cacheRowLocks[h.Sum32()%uint32(len(cacheRowLocks))]
	m.Lock()
	return m.Unlock
}

// keepBetterReadings returns fresh less the records cached holds with a better
// score, so a later stand-in question that finds the same record
// with a lower score does not replace the better one. A cached reading marked
// TranscriptDisagrees never beats a fresh one that is not. Between a reading
// found by one of the book's names and one found by its series
// (SearchQuerySourceSeriesVolume), the name's is kept when its score could be
// applied: the series one is review-only and would take that match away. Below
// that the series one is kept: a folder named after the series finds the same
// record, but scores it on a title that never matches.
func keepBetterReadings(fresh, cached []json.RawMessage) []json.RawMessage {
	held := map[string]MetadataCandidate{}
	for _, r := range cached {
		var c MetadataCandidate
		if json.Unmarshal(r, &c) == nil {
			held[candidateRowKey(c)] = c
		}
	}
	kept := make([]json.RawMessage, 0, len(fresh))
	for _, r := range fresh {
		var f MetadataCandidate
		if json.Unmarshal(r, &f) == nil {
			c, ok := held[candidateRowKey(f)]
			bySeries := f.SearchQuerySource == SearchQuerySourceSeriesVolume
			switch heldBySeries := c.SearchQuerySource == SearchQuerySourceSeriesVolume; {
			case !ok:
			case bySeries && !heldBySeries:
				if c.Score >= LeastAppliableScore {
					continue
				}
			case heldBySeries && !bySeries:
				if f.Score < LeastAppliableScore {
					continue
				}
			case c.Score > f.Score && (f.TranscriptDisagrees || !c.TranscriptDisagrees):
				continue
			}
		}
		kept = append(kept, r)
	}
	return kept
}

// candidateRowKey identifies one record of one source on a row.
func candidateRowKey(c MetadataCandidate) string {
	return strings.ToLower(c.Source + "|" + c.Title + "|" + strings.TrimSpace(c.ASIN))
}

// mergeCandidateRows is the union of fresh and cached candidate rows,
// deduplicated (the same source, title and ASIN keep the fresh row), ranked
// by rank (lower first; SearchOptions.MergeRank; nil = reviewOnlyLastRank),
// then by score, and capped at metadataCacheTopN. A row that does not decode is kept
// after the ranked ones, as cacheSearchResponse's other paths keep it.
//
// The cap evicts from the bottom: undecodable rows first, then the
// worst-ranked, lowest-scoring candidates. With metabatch.MergeRanker that is
// owner-rejected candidates first, then refused-but-reviewable ones (below
// the floor, asin_conflict) by lowest score; a usable candidate is evicted
// only when the union holds more than metadataCacheTopN better-or-equal ones.
// Nothing here guarantees the chain's candidates all survive a merge.
func mergeCandidateRows(fresh, cached []json.RawMessage, rank func(MetadataCandidate) int) []json.RawMessage {
	if rank == nil {
		rank = reviewOnlyLastRank
	}
	var union []json.RawMessage
	seen := map[string]bool{}
	for _, list := range [][]json.RawMessage{fresh, cached} {
		for _, r := range list {
			var c MetadataCandidate
			if err := json.Unmarshal(r, &c); err == nil {
				key := candidateRowKey(c)
				if seen[key] {
					continue
				}
				seen[key] = true
			}
			union = append(union, r)
		}
	}
	out := rankCandidateRows(union, rank)
	if len(out) > metadataCacheTopN {
		out = out[:metadataCacheTopN]
	}
	return out
}

// withoutCatalogRows is rows less the local catalog stage's candidates.
func withoutCatalogRows(rows []json.RawMessage) []json.RawMessage {
	out := make([]json.RawMessage, 0, len(rows))
	for _, r := range rows {
		var c MetadataCandidate
		if err := json.Unmarshal(r, &c); err == nil && c.Source == metadata.CatalogSourceName {
			continue
		}
		out = append(out, r)
	}
	return out
}

// joinCatalogRows adds the local catalog stage's fresh candidates to a row
// that already holds the providers' (and any carried ones). It is NOT
// mergeCandidateRows, and it does not sort: the existing rows stay exactly as
// they are, in the order whoever wrote them gave them (a previous ranker's, the
// search's own-ASIN-first order, a tier-stable order). Re-ranking them here
// would let a catalog answer move slot 0, which the review lane shows and every
// bulk apply reads. Each catalog row is inserted after the last existing row
// whose rank is at or below its own (rank decides only where the catalog's go:
// behind the usable rows, with review-only ones at the back), and the catalog
// rows keep their own order among themselves.
//
// The existing rows' catalog copies are dropped first: they are older readings
// of the same entries, and on a Source|Title|ASIN collision their ManualOnly
// tag, stage and score must not beat the fresh ones. With no fresh rows that
// leaves the row without any (the stage asked and the catalog had nothing).
// A row that does not decode has no rank and is passed over when looking for
// the insertion point.
func joinCatalogRows(existing, catalogRaw []json.RawMessage, rank func(MetadataCandidate) int) []json.RawMessage {
	if rank == nil {
		rank = reviewOnlyLastRank
	}
	type row struct {
		raw     json.RawMessage
		rank    int
		decoded bool
	}
	out := make([]row, 0, len(existing)) // append grows it for the catalog rows; no summed size to overflow
	seen := map[string]bool{}
	key := candidateRowKey
	for _, r := range existing {
		var c MetadataCandidate
		if err := json.Unmarshal(r, &c); err != nil {
			out = append(out, row{raw: r})
			continue
		}
		if c.Source == metadata.CatalogSourceName {
			continue
		}
		seen[key(c)] = true
		out = append(out, row{raw: r, rank: rank(c), decoded: true})
	}
	for _, r := range catalogRaw {
		var c MetadataCandidate
		if err := json.Unmarshal(r, &c); err != nil {
			continue // a fresh row that does not decode is not worth a slot
		}
		if seen[key(c)] {
			continue
		}
		seen[key(c)] = true
		cr := rank(c)
		at := 0
		for i, o := range slices.Backward(out) {
			if o.decoded && o.rank <= cr {
				at = i + 1
				break
			}
		}
		out = slices.Insert(out, at, row{raw: r, rank: cr, decoded: true})
	}
	if len(out) > metadataCacheTopN {
		out = out[:metadataCacheTopN]
	}
	res := make([]json.RawMessage, len(out))
	for i, r := range out {
		res[i] = r.raw
	}
	return res
}

// rankCandidateRows orders rows by rank (lower first), then by score, with a
// row that does not decode kept after the ranked ones in its own order. It
// drops nothing: mergeCandidateRows dedups and caps around it, and
// RerankCachedCandidates re-orders a stored row with it alone.
func rankCandidateRows(rows []json.RawMessage, rank func(MetadataCandidate) int) []json.RawMessage {
	type ranked struct {
		raw   json.RawMessage
		score float64
		rank  int
	}
	var decoded []ranked
	var undecoded []json.RawMessage
	for _, r := range rows {
		var c MetadataCandidate
		if err := json.Unmarshal(r, &c); err != nil {
			undecoded = append(undecoded, r)
			continue
		}
		decoded = append(decoded, ranked{raw: r, score: c.Score, rank: rank(c)})
	}
	slices.SortStableFunc(decoded, func(a, b ranked) int {
		switch {
		case a.rank != b.rank:
			return cmp.Compare(a.rank, b.rank)
		case a.score > b.score:
			return -1
		case a.score < b.score:
			return 1
		}
		return 0
	})
	out := make([]json.RawMessage, 0, len(rows))
	for _, r := range decoded {
		out = append(out, r.raw)
	}
	return append(out, undecoded...)
}

// rankCandidatesByTier is a copy of cands stably ordered by rank alone
// (cacheSearchResponse's plain replace). A nil rank is reviewOnlyLastRank, as
// in the merge paths: a caller with no ranker (the search dialog, a
// single-book fetch) must not store a review-only candidate -- Open Library,
// Google Books, the local catalog -- in slot 0 ahead of a provider's, where
// the review lane and every bulk apply read.
func rankCandidatesByTier(cands []MetadataCandidate, rank func(MetadataCandidate) int) []MetadataCandidate {
	if rank == nil {
		rank = reviewOnlyLastRank
	}
	if len(cands) < 2 {
		return cands
	}
	tiers := make([]int, len(cands))
	idx := make([]int, len(cands))
	for i := range cands {
		tiers[i] = rank(cands[i])
		idx[i] = i
	}
	slices.SortStableFunc(idx, func(a, b int) int { return cmp.Compare(tiers[a], tiers[b]) })
	out := make([]MetadataCandidate, len(cands))
	for i, j := range idx {
		out[i] = cands[j]
	}
	return out
}

// reviewOnlyLastRank is mergeCandidateRows' rank when the caller passed none
// (SearchOptions.MergeRank nil): a review-only candidate (Open Library,
// Google Books; IsReviewOnlyCandidateSource) after every other, score
// ordering each tier. Only the batch fetch passes a ranker; every other
// refetch of a row that carries a fallback provider's candidates (the
// search dialog, the stale refetch, the lost-candidates fixer, a single-book
// fetch) reached the merge with none, and ranking by score alone let a
// higher-scoring Google Books candidate take slot 0 over a usable Audible
// one -- and bulk apply, which reads slot 0, then refused the book as
// review-only instead of applying the chain's answer.
func reviewOnlyLastRank(c MetadataCandidate) int {
	if IsReviewOnlyCandidateSource(c.Source) {
		return 1
	}
	return 0
}

// fallbackAnswered is the sources with a settled fallback attempt that a
// search which tried tried did not ask.
func fallbackAnswered(attempts map[string]database.FallbackAttempt, tried []string) map[string]bool {
	out := map[string]bool{}
	for name, a := range attempts {
		if a.Settled && !slices.Contains(tried, name) {
			out[name] = true
		}
	}
	return out
}

// candidatesFromSources returns the rows of cands whose Source is in sources.
func candidatesFromSources(cands []json.RawMessage, sources map[string]bool) []json.RawMessage {
	if len(sources) == 0 {
		return nil
	}
	var out []json.RawMessage
	for _, r := range cands {
		var c MetadataCandidate
		if json.Unmarshal(r, &c) == nil && sources[c.Source] {
			out = append(out, r)
		}
	}
	return out
}

// RecordFallbackAttempt records, on bookID's cache row, an attempt of the
// batch candidate fetch's provider fallback to ask source (a display name)
// -- see MetadataCandidateCache.FallbackAttempts. Only a row for the same
// inputs (sourceHash) and questions (fingerprint) is touched; with no such
// row there is nothing to attach the attempt to (a book with no row is
// selected as never fetched anyway).
func (mfs *Service) RecordFallbackAttempt(bookID, sourceHash, fingerprint, source string, at database.FallbackAttempt) error {
	if mfs == nil || mfs.db == nil {
		return nil
	}
	defer mfs.lockRow(bookID)()
	entry, err := mfs.db.GetMetadataCache(bookID)
	if err != nil {
		return fmt.Errorf("read cache row for %s: %w", bookID, err)
	}
	if entry == nil || entry.SourceHash != sourceHash || entry.SearchFingerprint != fingerprint {
		return nil
	}
	next := make(map[string]database.FallbackAttempt, len(entry.FallbackAttempts)+1)
	maps.Copy(next, entry.FallbackAttempts)
	next[source] = at
	entry.FallbackAttempts = next
	if err := mfs.db.PutMetadataCache(entry); err != nil {
		return fmt.Errorf("write fallback attempt for %s: %w", bookID, err)
	}
	return nil
}

// OwedUpdate is what one chain search (the sources of the batch fetch's
// primary pass, not the fallback providers) learned about the sources it
// asked, for RecordChainOwed.
type OwedUpdate struct {
	// Failed maps a source (display name) that could not be asked or heard
	// from to why (a metadata.Cause* word).
	Failed map[string]string
	// Answered names the sources that answered, with candidates or with
	// nothing: they no longer owe the row an answer.
	Answered []string
	// Reset marks an explicit retry (a forced refetch): a source in Failed that
	// was already owed restarts its schedule at the first ask (Attempts 1, Since
	// now) instead of taking one more step on a spent one.
	Reset bool
	// Seen is the LastAttempt each owed source had on the row the caller read
	// when it decided to ask (the zero time for a source that was not owed
	// then). When it is non-nil, a failed source is charged only if the row
	// still says that under the row lock: another op that asked the same book
	// in the same window already charged it, and one window is one ask. nil
	// charges unconditionally (a caller that did not read the row first).
	Seen map[string]time.Time
	// ASIN is the ASIN the search was run for (SearchMetadataResponse.BookASIN).
	// RecordChainOwed uses it to decide whether a row another writer left is
	// still the row this search was about (see RecordChainOwed).
	ASIN string
}

// AnsweredSources returns the sources of resp that were asked and answered:
// the ones that no longer owe the row an answer (OwedUpdate.Answered). A
// source with nothing to be asked (Audnexus for a book with no ASIN) is
// "answered" for the per-provider bookkeeping but said nothing about the book,
// so it is counted only when the response does not name what it asked, as
// noSourceAnswered does. A provider the search's direct ASIN lookup heard from
// (SourcesASINAnswered) is answered as well: a full search asks Audnexus no
// other way.
func (r *SearchMetadataResponse) AnsweredSources() []string {
	if r == nil {
		return nil
	}
	asked := make(map[string]bool, len(r.SourcesAsked))
	for _, n := range r.SourcesAsked {
		asked[n] = true
	}
	var out []string
	for _, n := range r.SourcesAnswered {
		if len(asked) == 0 || asked[n] {
			out = append(out, n)
		}
	}
	for _, n := range r.SourcesASINAnswered {
		if _, failed := r.SourcesFailed[n]; !failed && !slices.Contains(out, n) {
			out = append(out, n)
		}
	}
	return out
}

// owedAfterSearch is prev less the sources resp asked and heard from, nil when
// none is left.
func owedAfterSearch(prev map[string]database.OwedSource, resp *SearchMetadataResponse) map[string]database.OwedSource {
	if len(prev) == 0 {
		return nil
	}
	answered := resp.AnsweredSources()
	out := make(map[string]database.OwedSource, len(prev))
	for name, o := range prev {
		if !slices.Contains(answered, name) {
			out[name] = o
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// rowFetchedForASIN reports whether row's candidates were fetched for the ASIN
// the book holds now (bookASIN); a row with no FetchedForASIN (written before
// 2026-10-05) counts as fetched for it.
func rowFetchedForASIN(row *MetadataCandidateCache, bookASIN string) bool {
	return strings.TrimSpace(row.FetchedForASIN) == "" ||
		strings.EqualFold(strings.TrimSpace(row.FetchedForASIN), strings.TrimSpace(bookASIN))
}

// Now is the service's clock (the same one the cache's freshness and the owed
// backoff read), so a caller that decides what is due -- the candidate fetch's
// selection -- agrees with the verdict and the recorder even when a test moves
// it.
func (mfs *Service) Now() time.Time { return nowUTC() }

// owedRowStillTheSame reports whether row, written under another input hash
// than the search that now reports on it (the Search Metadata dialog writes its
// own, and a forced or TTL refetch can), is the row that search's debt belongs
// to. The debt follows the book's questions and ASIN, not the writer's hash, the
// same rule cacheSearchResponse uses to carry it: the row already owes a source,
// was fetched for the ASIN the search used, and is inside the TTL. A failed ask
// is then charged to the row it was selected from, also when the search heard
// from nobody and so wrote no row of its own; otherwise such a book would be
// re-selected every run with its ask count and last attempt never moving.
func owedRowStillTheSame(row *MetadataCandidateCache, asin string, now time.Time) bool {
	return len(row.OwedSources) > 0 && rowFetchedForASIN(row, asin) &&
		now.Sub(row.FetchedAt) < database.MetadataCacheTTL
}

// owedCountsAsAsk reports whether a failure with this cause reached the
// provider and so uses one of the source's OwedMaxAsks asks. A hold (an open
// breaker, a throttle registry entry) sent nothing: it re-dates the backoff but
// does not spend an ask, or one outage would exhaust every book at once.
func owedCountsAsAsk(cause string) bool { return cause != metadata.CauseHeld }

// RecordChainOwed records, on bookID's cache row, the chain sources a search
// could not ask or hear from (o.Failed) as owed -- MetadataCandidateCache.
// OwedSources, with their backoff -- and clears the ones that answered
// (o.Answered). It changes only a row for the same questions (fingerprint)
// written under the same inputs (sourceHash), or under others when the row
// already owes and is the row the debt belongs to (owedRowStillTheSame), and
// writes only when something changed.
//
// It is a second step, after the search's own write, because the search does
// not know which of its sources are the chain's and which a fallback
// provider's (whose deferrals FallbackAttempts keeps), and because a search
// that heard from nobody writes no row at all. Whatever the fallback wrote in
// between carried the owed map across (cacheSearchResponse).
func (mfs *Service) RecordChainOwed(bookID, sourceHash, fingerprint string, o OwedUpdate) (gaveUp []string, err error) {
	if mfs == nil || mfs.db == nil || (len(o.Failed) == 0 && len(o.Answered) == 0) {
		return nil, nil
	}
	defer mfs.lockRow(bookID)()
	entry, err := mfs.db.GetMetadataCache(bookID)
	if err != nil {
		return nil, fmt.Errorf("read cache row for %s: %w", bookID, err)
	}
	if entry == nil || entry.SearchFingerprint != fingerprint {
		return nil, nil
	}
	now := nowUTC()
	if entry.SourceHash != sourceHash && !owedRowStillTheSame(entry, o.ASIN, now) {
		return nil, nil
	}
	next := make(map[string]database.OwedSource, len(entry.OwedSources)+len(o.Failed))
	maps.Copy(next, entry.OwedSources)
	changed := false
	for _, name := range o.Answered {
		if _, ok := next[name]; ok {
			delete(next, name)
			changed = true
		}
	}
	for name, cause := range o.Failed {
		cur, had := next[name]
		if o.Seen != nil && had && !cur.LastAttempt.Equal(o.Seen[name]) {
			// Another writer charged this window while this one was asking. A
			// row that no longer owes the source at all (a refetch past the TTL
			// dropped the debt) is no such charge: this failure is its first.
			continue
		}
		if had && o.Reset {
			cur = database.OwedSource{}
			had = false
		}
		if !had {
			cur.Since = now
		}
		wasSpent := cur.Exhausted()
		if owedCountsAsAsk(cause) && !wasSpent {
			// A spent source is not charged further (a search the scheduler would
			// not have sent, the dialog's, can still ask it): the count stays at
			// the cap, which is what "exhausted" is read from.
			cur.Attempts++
		}
		cur.LastAttempt, cur.Cause = now, cause
		next[name] = cur
		changed = true
		if !wasSpent && cur.Exhausted() {
			gaveUp = append(gaveUp, name)
		}
	}
	slices.Sort(gaveUp)
	if !changed {
		return nil, nil
	}
	if len(next) == 0 {
		next = nil
	}
	entry.OwedSources = next
	if err := mfs.db.PutMetadataCache(entry); err != nil {
		return nil, fmt.Errorf("write owed sources for %s: %w", bookID, err)
	}
	return gaveUp, nil
}

// OwedUpdateOf is what resp (a chain search's response) says about the chain's
// sources, for RecordChainOwed: each source that failed with its cause
// (metadata.FailureCause of its own error, else "other"), and each that was asked
// and answered. Only the chain's own sources (active: the names a re-ask can
// name, ActiveSourceNames) are owed: a failure filed under another label (the
// search's direct ASIN lookup, which enriches a runtime) is no source the verdict
// could re-ask. A nil resp (the search failed before it ran) says nothing.
func OwedUpdateOf(resp *SearchMetadataResponse, active []string) OwedUpdate {
	if resp == nil {
		return OwedUpdate{}
	}
	u := OwedUpdate{Answered: resp.AnsweredSources(), ASIN: resp.BookASIN}
	if len(resp.SourcesFailed) > 0 {
		errs := resp.SourceErrors()
		u.Failed = make(map[string]string, len(resp.SourcesFailed))
		for name := range resp.SourcesFailed {
			if !slices.Contains(active, name) {
				continue
			}
			cause := metadata.FailureCause(errs[name])
			if cause == "" {
				cause = metadata.CauseOther
			}
			u.Failed[name] = cause
		}
	}
	return u
}

// recordSearchOwed records what a search that wrote entry learned about the
// chain's sources onto that row (RecordChainOwed, whose sourceHash is the
// row's own). A nil entry or response says nothing; reset marks an owner retry.
func (mfs *Service) recordSearchOwed(entry *MetadataCandidateCache, resp *SearchMetadataResponse, reset bool) error {
	if mfs == nil || entry == nil || resp == nil {
		return nil
	}
	u := OwedUpdateOf(resp, mfs.ActiveSourceNames())
	u.Reset = reset
	_, err := mfs.RecordChainOwed(entry.BookID, entry.SourceHash, resp.InputFingerprint, u)
	return err
}

// ClearDeferredFallbackAttempts drops the unsettled (deferred) fallback
// attempts from bookID's row for the same inputs and questions: the book has
// a usable candidate now, so it no longer waits on a fallback lookup and the
// review page must not list it as deferred. Settled attempts stay.
func (mfs *Service) ClearDeferredFallbackAttempts(bookID, sourceHash, fingerprint string) error {
	if mfs == nil || mfs.db == nil {
		return nil
	}
	defer mfs.lockRow(bookID)()
	entry, err := mfs.db.GetMetadataCache(bookID)
	if err != nil {
		return fmt.Errorf("read cache row for %s: %w", bookID, err)
	}
	if entry == nil || entry.SourceHash != sourceHash || entry.SearchFingerprint != fingerprint || !entry.FallbackDeferred() {
		return nil
	}
	next := make(map[string]database.FallbackAttempt, len(entry.FallbackAttempts))
	for name, a := range entry.FallbackAttempts {
		if a.Settled {
			next[name] = a
		}
	}
	if len(next) == 0 {
		next = nil
	}
	entry.FallbackAttempts = next
	if err := mfs.db.PutMetadataCache(entry); err != nil {
		return fmt.Errorf("clear deferred fallback attempts for %s: %w", bookID, err)
	}
	return nil
}

// emptyAnswers records, at now, every source in resp that answered: its
// ladder completed without error (SearchMetadataResponse.SourcesAnswered).
// Only meaningful for a response with no results, where every such source
// answered "nothing".
func emptyAnswers(resp *SearchMetadataResponse, now time.Time) map[string]time.Time {
	if resp == nil || len(resp.SourcesAnswered) == 0 {
		return nil
	}
	out := make(map[string]time.Time, len(resp.SourcesAnswered))
	for _, name := range resp.SourcesAnswered {
		out[name] = now
	}
	return out
}

// mergeEmptyAnswers overlays fresh on prev, keeping the newer time per source
// and dropping answers already past MetadataKnownEmptyTTL at now.
func mergeEmptyAnswers(prev, fresh map[string]time.Time, now time.Time) map[string]time.Time {
	out := make(map[string]time.Time, len(prev)+len(fresh))
	for _, m := range []map[string]time.Time{prev, fresh} {
		for name, at := range m {
			if now.Sub(at) >= database.MetadataKnownEmptyTTL {
				continue
			}
			if cur, ok := out[name]; !ok || at.After(cur) {
				out[name] = at
			}
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

// mergeSourceNames returns the sorted, de-duplicated union of a and b, or nil
// when both are empty.
func mergeSourceNames(a, b []string) []string {
	if len(a)+len(b) == 0 {
		return nil
	}
	out := make([]string, 0, len(a)+len(b))
	out = append(out, a...)
	out = append(out, b...)
	slices.Sort(out)
	return slices.Compact(out)
}

// ActiveSourceNames returns the names of the metadata sources a search would
// ask right now (the test override, or the configured chain), sorted.
func (mfs *Service) ActiveSourceNames() []string {
	if mfs == nil {
		return nil
	}
	sources := mfs.overrideSources
	if len(sources) == 0 {
		sources = mfs.BuildSourceChain()
	}
	names := make([]string, 0, len(sources))
	for _, src := range sources {
		names = append(names, src.Name())
	}
	return mergeSourceNames(nil, names)
}

// BatchVerdict is what the candidate cache already knows about a book, as far
// as the batch candidate fetch is concerned.
type BatchVerdict int

const (
	// BatchVerdictNone: the cache cannot answer for the book as it is now
	// (no row, a legacy row, inputs changed, stale candidates, or an empty
	// result some enabled provider has no valid answer for). Ask the
	// providers CachedBatchVerdict names -- all of them when it names none.
	BatchVerdictNone BatchVerdict = iota
	// BatchVerdictFreshCandidates: the row holds candidates fetched for the
	// book's current inputs within MetadataCacheTTL. Serve them.
	BatchVerdictFreshCandidates
	// BatchVerdictKnownEmpty: every currently enabled provider has answered
	// the book's current inputs with nothing within MetadataKnownEmptyTTL.
	// Asking again is the same question to the same providers. Re-opened by
	// an input change (anything in the search fingerprint, including an
	// author rename), a newly enabled provider, an answer ageing past the
	// TTL, or an explicit force.
	BatchVerdictKnownEmpty
)

// VouchedCachedRow returns book's candidate-cache row when it belongs to the
// book as it is now -- the identity half of CachedBatchVerdict, without the
// freshness half: the row's SourceHash passes the same check the apply
// planner uses (ValidateCachedIdentityForBook against the live authors, or
// CachedQueryMatchesIdentity for a stand-in query). It may be hashed from
// other inputs than a search would hash today (the raw author credit before
// 2026-10-06's cleaning, a pre-2026-09-28 no-author row); its SourceHash is
// what the caller passes to SearchOptions.CarryFrom, so a refetch that
// answers nothing keeps its candidates instead of writing an empty row over
// them. Two more row shapes are vouched:
//   - a legacy row with no SourceHash, the way the apply gate accepts it
//     (for carrying only: the batch verdict does not serve it as fresh.
//     ValidateCachedIdentity fails open; the store marks a row Stale when a
//     write changes the book's title or author, and a Stale row is never
//     vouched, so one that is vouched was not left behind by such a change);
//   - a search dialog's plain fetch from before 2026-12-30, hashed with no
//     inputs (noInputsRowMatches), here for a stand-in query too.
//
// nil when there is no row, or it answers another identity (or the authors
// cannot be read: unchecked is not vouched).
func (mfs *Service) VouchedCachedRow(book *database.Book, query string) *MetadataCandidateCache {
	if mfs == nil || mfs.db == nil || book == nil {
		return nil
	}
	entry, err := mfs.db.GetMetadataCache(book.ID)
	if err != nil || entry == nil {
		return nil
	}
	if entry.Stale {
		// Its kept candidates are never vouched for; the empty answer a search
		// of the book as it is now stamped on it is (StaleRowAnswer).
		if len(entry.EmptyAnswers) > 0 && mfs.cachedRowIdentityMatches(entry, book, query) {
			return staleRowView(entry)
		}
		return nil
	}
	if mfs.cachedRowVouched(entry, book, query) || mfs.plainFetchRowVouched(entry, book, query) {
		return entry
	}
	return nil
}

// plainFetchRowVouched is noInputsRowMatches with book's live authors read.
func (mfs *Service) plainFetchRowVouched(entry *MetadataCandidateCache, book *database.Book, query string) bool {
	live, lerr := database.LiveBookAuthorNames(mfs.db, book)
	return lerr == nil && mfs.noInputsRowMatches(entry, book, live, query)
}

// noInputsRowMatches reports whether entry is a plain-fetch row hashed with no
// inputs (the search resolved the book's title and author itself) whose search
// fingerprint, which binds the questions that search asked, equals the one a
// search of book as query would record now: the same proof a pre-2026-09-28
// no-author row gives (cachedQueryMatches).
func (mfs *Service) noInputsRowMatches(entry *MetadataCandidateCache, book *database.Book, liveAuthors []string, query string) bool {
	return entry.SourceHash == hashSearchInputs(book.ID, "", "", "", "") &&
		mfs.matchSearchFingerprint(entry.SearchFingerprint, book, query, firstAuthorHint(liveAuthors), "") != fingerprintStale
}

// cachedRowVouched is the identity check CachedBatchVerdict and
// VouchedCachedRow share. The batch fetch hashes the live primary author
// (fetchCandidateForBook's author hint), so the identity is checked against
// the live authors, the same input the apply planner passes. A read failure
// answers false: the book is re-asked rather than served on an identity
// nobody checked.
//
// A row hashed with the query itself is accepted too
// (CachedQueryMatchesIdentity). For a book with a real title the query IS
// the title, so this changes nothing; for a book whose title is blank or a
// placeholder the batch fetch searches a stand-in (its transcribed title)
// and hashes the row with that, which the book-title check can never match
// -- every run would re-ask every provider for it. The apply planner accepts
// that row the same way, and bulk-applies its candidate only on the
// separate transcribed-title evidence (owner decision 2026-09-28:
// applygate.EvaluateTranscribed).
func (mfs *Service) cachedRowVouched(entry *MetadataCandidateCache, book *database.Book, query string) bool {
	// A row marked Stale answers an identity the book no longer has, whatever
	// its hash and fingerprint still say: nothing vouches for it.
	if entry.Stale {
		return false
	}
	return mfs.cachedRowIdentityMatches(entry, book, query)
}

// cachedRowIdentityMatches is cachedRowVouched without the Stale test: the
// row's hash names the book's live identity. A Stale row that passes it was
// written by an empty refetch of the book as it is now (carryStaleCandidates
// stamps the new hash), not by the fetch its candidates came from.
func (mfs *Service) cachedRowIdentityMatches(entry *MetadataCandidateCache, book *database.Book, query string) bool {
	live, lerr := database.LiveBookAuthorNames(mfs.db, book)
	if lerr != nil {
		return false
	}
	return mfs.ValidateCachedIdentityForBook(entry, book, live) == nil ||
		mfs.CachedQueryMatchesIdentity(entry, book, live, query)
}

// CachedBatchVerdict decides whether the batch candidate fetch may answer
// book (searched as query/author, the hints the fetch passes) from the
// candidate cache without a provider call. It returns the entry it decided
// on, the verdict, and -- for BatchVerdictNone on an empty entry whose
// questions still match -- the providers that lack a valid answer, which are
// the only ones the fetch needs to ask. A nil list means "ask every provider".
//
// The entry is trusted only when BOTH identities hold: the cache's SourceHash
// rule, checked with the book's live authors through the same functions the
// apply planner uses (ValidateCachedIdentityForBook, and
// CachedQueryMatchesIdentity for a stand-in query; a missing hash is never
// trusted), and the search fingerprint, which binds it to the questions
// actually asked (resolved author included). Sharing the check is the point:
// a row served here as fresh is never refetched, so if the apply gate read it
// as identity_stale the book would be stuck until the row expired. An entry with no fingerprint predates
// 2026-09-19; the path that wrote it recorded an empty result even when every
// provider had failed, so it proves nothing and is re-asked in full.
//
// A row that holds fresh candidates is not always BatchVerdictFreshCandidates:
// when a chain source it owes an answer (OwedSources) is due again, the verdict
// is BatchVerdictNone naming that source, so a book whose Audnexus lookup
// failed is not parked on the other sources' candidates for the TTL.
func (mfs *Service) CachedBatchVerdict(book *database.Book, query, author string) (*MetadataCandidateCache, BatchVerdict, []string) {
	if mfs == nil || mfs.db == nil || book == nil {
		return nil, BatchVerdictNone, nil
	}
	entry, err := mfs.db.GetMetadataCache(book.ID)
	if err != nil || entry == nil || entry.SourceHash == "" || entry.SearchFingerprint == "" {
		return entry, BatchVerdictNone, nil
	}
	// The row must answer the book as it is now (cachedRowVouched says how;
	// VouchedCachedRow shares the check).
	if entry.Stale {
		// A Stale row is re-asked in full, with one exception: a search of the
		// book as it is now already answered nothing and only kept the old
		// title's candidates (carryStaleCandidates). It is then judged as the
		// empty row that search would otherwise have written
		// (StaleRowAnswer), so it settles as known-empty, or names the
		// providers still missing, like any other empty row.
		answer := mfs.StaleRowAnswer(entry, book, query, author)
		if answer == nil {
			return entry, BatchVerdictNone, nil
		}
		entry = answer
	} else if !mfs.cachedRowVouched(entry, book, query) {
		return entry, BatchVerdictNone, nil
	}
	// A row from the version "1" ladder for the same inputs keeps its fresh
	// CANDIDATES; a "nothing found" under it answered the old questions, not
	// the fan-out's, so it is re-asked (searchInputVersion).
	fp := mfs.matchSearchFingerprint(entry.SearchFingerprint, book, query, author, "")
	if fp == fingerprintStale || ((fp == fingerprintLegacy || fp == fingerprintPrior) && len(entry.Candidates) == 0) {
		return entry, BatchVerdictNone, nil
	}
	// The book's ASIN was replaced or cleared after these candidates were
	// fetched: the apply gate refuses each of them that does not carry the
	// new ASIN (CandidateIdentityStale), so the row is re-asked rather than
	// served as fresh -- unless the current questions were already asked and
	// came back empty (the row then carries the old candidates under the
	// current fingerprint with a recent LastEmptyFetchAt), which would only
	// repeat that empty search on every run.
	if _, replaced := entry.ASINReplaced(book.ASIN); replaced {
		askedNow := fp == fingerprintCurrent && entry.LastEmptyFetchAt != nil &&
			nowUTC().Sub(*entry.LastEmptyFetchAt) < database.MetadataCacheTTL
		if !askedNow {
			return entry, BatchVerdictNone, nil
		}
	}
	if fp == fingerprintLegacy {
		// Its candidates, filtered by this version's position rules: a row
		// whose every legacy candidate was a sibling has nothing to apply and
		// is re-asked -- only that book, never a mass refetch.
		entry = mfs.filterLegacyCandidates(entry, book, query, author)
		if len(entry.Candidates) == 0 {
			return entry, BatchVerdictNone, nil
		}
	}
	now := nowUTC()
	if len(entry.Candidates) > 0 {
		// Fresh by "last checked", the same rule the review list uses for its
		// is_fresh flag (and so for the stale-refetch button): a search that
		// came back empty an hour ago kept these candidates and re-dated the
		// look, not the candidates.
		if entry.IsFresh() ||
			(entry.LastEmptyFetchAt != nil && now.Sub(*entry.LastEmptyFetchAt) < database.MetadataCacheTTL) {
			// Fresh for the sources that answered. A chain source the row
			// still owes an answer whose backoff has run out is re-asked,
			// ALONE (the verdict names it; the fallback providers and their
			// budget are not asked on its account): the candidates stay and
			// the answer is merged into them (SearchOptions.MergeWithCached).
			// Not due yet, or out of asks (database.OwedMaxAsks): fresh.
			if due := entry.OwedDue(now, mfs.ActiveSourceNames()); len(due) > 0 {
				return entry, BatchVerdictNone, due
			}
			return entry, BatchVerdictFreshCandidates, nil
		}
		return entry, BatchVerdictNone, nil
	}
	active := mfs.ActiveSourceNames()
	if len(active) == 0 {
		return entry, BatchVerdictNone, nil
	}
	var ask []string
	for _, name := range active {
		at, ok := entry.EmptyAnswers[name]
		if !ok || now.Sub(at) >= database.MetadataKnownEmptyTTL {
			ask = append(ask, name)
		}
	}
	if len(ask) == 0 {
		return entry, BatchVerdictKnownEmpty, nil
	}
	return entry, BatchVerdictNone, ask
}

// StaleRowAnswer returns what a Stale row says about the book as it is NOW, or
// nil when it says nothing and the book must be asked in full. A search that
// answers nothing keeps the old title's candidates on the row
// (carryStaleCandidates) but stamps the new hash, search fingerprint and
// per-source empty answers; the returned view is that answer: the row without
// the kept candidates, and without the ASIN they were fetched for. The stored
// row is not changed.
//
// The empty answers are always younger than the Stale mark, because the store
// drops the earlier ones when it marks the row (stageCacheRowStamp). So a
// rename undone before any refetch has none and is asked again, and one
// refetched after the undo settles like any other.
//
// The batch fetch (through CachedBatchVerdict) and the scheduled selection both
// read a Stale row through this, so a book is selected only when the fetch has
// something to ask for it.
func (mfs *Service) StaleRowAnswer(entry *MetadataCandidateCache, book *database.Book, query, author string) *MetadataCandidateCache {
	if entry == nil || !entry.Stale || len(entry.EmptyAnswers) == 0 {
		return nil
	}
	if !mfs.cachedRowIdentityMatches(entry, book, query) ||
		mfs.matchSearchFingerprint(entry.SearchFingerprint, book, query, author, "") != fingerprintCurrent {
		return nil
	}
	return staleRowView(entry)
}

func staleRowView(entry *MetadataCandidateCache) *MetadataCandidateCache {
	view := *entry
	view.Candidates = nil
	view.FetchedForASIN = ""
	return &view
}

// ListCachedSummaries returns one summary per cached entry, ordered
// by FetchedAt descending.
func (mfs *Service) ListCachedSummaries(_ context.Context) ([]MetadataCacheSummary, error) {
	if mfs == nil || mfs.db == nil {
		return nil, nil
	}
	return mfs.db.ListMetadataCacheKeys()
}

// InvalidateCachedCandidates removes the cached candidates for bookID. Its
// callers are the undo and revert handlers, which restore an earlier state of
// the book. An apply no longer calls it: deleting after every apply destroyed
// the candidate just applied. The store itself marks the row Stale when a write
// changes the book's title or author (database candidateSearchIdentityChanged),
// and leaves it alone for an ASIN/ISBN fill, which never makes a candidate wrong.
//
// It deliberately does NOT touch the per-provider fetch cache. Every caller
// is an apply/edit/undo/revert path. Each fetch row carries the
// SearchIdentity it was fetched for, built from five fields: title, author,
// ASIN, ISBN-13 and ISBN-10. Any change that writes one of those five
// (including an apply that fills an empty ASIN or ISBN) makes the row miss
// and the next fetch re-queries. Only a change that touches none of the five
// (narrator, series, description and the like) keeps its rows, and those rows
// are still valid for the unchanged identity, so wiping them would only force
// a provider refetch. A wipe here was tried and reverted in review of #3421.
// For a result that is wrong for an UNCHANGED identity (the user rejects the
// match), use InvalidateFetchCacheForBook: the stamp cannot catch that case.
func (mfs *Service) InvalidateCachedCandidates(bookID string) error {
	if mfs == nil || mfs.db == nil {
		return nil
	}
	return mfs.db.DeleteMetadataCache(bookID)
}

// InvalidateFetchCacheForBook deletes every cached metadata result for
// bookID: every provider's fetch-cache row AND the book's candidate cache.
// Call it when the cached results are wrong for the book as it is NOW, i.e.
// the user rejected the match ("no match") while the five identity fields
// stay the same. Neither cache would notice on its own: the fetch rows'
// SearchIdentity stamp still matches, and the candidate cache is keyed on a
// hash of the same unchanged search inputs, so without both deletes the
// rejected result would replay on the next fetch and the review UI would keep
// offering the rejected candidates. Both deletes are always attempted; their
// errors are joined. Identity changes do not need this (see
// InvalidateCachedCandidates).
//
// This only forces a fresh result. It does not stop a later fetch from
// matching the book again: only FetchMetadataForBook refuses books whose
// MetadataReviewStatus is "no_match".
func (mfs *Service) InvalidateFetchCacheForBook(bookID string) error {
	if mfs == nil || mfs.db == nil {
		return nil
	}
	var errs []error
	if err := database.InvalidateAllCachedMetadataFetchesForBook(mfs.db, bookID); err != nil {
		errs = append(errs, fmt.Errorf("invalidate metadata fetch cache: %w", err))
	}
	if err := mfs.db.DeleteMetadataCache(bookID); err != nil {
		errs = append(errs, fmt.Errorf("invalidate metadata candidate cache: %w", err))
	}
	return errors.Join(errs...)
}

// fetchCacheIdentity returns the database.MetadataSearchIdentity for a book
// row, resolving the author name the same way the bulk paths do (the stored
// author's name, no garbage filtering). Every metafetch cache read and write
// goes through this so the fetch, search and bulk paths agree on the stamp.
func (mfs *Service) fetchCacheIdentity(book *database.Book) string {
	if book == nil {
		return ""
	}
	return mfs.fetchCacheIdentityForTitle(book, book.Title)
}

// fetchCacheIdentityForTitle is fetchCacheIdentity with the title replaced.
// searchMetadataForBook uses it for a book whose own title is a placeholder
// and is searched by a stand-in (its transcribed title): the cache row must
// name the question actually asked, not the placeholder.
func (mfs *Service) fetchCacheIdentityForTitle(book *database.Book, title string) string {
	if book == nil {
		return ""
	}
	author := ""
	if book.Author != nil {
		author = book.Author.Name
	} else if book.AuthorID != nil && mfs != nil && mfs.db != nil {
		if a, err := mfs.db.GetAuthorByID(*book.AuthorID); err == nil && a != nil {
			author = a.Name
		}
	}
	return FetchCacheIdentity(title, author, book.ASIN, book.ISBN13, book.ISBN10)
}

// hashSearchInputs builds a short stable digest of the search inputs
// so v2 can compare against the inputs the cached entry came from.
func hashSearchInputs(bookID, query, author, narrator, series string) string {
	h := sha256.New()
	fmt.Fprintf(h, "%s\x00%s\x00%s\x00%s\x00%s", bookID, query, author, narrator, series)
	return hex.EncodeToString(h.Sum(nil))[:16]
}

// rungAttemptsAfter is the RungAttempts map of a row this search writes: the
// existing row's stamps when it asked the same questions (fingerprint) and
// they have not passed MetadataKnownEmptyTTL, plus standIn's stamp for the
// title it asked, now. That stamp replaces the stand-in's earlier ones, so a
// folder renamed over and over does not grow the row. A search that is no
// ladder rung (standIn "") still carries the others.
func rungAttemptsAfter(existing *MetadataCandidateCache, fingerprint, standIn, title string, now time.Time) map[string]time.Time {
	var out map[string]time.Time
	if existing != nil && fingerprint != "" && existing.SearchFingerprint == fingerprint {
		for k, at := range existing.RungAttempts {
			if standIn != "" && rungKeySource(k) == standIn {
				continue
			}
			if now.Sub(at) < database.MetadataKnownEmptyTTL {
				if out == nil {
					out = make(map[string]time.Time, len(existing.RungAttempts)+1)
				}
				out[k] = at
			}
		}
	}
	if standIn != "" {
		if out == nil {
			out = make(map[string]time.Time, 1)
		}
		out[RungKey(standIn, title)] = now
	}
	return out
}

// rungOwedAfter is the RungOwed map of a row this search writes: the existing
// row's when it asked the same questions, less what it owes answered, the
// stand-in this search heard every chain source on ("" for none).
func rungOwedAfter(existing *MetadataCandidateCache, fingerprint, answered string) map[string]database.OwedSource {
	if existing == nil || fingerprint == "" || existing.SearchFingerprint != fingerprint {
		return nil
	}
	return rungOwedWithout(existing.RungOwed, answered)
}

func rungOwedWithout(owed map[string]database.OwedSource, source string) map[string]database.OwedSource {
	var out map[string]database.OwedSource
	for k, o := range owed {
		if source != "" && rungKeySource(k) == source {
			continue
		}
		if out == nil {
			out = make(map[string]database.OwedSource, len(owed))
		}
		out[k] = o
	}
	return out
}

// rungKeySep joins a stand-in's source and its folded title in a RungKey. A
// source is one of a fixed set of identifiers and never holds it.
const rungKeySep = "|"

// RungKey is the RungAttempts and RungOwed key of a stand-in asked with title:
// a renamed folder or file is another question under the same source.
func RungKey(source, title string) string {
	return source + rungKeySep + authority.Fold(title)
}

func rungKeySource(key string) string {
	source, _, _ := strings.Cut(key, rungKeySep)
	return source
}

// RungAnswered reports whether the chain's answer to the stand-in source asked
// with title is on entry within MetadataKnownEmptyTTL of now. A stamp keyed by
// source alone (written before 2026-12-29) counts for any title: reading those
// as unanswered would re-ask every ladder in the library.
func RungAnswered(entry *MetadataCandidateCache, source, title string, now time.Time) bool {
	if entry == nil {
		return false
	}
	for _, k := range []string{RungKey(source, title), source} {
		if at, ok := entry.RungAttempts[k]; ok && now.Sub(at) < database.MetadataKnownEmptyTTL {
			return true
		}
	}
	return false
}

// RungWaiting returns when the stand-in source, asked with title, may be asked
// again after a chain source failed it, and true while that is still ahead of
// now.
func RungWaiting(entry *MetadataCandidateCache, source, title string, now time.Time) (time.Time, bool) {
	if entry == nil {
		return time.Time{}, false
	}
	o, ok := entry.RungOwed[RungKey(source, title)]
	if !ok {
		return time.Time{}, false
	}
	at := o.RungRetryAt()
	return at, now.Before(at)
}

// RecordRungFailure charges a failed ask of the stand-in source with title to
// bookID's row for the questions fingerprint, moving its next ask back
// (RungWaiting). A hold sent nothing, so it re-dates the wait without
// lengthening the schedule. reset starts the schedule over (an owner retry).
func (mfs *Service) RecordRungFailure(bookID, fingerprint, source, title, cause string, reset bool) error {
	if mfs == nil || mfs.db == nil || fingerprint == "" {
		return nil
	}
	defer mfs.lockRow(bookID)()
	entry, err := mfs.db.GetMetadataCache(bookID)
	if err != nil {
		return fmt.Errorf("read cache row for %s: %w", bookID, err)
	}
	if entry == nil || entry.SearchFingerprint != fingerprint {
		return nil
	}
	key, now := RungKey(source, title), nowUTC()
	cur, had := entry.RungOwed[key]
	if !had || reset {
		cur = database.OwedSource{Since: now}
	}
	if owedCountsAsAsk(cause) {
		cur.Attempts = min(cur.Attempts+1, len(database.OwedBackoff))
	}
	cur.LastAttempt, cur.Cause = now, cause
	next := rungOwedWithout(entry.RungOwed, source)
	if next == nil {
		next = make(map[string]database.OwedSource, 1)
	}
	next[key] = cur
	entry.RungOwed = next
	if err := mfs.db.PutMetadataCache(entry); err != nil {
		return fmt.Errorf("write failed stand-in for %s: %w", bookID, err)
	}
	return nil
}

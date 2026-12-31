// file: internal/plugins/metafetch/asin_backfill.go
// guid: c4e9a2f7-1d36-4b85-9a0e-6f2b8d31c7a4

package metafetch

// metafetch.asin-backfill: fill the ASIN of every book that has none, from
// Audible ONLY, through the strict gate in asin_match.go -- and the audiobook
// ISBN alongside it. Two paths per book:
//
//   - no ASIN: search + gate. On a match, write the ASIN and, when the book has
//     no ISBN at all, the matched product's audiobook ISBN (same request, it
//     comes back in product_details).
//   - ASIN but no ISBN: look the product up BY THAT ASIN (exact identity, no
//     gate) and write its audiobook ISBN. The ASIN is never changed.
//
// Only Audible's audiobook ISBN is written; print ISBNs from other sources are
// a different edition and are not this op's business.
//
// Why a new op and not maintenance.isbn-enrichment: that op searches every
// configured source (Google Books' 1,000/day key quota included), does one book
// at a time, stops after a 100-book batch, and accepts the first title-prefix
// hit (IsStrictTitleMatch's 60% rule passes "Red Rising" for "Red Rising 2").
// This op touches no provider but Audible, walks the whole library at
// asinBackfillDefaultWorkers concurrent books, and writes an ASIN only when
// exactly one Audible product passes the gate.
//
// Rate: every request goes through the Audible instance's gate (core
// providerhttp), the same token bucket candidate-fetch uses, so the op's
// workers queue on that bucket and can never push Audible past its configured
// rate. The instance is leased per request, so an edited instance's limits take
// effect at once for both.
//
// Writes: Book.ASIN and Book.ISBN13, each only when empty and not
// user-locked (ISBN-13 only when the book has no ISBN-10 either), and, on a
// book it writes either to, the same product's full description unless that
// is locked (setAudibleDescription), through
// repairs.Writer (ModifyBook + one metadata-history row under its own batch id,
// so each write is visible and revertable per book). Nothing here enqueues tag
// write-back, and iTunes (ITL) write-back no longer exists (iTunes is
// import-only since 2026-10-07); the store's book write has no hook that
// reaches a file. Writing a DB column on a book whose files live under
// books/itunes/** therefore touches no iTunes file.
//
// Scan stand-down: not held. A whole-library pass runs for hours and holding
// the stand-down would park every library scan for that long. Since #3635 a
// scan's book write and this op's ModifyBook serialize on the same per-book
// lock, and ModifyBook re-reads the row under it, so neither can revert the
// other's field.

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/tasks"

	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
)

const (
	asinBackfillOpID = "metafetch.asin-backfill"

	// asinBackfillKind is rule R3's native kind for metafetch.asin-backfill.
	asinBackfillKind = tasks.Kind("books.metafetch.asin-backfill")

	// asinBackfillHelp is HEAD's Description and the native Help (rule R5).
	asinBackfillHelp = "Walks every book with no ASIN and searches Audible ONLY (never Google Books or Open Library) " +
		"by title+author and, when the book has an ISBN, by that ISBN. Writes an ASIN only when exactly one Audible " +
		"product passes the gate: equal title or a one-sided subtitle difference (volume numbers reject), a matching " +
		"author, no series-position or runtime conflict, and at least one corroboration (audiobook ISBN, runtime within " +
		"10%, or series name+position). A product that runs more than 5 minutes longer or shorter than the book, or names " +
		"another narrator, is another recording and is refused. Fills only empty, unlocked ASINs and records history per book. A no-match is " +
		"remembered for retry_after_days (default 30). Also fills the audiobook ISBN-13 from Audible: alongside a matched " +
		"ASIN, and for books that already have an ASIN but no ISBN by looking that ASIN up directly. An ISBN is written " +
		"only when the book has none and ISBN-13 is unlocked. A book written to also gets the product's full description " +
		"unless the description is locked, and a book given an ASIN gets its other blank details (cover, narrator, " +
		"publisher, year and so on, as audible-fill fills them). Defaults to a dry run; dry_run=false applies. Params: dry_run, " +
		"book_ids, retry_after_days, limit, workers (default 4)."

	// asinBackfillDefaultWorkers is the book pool. Audible's bucket is the real
	// throttle (8 req/s configured); four workers keep it full while a worker
	// is busy with DB reads, without queueing so many callers on the bucket
	// that the last one waits past the provider timeout.
	asinBackfillDefaultWorkers = 4
	asinBackfillMaxWorkers     = 8

	// asinBackfillPageSize is small enough that one page (worst case ~3
	// requests per book on the shared bucket) drains well inside
	// asinBackfillCheckpointInterval.
	asinBackfillPageSize = 100

	// asinBackfillDefaultRetryDays: a book searched with no confident match is
	// not searched again for this many days.
	asinBackfillDefaultRetryDays = 30

	// asinBackfillMaxConsecutiveErrors aborts the run when this many books in
	// a row ended in a provider error: Audible is down or refusing us, and
	// walking the rest of the library would only send doomed requests.
	asinBackfillMaxConsecutiveErrors = 25

	// asinMissKeyPrefix keys the per-book "searched, no confident match"
	// marker. A raw key, not opstate:, because the retention job prunes
	// opstate: keys that do not belong to a live operation.
	asinMissKeyPrefix = "asinbackfill:miss:"
	// isbnMissKeyPrefix keys the per-book "looked the ASIN up, Audible has no
	// audiobook ISBN for it" marker, so a book that already has an ASIN is not
	// re-fetched every run. Same retry window as the ASIN marker.
	isbnMissKeyPrefix = "asinbackfill:isbnmiss:"

	asinHistorySource     = "Audible (asin-backfill)"
	asinHistoryChangeType = "fetched"
	asinHistoryBatch      = "asin-backfill-"

	// asinProposalSampleCap bounds, PER KIND (Via), the list a run keeps in
	// its result, so a large has-ASIN population cannot crowd out the match
	// rows that need review. Counts stay exact; the cap is logged when it
	// binds.
	asinProposalSampleCap = 2000

	asinISBNSearchResults  = 10
	asinTitleSearchResults = 25
)

// errASINFilledMeanwhile aborts the write when another writer filled the ASIN
// (or a user locked it) between the search and the write.
var errASINFilledMeanwhile = errors.New("asin filled or locked by another writer during the search")

// errBookRetiredMeanwhile aborts a write when the book was trashed or merged
// away during the Audible request: the row re-read under the write lock is
// retired (database.Book.IsRetired), and nothing is written. It is a counted
// skip (skippedDeleted or skippedMerged, as at the start of the run), never a
// failure and never a miss marker.
var errBookRetiredMeanwhile = errors.New("book retired during the audible request")

// errISBNFilledMeanwhile aborts an ISBN-only write when another writer filled
// an ISBN (or a user locked ISBN-13) between the lookup and the write.
var errISBNFilledMeanwhile = errors.New("isbn filled or locked by another writer during the lookup")

// errOwnerRejectedRecord aborts a write of an Audible record the owner
// rejected for the book (metafetch.LoadRejectedCandidates).
var errOwnerRejectedRecord = errors.New("the owner rejected this Audible record for the book")

// asinRejectOwnerRejected is the reject-reason tally key for a match the
// owner rejected for the book.
const asinRejectOwnerRejected = "owner_rejected"

// asinBackfillParams are the op parameters. AfterBookID is the checkpoint
// cursor (the registry merges it back into params on resume); it is the only
// key the op checkpoints, so a resume can never change the mode.
type asinBackfillParams struct {
	DryRun      *bool `json:"dry_run,omitempty"`
	DryRunCamel *bool `json:"dryRun,omitempty"`
	// BookIDs limits the run to these books (no library walk, no checkpoint).
	BookIDs []string `json:"book_ids,omitempty"`
	// RetryAfterDays: skip a book whose no-match marker is younger than this.
	// Omitted = 30; 0 = ignore markers and search every book again.
	RetryAfterDays *int `json:"retry_after_days,omitempty"`
	// Limit caps the books actually SEARCHED this run (0 = no cap).
	Limit int `json:"limit,omitempty"`
	// Workers is the book pool size (default 4, clamped 1..8).
	Workers     int    `json:"workers,omitempty"`
	AfterBookID string `json:"after_book_id,omitempty"`
}

type asinBackfillCheckpoint struct {
	AfterBookID string `json:"after_book_id"`
}

// asinMissMarker is the stored no-match record.
type asinMissMarker struct {
	At      time.Time `json:"at"`
	Outcome string    `json:"outcome"`
	Passing []string  `json:"passing,omitempty"`
}

// audibleIdentitySearcher is the one Audible call the op makes.
type audibleIdentitySearcher interface {
	SearchIdentities(ctx context.Context, q metadata.AudibleIdentityQuery) ([]metadata.AudibleIdentity, error)
	// LookupIdentityByASIN returns (nil, nil) when Audible does not carry the
	// product.
	LookupIdentityByASIN(ctx context.Context, asin string) (*metadata.AudibleIdentity, error)
	// LookupIdentityInOtherStores asks Audible's other national stores.
	LookupIdentityInOtherStores(ctx context.Context, asin string) (*metadata.AudibleIdentity, error)
}

// asinBackfillBookStore is the op's book walk and its identifier writes.
type asinBackfillBookStore interface {
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
	GetBookByID(id string) (*database.Book, error)
	GetSeriesByID(id int) (*database.Series, error)
	CountAllBooks() (int, error)
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	RecordMetadataChange(record *database.MetadataChangeRecord) error
}

// asinBackfillMarkerStore holds the op's resume cursor and its per-book
// no-match markers, which live in raw keys.
type asinBackfillMarkerStore interface {
	GetRaw(key string) ([]byte, error)
	SetRaw(key string, value []byte) error
}

// asinBackfillStore is what the op reads and writes: the composition of the
// pieces above, so the method set is unchanged.
type asinBackfillStore interface {
	database.MetadataFieldStateReader
	database.BookAuthorReader
	database.BookFilesGetter
	asinBackfillBookStore
	asinBackfillMarkerStore
	detailsFillReads
	// The owner-manual guard reads the book's franchise tags.
	applygate.ManualOnlyTagReader
	// The owner's rejected matches: a record the owner rejected for the
	// book is never written onto it (ownerRejected).
	metafetch.RejectedCandidateReader
}

var _ asinBackfillStore = (database.Store)(nil)

// asinBackfillReads is every read the core takes (rule R10): the book walk, the
// readers the shared helpers take (field locks, authors, files, the owner-manual
// guard's tags and series, the owner's rejections) and the raw reads (the
// no-match markers and the shared answer cache). It has no write method.
type asinBackfillReads interface {
	asinBackfillHelperReads
	asinBackfillBookWalk
	detailsFillReads
}

// asinBackfillHelperReads is the readers the shared helpers take: field locks,
// authors, files, the owner-manual guard's tags and the owner's rejections.
type asinBackfillHelperReads interface {
	database.MetadataFieldStateReader
	database.BookAuthorReader
	database.BookFilesGetter
	applygate.ManualOnlyTagReader
	metafetch.RejectedCandidateReader
}

// asinBackfillBookWalk is the book walk: the paged read, the by-id read, the
// series read and the count the progress bar needs.
type asinBackfillBookWalk interface {
	GetAllBooksFullFrom(afterID string, limit int) ([]database.Book, error)
	GetBookByID(id string) (*database.Book, error)
	GetSeriesByID(id int) (*database.Series, error)
	CountAllBooks() (int, error)
}

// asinBackfillWriter is every write the core makes (rule R10), each named for
// the HEAD store method it wraps. SetRawASINMiss and SetRawPCache are the same
// store method (SetRaw) on two key families, so a writer can tell them apart:
// the no-match markers (asinbackfill:miss:, asinbackfill:isbnmiss:, resource
// asin_misses) and the shared provider-answer cache (pcache:, metadata_cache).
// A dry run never calls any of them, so its Writer may be nil.
type asinBackfillWriter interface {
	ModifyBook(id string, fn func(*database.Book) error) (*database.Book, error)
	RecordMetadataChange(record *database.MetadataChangeRecord) error
	SetRawASINMiss(key string, value []byte) error
	SetRawPCache(key string, value []byte) error
}

// asinBackfillEnv is what the core takes from its shell. Live is HEAD's
// dry_run=false. NewClient builds the Audible client per book.
type asinBackfillEnv struct {
	kindEnv
	Store     asinBackfillReads
	Writer    asinBackfillWriter
	NewClient func() audibleIdentitySearcher
	// Covers is the stored cover files: a book given an ASIN gets its other
	// details too (fillDetails).
	Covers coverStore
}

// asinPCacheView is the database.PCacheStore the shared answer cache is handed:
// reads come from the run's reads, writes from its writer (a dry run reads only).
type asinPCacheView struct {
	reads interface {
		GetRaw(key string) ([]byte, error)
	}
	writer interface {
		SetRawPCache(key string, value []byte) error
	}
}

func (v asinPCacheView) GetRaw(key string) ([]byte, error) { return v.reads.GetRaw(key) }
func (v asinPCacheView) SetRaw(key string, value []byte) error {
	if v.writer == nil {
		return errors.New("shared answer cache write in a run with no writer")
	}
	return v.writer.SetRawPCache(key, value)
}

// asinBackfillNativeParams is asinBackfillParams without the dry_run keys: the
// native run's mode comes from the start request (05-tasks 5T.3.7).
type asinBackfillNativeParams struct {
	BookIDs        []string `json:"book_ids,omitempty"`
	RetryAfterDays *int     `json:"retry_after_days,omitempty"`
	Limit          int      `json:"limit,omitempty"`
	Workers        int      `json:"workers,omitempty"`
	AfterBookID    string   `json:"after_book_id,omitempty"`
}

// headParams is the params struct the core takes (the dry_run keys unset).
func (n asinBackfillNativeParams) headParams() asinBackfillParams {
	return asinBackfillParams{BookIDs: n.BookIDs, RetryAfterDays: n.RetryAfterDays, Limit: n.Limit, Workers: n.Workers, AfterBookID: n.AfterBookID}
}

// asinBackfillWorkers is HEAD's worker-count rule: default 4, clamped 1..8.
func asinBackfillWorkers(params asinBackfillParams) int {
	workers := params.Workers
	if workers <= 0 {
		workers = asinBackfillDefaultWorkers
	}
	return min(workers, asinBackfillMaxWorkers)
}

// asinBackfillParallelism is the book pool's parallelism (rule R4): HEAD's
// RunItemsOptions.Concurrency, the workers param.
func asinBackfillParallelism(workers int) tasks.Parallelism {
	return tasks.Fixed(workers, "Audible's token bucket is the throttle; workers param, default 4, clamped 1..8")
}

// asinBackfillTally is the run's counters. Every field is touched from worker
// goroutines AND read by RunItems' Label closure (which also runs inside the
// workers), so all of them are atomic or mutex-guarded.
type asinBackfillTally struct {
	scanned, skippedHasASIN, skippedDeleted, skippedLocked, skippedNoAuthor,
	skippedNoTitle, skippedRecentMiss, skippedLimit, matchedWritten,
	filledMeanwhile, ambiguous, noMatch, errored atomic.Int64

	// ISBN counters. isbnWritten counts every audiobook ISBN written, whether
	// alongside a matched ASIN or from a lookup by an existing ASIN.
	isbnLookups, isbnWritten, isbnNone, skippedRecentISBNMiss atomic.Int64

	// skippedManualOnly: Doctor Who / Big Finish / Torchwood, which the
	// owner applies by hand. skippedMerged: a book merged into another (a
	// merge loser) is not a book of its own and must not join the
	// book:asin index.
	skippedManualOnly, skippedMerged atomic.Int64

	// loadFailed: a book_ids run could not read this book. Not a provider
	// error (no request was made), so it never feeds the consecutive-error
	// breaker, and no marker is written: the next run tries it again.
	loadFailed atomic.Int64

	// asinSuspect: a book's EXISTING ASIN looked up to a product whose title
	// or author disagrees with the book (a wrong ASIN from an older writer).
	asinSuspect atomic.Int64
	// asinUnverified: the existing ASIN's product failed only the title or
	// author rule (formatting can cause that on a correct ASIN).
	asinUnverified atomic.Int64

	// proposals is the would-write / written list, capped at
	// asinProposalSampleCap; proposalsDropped counts what the cap left out.
	proposals        []asinProposal
	proposalsPerVia  map[string]int
	proposalsDropped int

	searched    atomic.Int64 // books that reached the Audible search (Limit counts these)
	consecutive atomic.Int64 // books in a row ending in a provider error

	mu       sync.Mutex
	rejects  map[string]int
	evidence map[string]int
	// suspectReasons / unverifiedReasons count, by the gate's stable reason
	// code, why an existing ASIN was listed as asin_suspect or
	// asin_unverified (the per-row detail is on the proposal).
	suspectReasons    map[string]int
	unverifiedReasons map[string]int
}

func newASINBackfillTally() *asinBackfillTally {
	return &asinBackfillTally{
		rejects: map[string]int{}, evidence: map[string]int{},
		suspectReasons: map[string]int{}, unverifiedReasons: map[string]int{},
	}
}

// addOwnerRejected tallies a match not written because the owner rejected it.
func (t *asinBackfillTally) addOwnerRejected() {
	t.mu.Lock()
	defer t.mu.Unlock()
	t.rejects[asinRejectOwnerRejected]++
}

// addKnownIdentityReason tallies why an existing ASIN was not confirmed.
func (t *asinBackfillTally) addKnownIdentityReason(verdict, reason string) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if verdict == identitySuspect {
		t.suspectReasons[reason]++
	} else {
		t.unverifiedReasons[reason]++
	}
}

func (t *asinBackfillTally) addDecision(d asinDecision) {
	t.mu.Lock()
	defer t.mu.Unlock()
	for k, v := range d.Rejects {
		t.rejects[k] += v
	}
	for _, e := range d.Evidence {
		t.evidence[e]++
	}
}

func (t *asinBackfillTally) summary(dry bool) string {
	verb := "written"
	if dry {
		verb = "would write"
	}
	return fmt.Sprintf("scanned %d, asin %s %d, isbn %s %d (lookups %d, audible has none %d), ambiguous %d, no match %d, errored %d",
		t.scanned.Load(), verb, t.matchedWritten.Load(), verb, t.isbnWritten.Load(), t.isbnLookups.Load(), t.isbnNone.Load(),
		t.ambiguous.Load(), t.noMatch.Load(), t.errored.Load())
}

// asinProposal is one would-write (dry run) or write: what the owner reviews
// before a live run, and what a live run can be limited to through book_ids.
type asinProposal struct {
	BookID       string   `json:"book_id"`
	Title        string   `json:"title"`
	ASIN         string   `json:"asin,omitempty"`
	ISBN13       string   `json:"isbn13,omitempty"`
	AudibleTitle string   `json:"audible_title,omitempty"`
	Evidence     []string `json:"evidence,omitempty"`
	// Via is "match" (searched + gate), "asin_lookup" (ISBN by an existing
	// ASIN), "asin_suspect" (the existing ASIN names a different product: a
	// hard veto fired) or "asin_unverified" (the existing ASIN's product
	// failed only the title or author rule). The last two write nothing and
	// are listed for the owner.
	Via string `json:"via"`
	// Reasons says why an asin_suspect / asin_unverified row was not
	// confirmed: the rule that fired and its values, e.g.
	// "runtime_conflict: book 612m vs audible 1043m (off 41%, limit 25%)".
	Reasons []string `json:"reasons,omitempty"`
}

func (t *asinBackfillTally) propose(p asinProposal) {
	t.mu.Lock()
	defer t.mu.Unlock()
	if t.proposalsPerVia == nil {
		t.proposalsPerVia = map[string]int{}
	}
	if t.proposalsPerVia[p.Via] >= asinProposalSampleCap {
		t.proposalsDropped++
		return
	}
	t.proposalsPerVia[p.Via]++
	t.proposals = append(t.proposals, p)
}

// asinBackfillResult is the op's persisted result.
type asinBackfillResult struct {
	DryRun            bool           `json:"dry_run"`
	Scanned           int64          `json:"scanned"`
	SkippedHasASIN    int64          `json:"skipped_has_asin"`
	SkippedDeleted    int64          `json:"skipped_deleted"`
	SkippedLocked     int64          `json:"skipped_locked"`
	SkippedNoAuthor   int64          `json:"skipped_no_author"`
	SkippedNoTitle    int64          `json:"skipped_no_title"`
	SkippedRecentMiss int64          `json:"skipped_recent_miss"`
	SkippedLimit      int64          `json:"skipped_limit"`
	MatchedWritten    int64          `json:"matched_written"`
	FilledMeanwhile   int64          `json:"filled_meanwhile"`
	Ambiguous         int64          `json:"ambiguous"`
	NoMatch           int64          `json:"no_match"`
	Errored           int64          `json:"errored"`
	Searched          int64          `json:"searched"`
	RejectReasons     map[string]int `json:"reject_reasons"`
	Evidence          map[string]int `json:"evidence"`
	HistoryFailed     int            `json:"history_failed"`

	ISBNLookups           int64 `json:"isbn_lookups"`
	ISBNWritten           int64 `json:"isbn_written"`
	ISBNNone              int64 `json:"isbn_none"`
	SkippedRecentISBNMiss int64 `json:"skipped_recent_isbn_miss"`

	SkippedManualOnly int64 `json:"skipped_manual_only"`
	SkippedMerged     int64 `json:"skipped_merged"`
	// LoadFailed counts book_ids the run could not read (logged, skipped).
	LoadFailed int64 `json:"load_failed"`
	// ASINSuspect counts books whose existing ASIN names a different
	// product; each is listed in Proposals with via "asin_suspect".
	ASINSuspect int64 `json:"asin_suspect"`
	// ASINUnverified counts books whose existing ASIN's product failed only
	// the title/author rule; listed with via "asin_unverified".
	ASINUnverified int64 `json:"asin_unverified"`
	// SuspectReasons / UnverifiedReasons count those two kinds by the rule
	// that fired (runtime_conflict, series_conflict, volume_mismatch,
	// box_set, edition / title, author), like RejectReasons does for search
	// candidates.
	SuspectReasons    map[string]int `json:"suspect_reasons"`
	UnverifiedReasons map[string]int `json:"unverified_reasons"`

	// Proposals lists the books written (or, in a dry run, that would be),
	// up to asinProposalSampleCap; ProposalsDropped counts the rest.
	Proposals        []asinProposal `json:"proposals,omitempty"`
	ProposalsDropped int            `json:"proposals_dropped,omitempty"`

	// Details is audible-fill's result over the books given an ASIN: the
	// blank fields filled from the product (or, in a dry run, that would be).
	Details *audibleFillResult `json:"details,omitempty"`
}

// RunSummary is what the run says under itself when it finishes: how many
// books it checked, how many ASINs and ISBNs it found (or would, in a dry
// run), and the non-zero reasons the rest were left alone.
func (r asinBackfillResult) RunSummary() string {
	verb := "found"
	if r.DryRun {
		verb = "would set"
	}
	head := fmt.Sprintf("checked %d books: %s %d ASINs", r.Scanned, verb, r.MatchedWritten)
	if r.ISBNLookups > 0 || r.ISBNWritten > 0 {
		head += fmt.Sprintf(" and %d ISBNs", r.ISBNWritten)
	}
	if r.Details != nil && r.Details.Filled > 0 {
		head += fmt.Sprintf(", details for %d", r.Details.Filled)
	}
	var rest []string
	for _, c := range []struct {
		label string
		n     int64
	}{
		{"already had one", r.SkippedHasASIN},
		{"filled meanwhile", r.FilledMeanwhile},
		{"no match", r.NoMatch},
		{"ambiguous", r.Ambiguous},
		{"errors", r.Errored},
		{"missed recently", r.SkippedRecentMiss},
		{"no author", r.SkippedNoAuthor},
		{"no title", r.SkippedNoTitle},
		{"locked", r.SkippedLocked},
		{"deleted", r.SkippedDeleted},
		{"merged", r.SkippedMerged},
		{"suspect ASIN", r.ASINSuspect},
		{"unreadable", r.LoadFailed},
	} {
		if c.n > 0 {
			rest = append(rest, fmt.Sprintf("%s %d", c.label, c.n))
		}
	}
	if len(rest) == 0 {
		return head
	}
	return head + " (" + strings.Join(rest, ", ") + ")"
}

func (t *asinBackfillTally) result(dry bool, historyFailed int) asinBackfillResult {
	t.mu.Lock()
	rejects := make(map[string]int, len(t.rejects))
	maps.Copy(rejects, t.rejects)
	evidence := make(map[string]int, len(t.evidence))
	maps.Copy(evidence, t.evidence)
	suspect := make(map[string]int, len(t.suspectReasons))
	maps.Copy(suspect, t.suspectReasons)
	unverified := make(map[string]int, len(t.unverifiedReasons))
	maps.Copy(unverified, t.unverifiedReasons)
	proposals := append([]asinProposal(nil), t.proposals...)
	dropped := t.proposalsDropped
	t.mu.Unlock()
	return asinBackfillResult{
		DryRun: dry, Scanned: t.scanned.Load(), SkippedHasASIN: t.skippedHasASIN.Load(),
		SkippedDeleted: t.skippedDeleted.Load(), SkippedLocked: t.skippedLocked.Load(),
		SkippedNoAuthor: t.skippedNoAuthor.Load(), SkippedNoTitle: t.skippedNoTitle.Load(),
		SkippedRecentMiss: t.skippedRecentMiss.Load(), SkippedLimit: t.skippedLimit.Load(),
		MatchedWritten: t.matchedWritten.Load(), FilledMeanwhile: t.filledMeanwhile.Load(),
		Ambiguous: t.ambiguous.Load(), NoMatch: t.noMatch.Load(), Errored: t.errored.Load(),
		Searched: t.searched.Load(), RejectReasons: rejects, Evidence: evidence, HistoryFailed: historyFailed,
		ISBNLookups: t.isbnLookups.Load(), ISBNWritten: t.isbnWritten.Load(), ISBNNone: t.isbnNone.Load(),
		SkippedRecentISBNMiss: t.skippedRecentISBNMiss.Load(),
		SkippedManualOnly:     t.skippedManualOnly.Load(), SkippedMerged: t.skippedMerged.Load(),
		LoadFailed:  t.loadFailed.Load(),
		ASINSuspect: t.asinSuspect.Load(), ASINUnverified: t.asinUnverified.Load(),
		SuspectReasons: suspect, UnverifiedReasons: unverified,
		Proposals: proposals, ProposalsDropped: dropped,
	}
}

// asinBackfillRun is one run's resolved state.
type asinBackfillRun struct {
	store      asinBackfillReads
	raw        asinBackfillWriter // nil in a dry run: markers and cache rows are live-only
	newClient  func() audibleIdentitySearcher
	items      kindItemsFunc
	checkpoint func(state any) error
	writer     *repairs.Writer
	log        logger.LevelLogger
	tally      *asinBackfillTally
	dry        bool
	retry      time.Duration // 0 = ignore markers
	limit      int64
	now        func() time.Time
	// fill gives a book its other details once it has an ASIN (fillDetails).
	fill *audibleFillRun
}

// asinBackfillCore is the body of runASINBackfill, shared by both shells. It
// returns the result even when the run failed: HEAD persisted it either way.
func asinBackfillCore(ctx context.Context, params asinBackfillParams, env asinBackfillEnv) (asinBackfillResult, error) {
	dry := !env.Live
	retryDays := asinBackfillDefaultRetryDays
	if params.RetryAfterDays != nil {
		retryDays = max(*params.RetryAfterDays, 0)
	}
	workers := asinBackfillWorkers(params)

	run := &asinBackfillRun{
		store:      env.Store,
		newClient:  env.NewClient,
		items:      env.Items,
		checkpoint: env.Checkpoint,
		log:        logger.New("asin-backfill"),
		tally:      newASINBackfillTally(),
		dry:        dry,
		retry:      time.Duration(retryDays) * 24 * time.Hour,
		limit:      int64(max(params.Limit, 0)),
		now:        time.Now,
	}
	if env.Live {
		run.raw = env.Writer
		run.writer = repairs.NewWriter(env.Writer, env.Writer, asinHistorySource, asinHistoryChangeType, asinHistoryBatch)
	}
	run.fill = newAudibleFillRun(audibleFillEnv{
		kindEnv: env.kindEnv, Store: env.Store, Writer: env.Writer, NewClient: env.NewClient, Covers: env.Covers,
	}, fillFields)
	cursor := params.AfterBookID
	if len(params.BookIDs) == 0 && env.Restore != nil {
		// A native resume: HEAD's registry overlays the checkpoint onto the
		// params before Run (a key present in the checkpoint wins); here the
		// run reads its own checkpoint, decoded from HEAD's bytes. A failed
		// read starts from the params, as a failed merge did.
		var cp asinBackfillCheckpoint
		if ok, rerr := env.Restore(&cp); rerr != nil {
			run.log.Warn("reading the checkpoint failed; starting from the params: %s", logger.SanitizeLogValue(rerr.Error()))
		} else if ok {
			cursor = cp.AfterBookID
		}
	}
	run.log.Info("starting: dry_run=%t workers=%d retry_after_days=%d limit=%d book_ids=%d resume_after=%s",
		dry, workers, retryDays, params.Limit, len(params.BookIDs), logger.SanitizeLogValue(cursor))

	var runErr error
	if len(params.BookIDs) > 0 {
		runErr = run.runBookIDs(ctx, params.BookIDs, workers)
	} else {
		runErr = run.runLibrary(ctx, cursor, workers)
	}

	historyFailed := 0
	if run.writer != nil {
		historyFailed = run.writer.HistoryFailed()
	}
	res := run.tally.result(dry, historyFailed)
	if run.fill.scanned.Load() > 0 {
		details := run.fill.result()
		res.Details = &details
		run.log.Info("details of the books given an asin (dry_run=%t): %s", dry, run.fill.summary())
	}
	run.log.Info("finished (dry_run=%t): %s; rejects=%v evidence=%v asin_suspect=%d %v asin_unverified=%d %v manual_only=%d merged=%d load_failed=%d proposals_kept=%d proposals_dropped_by_cap=%d err=%v",
		dry, run.tally.summary(dry), res.RejectReasons, res.Evidence, res.ASINSuspect, res.SuspectReasons,
		res.ASINUnverified, res.UnverifiedReasons, res.SkippedManualOnly, res.SkippedMerged, res.LoadFailed,
		len(res.Proposals), res.ProposalsDropped, runErr)
	return res, runErr
}

// itemsOptions is the progress placement and label of one page of books.
func (r *asinBackfillRun) itemsOptions(offset, total int) kindItemsOptions {
	return kindItemsOptions{
		ProgressBase:  offset,
		ProgressTotal: total,
		// Reads the tally's counters, so only HEAD's pool carries it (a counter
		// label cannot be native: the kernel's label is pure). It runs inside
		// the workers and reads only atomics (summary).
		Label: func(i, t int) string {
			return fmt.Sprintf("Books %d/%d (%s)", offset+i+1, t, r.tally.summary(r.dry))
		},
	}
}

// runBooks runs processBook over books on the shell's pool, asinBackfillParallelism(workers) wide.
func (r *asinBackfillRun) runBooks(ctx context.Context, books []database.Book, offset, total, workers int) error {
	return r.items(ctx, asinBackfillParallelism(workers), len(books), r.itemsOptions(offset, total),
		func(ctx context.Context, i int) error { return r.processBook(ctx, books[i]) })
}

// runLibrary walks the whole library one page at a time from the cursor,
// checkpointing after each fully drained page.
func (r *asinBackfillRun) runLibrary(ctx context.Context, cursor string, workers int) error {
	total, err := r.store.CountAllBooks()
	if err != nil {
		r.log.Warn("counting books failed; progress is unsized: %s", logger.SanitizeLogValue(err.Error()))
		total = 0
	}
	done := 0
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		page, err := r.store.GetAllBooksFullFrom(cursor, asinBackfillPageSize)
		if err != nil {
			return fmt.Errorf("load books after %q: %w", cursor, err)
		}
		if len(page) == 0 {
			return nil
		}
		if err := r.runBooks(ctx, page, done, max(total, done+len(page)), workers); err != nil {
			return err
		}
		done += len(page)
		cursor = page[len(page)-1].ID
		if err := r.checkpoint(asinBackfillCheckpoint{AfterBookID: cursor}); err != nil {
			r.log.Warn("checkpoint at %s failed: %s", logger.SanitizeLogValue(cursor), logger.SanitizeLogValue(err.Error()))
		}
		if r.limit > 0 && r.tally.searched.Load() >= r.limit {
			return nil
		}
	}
}

// runBookIDs processes exactly the named books.
func (r *asinBackfillRun) runBookIDs(ctx context.Context, ids []string, workers int) error {
	books := make([]database.Book, 0, len(ids))
	for _, id := range ids {
		b, err := r.store.GetBookByID(strings.TrimSpace(id))
		if err != nil {
			// One unreadable book must not fail the other ids of the batch.
			r.tally.loadFailed.Add(1)
			r.log.Warn("loading book %s failed; skipped: %s", logger.SanitizeLogValue(id), logger.SanitizeLogValue(err.Error()))
			continue
		}
		if b == nil {
			r.log.Warn("book %s not found; skipped", logger.SanitizeLogValue(id))
			continue
		}
		books = append(books, *b)
	}
	return r.runBooks(ctx, books, 0, len(books), workers)
}

// countRetired adds a retired book to the counter for its shape: trashed or
// merged. b must already satisfy IsRetired, which is trashed OR merged, so a
// retired book that is not trashed is merged by the rule itself; nothing is
// assumed about the merged half beyond that. Both the start-of-run check and the
// under-lock rechecks (skipRetiredMeanwhile) count through it.
func (t *asinBackfillTally) countRetired(b *database.Book) {
	if b.IsSoftDeleted() {
		t.skippedDeleted.Add(1)
	} else {
		t.skippedMerged.Add(1)
	}
}

// skipRetiredMeanwhile counts a write refused because the book retired during
// the request, in the same counter the start-of-run check uses for that shape.
func (r *asinBackfillRun) skipRetiredMeanwhile(bookID string, retired *database.Book) {
	r.tally.countRetired(retired)
	r.log.Info("book retired during the search; left alone: book_id=%s", logger.SanitizeLogValue(bookID))
}

// skipGoneMeanwhile counts a write refused because the book was removed (a
// merge or purge deleted the row) during the request: a skip, in the merged
// counter, like a book merged away.
func (r *asinBackfillRun) skipGoneMeanwhile(bookID string) {
	r.tally.skippedMerged.Add(1)
	r.log.Info("book removed during the search; left alone: book_id=%s", logger.SanitizeLogValue(bookID))
}

// processBook is one book. It returns an error only for cancellation or a run
// that must stop (a provider outage); every per-book outcome, including a
// per-book failure, is counted and returns nil so RunItems' fail-fast mode
// does not cancel the whole library over one book.
func (r *asinBackfillRun) processBook(ctx context.Context, b database.Book) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	t := r.tally
	t.scanned.Add(1)

	hasASIN := b.ASIN != nil && strings.TrimSpace(*b.ASIN) != ""
	switch {
	case b.IsRetired():
		t.countRetired(&b)
		return nil
	case hasASIN && !bookHasNoISBN(&b):
		t.skippedHasASIN.Add(1)
		return nil
	}

	searchTitle := strings.TrimSpace(b.Title)
	if searchTitle == "" && b.TranscribedTitle != nil {
		searchTitle = strings.TrimSpace(*b.TranscribedTitle)
	}
	// Owner rule: Doctor Who / Big Finish / Torchwood are applied by hand,
	// never by a bulk op. Checked on the book (path, title, the transcribed
	// title it would be searched by, series row, every file path) before any
	// Audible call; the candidate side is checked after the search.
	if skip, err := r.manualOnly(&b, searchTitle); err != nil {
		r.bookError(b.ID, "owner-manual check", err)
		return nil
	} else if skip {
		t.skippedManualOnly.Add(1)
		return nil
	}
	if hasASIN {
		if searchTitle == "" {
			t.skippedNoTitle.Add(1)
			return nil
		}
		authors, err := database.LiveBookAuthorNames(r.store, &b)
		if err != nil {
			r.bookError(b.ID, "read authors", err)
			return nil
		}
		if len(authors) == 0 {
			t.skippedNoAuthor.Add(1)
			return nil
		}
		if authorsManualOnly(authors) {
			t.skippedManualOnly.Add(1)
			return nil
		}
		return r.fillISBNByASIN(ctx, &b, searchTitle, authors)
	}

	locks, err := database.LoadFieldLocks(r.store, b.ID)
	if err != nil {
		// Fail closed: an unreadable lock set is never a write.
		r.bookError(b.ID, "read field locks", err)
		return nil
	}
	if locks.Locked(database.FieldKeyASIN) {
		t.skippedLocked.Add(1)
		return nil
	}

	// refresh: the book is being looked at again on purpose (its no-match
	// marker is past the retry window, or retry_after_days is 0), so its
	// Audible searches skip the shared cache and ask live; replaying a stored
	// answer would only repeat the miss the window exists to retry.
	refresh := r.retry == 0
	if r.retry > 0 {
		present, recent, err := r.markerAge(asinMissKey(b.ID))
		if err != nil {
			r.bookError(b.ID, "read no-match marker", err)
			return nil
		}
		if recent {
			t.skippedRecentMiss.Add(1)
			return nil
		}
		refresh = present
	}

	title := searchTitle
	if title == "" {
		t.skippedNoTitle.Add(1)
		return nil
	}
	authors, err := database.LiveBookAuthorNames(r.store, &b)
	if err != nil {
		r.bookError(b.ID, "read authors", err)
		return nil
	}
	if len(authors) == 0 {
		t.skippedNoAuthor.Add(1)
		return nil
	}
	if authorsManualOnly(authors) {
		t.skippedManualOnly.Add(1)
		return nil
	}

	facts, err := r.bookFacts(&b, title, authors)
	if err != nil {
		r.bookError(b.ID, "read book facts", err)
		return nil
	}

	if n := t.searched.Add(1); r.limit > 0 && n > r.limit {
		t.searched.Add(-1)
		t.skippedLimit.Add(1)
		return nil
	}

	cands, err := r.search(ctx, b.ID, facts, refresh)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		// A request Audible refuses as malformed for THIS book (400, 422)
		// will fail the same way every run: remember it like a miss so
		// it is not retried every run, and do not let a run of them abort
		// the op as an outage would.
		if isPermanentRequestError(err) {
			t.errored.Add(1)
			r.log.Warn("Audible refused the search for this book; remembered as a miss: book_id=%s err=%s",
				logger.SanitizeLogValue(b.ID), logger.SanitizeLogValue(err.Error()))
			r.markRaw(asinMissKey(b.ID), asinMissMarker{At: r.now().UTC(), Outcome: "bad_request"})
			return nil
		}
		// Any other failed search leaves the candidate set incomplete -- a
		// second passer could be the one we did not see -- so no decision is
		// taken and no marker written.
		r.bookError(b.ID, "Audible search", err)
		if t.consecutive.Add(1) >= asinBackfillMaxConsecutiveErrors {
			return fmt.Errorf("%s: %d books in a row failed their Audible search; stopping (last: %w)",
				asinBackfillOpID, asinBackfillMaxConsecutiveErrors, err)
		}
		return nil
	}
	t.consecutive.Store(0)

	if slices.ContainsFunc(cands, candidateManualOnly) {
		// Audible answering with a Doctor Who / Big Finish / Torchwood
		// product means this book is one, whatever its own row says.
		t.skippedManualOnly.Add(1)
		return nil
	}

	d := decideASIN(facts, cands)
	if d.Outcome == asinOutcomeMatched {
		reason, err := r.otherRecording(ctx, &b, authors, facts, d.ASIN, cands)
		if err != nil {
			if ctx.Err() != nil {
				return ctx.Err()
			}
			r.bookError(b.ID, "Audible ASIN lookup", err)
			if t.consecutive.Add(1) >= asinBackfillMaxConsecutiveErrors {
				return fmt.Errorf("%s: %d books in a row failed their Audible request; stopping (last: %w)",
					asinBackfillOpID, asinBackfillMaxConsecutiveErrors, err)
			}
			return nil
		}
		if reason != "" {
			r.log.Info("the only match is another recording (%s); nothing written: book_id=%s asin=%s",
				reason, logger.SanitizeLogValue(b.ID), logger.SanitizeLogValue(d.ASIN))
			d.Rejects[reason]++
			d = asinDecision{Outcome: asinOutcomeNoMatch, Rejects: d.Rejects}
		}
	}
	t.addDecision(d)
	switch d.Outcome {
	case asinOutcomeMatched:
		written, err := r.apply(ctx, &b, locks, title, d)
		if err != nil {
			return err
		}
		if written {
			return r.fillDetails(ctx, b, d.ASIN)
		}
	case asinOutcomeAmbiguous:
		t.ambiguous.Add(1)
		r.log.Info("ambiguous, nothing written: book_id=%s title=%s passing=%v",
			logger.SanitizeLogValue(b.ID), logger.SanitizeLogValue(title), d.Passing)
		r.markMiss(b.ID, d)
	default:
		t.noMatch.Add(1)
		r.markMiss(b.ID, d)
	}
	return nil
}

func (r *asinBackfillRun) bookError(bookID, what string, err error) {
	r.tally.errored.Add(1)
	r.log.Warn("%s failed; book left alone: book_id=%s err=%s",
		what, logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(err.Error()))
}

// bookFacts gathers what the gate compares. A series that cannot be read is an
// error, not "no series": a missing series removes the series-conflict veto.
//
// The title is read the way candidate-fetch's search reads it
// (metafetch.ParseBookTitle): a stored "Abyssal Arcanist - Shami Stovall -
// read by narrator" is searched and compared as "Abyssal Arcanist". Compared
// raw, that title equals no Audible product, and the gate's title rule refused
// every such book (2,241 title rejects and 1 write in a 2026-12-16 dry run).
// The rest of the gate is unchanged: author, vetoes and corroboration still
// apply to the cleaned title.
// otherRecording says why the matched product is another recording of the book
// (a reject reason), "" when nothing shows that. An ASIN names one recording,
// and the gate, which only proves the book, lets a length 10% off and any
// narrator through. A product without narrators may come from the shared
// cache, so Audible is asked for its record when the book names one.
func (r *asinBackfillRun) otherRecording(ctx context.Context, b *database.Book, authors []string, facts asinBookFacts, asin string, cands []metadata.AudibleIdentity) (string, error) {
	i := slices.IndexFunc(cands, func(c metadata.AudibleIdentity) bool { return strings.EqualFold(strings.TrimSpace(c.ASIN), asin) })
	if i < 0 {
		return "", nil
	}
	c := cands[i]
	if facts.RuntimeSec > 0 && c.RuntimeMin > 0 && !editionLengthFits(facts.RuntimeSec, c.RuntimeMin) {
		return rejectOtherLength, nil
	}
	if len(c.Narrators) == 0 && metafetch.FilledString(b.Narrator) {
		full, err := r.newClient().LookupIdentityByASIN(ctx, asin)
		if err != nil {
			return "", err
		}
		if full != nil && strings.EqualFold(strings.TrimSpace(full.ASIN), asin) {
			c = *full
		}
	}
	if otherNarrator(b, authors, &c) {
		return rejectOtherNarrator, nil
	}
	return "", nil
}

func (r *asinBackfillRun) bookFacts(b *database.Book, title string, authors []string) (asinBookFacts, error) {
	return loadBookFacts(r.store, b, title, authors)
}

// bookFactsReads is what loadBookFacts reads.
type bookFactsReads interface {
	database.BookFilesGetter
	GetSeriesByID(id int) (*database.Series, error)
}

// loadBookFacts is asinBackfillRun.bookFacts over any store with its readers,
// so audible-fill judges a stored ASIN by the same facts. authors must not
// be empty.
func loadBookFacts(store bookFactsReads, b *database.Book, title string, authors []string) (asinBookFacts, error) {
	narrator := ""
	if b.Narrator != nil {
		narrator = *b.Narrator
	}
	parts := metafetch.ParseBookTitle(title, authors[0], narrator)
	f := asinBookFacts{Title: parts.Title, Authors: authors}
	if parts.Title != title {
		f.RawTitle = title
	}
	for _, v := range []*string{b.ISBN13, b.ISBN10} {
		if v != nil && strings.TrimSpace(*v) != "" {
			f.ISBNs = append(f.ISBNs, strings.TrimSpace(*v))
		}
	}
	// An unreadable or partial runtime is simply unknown: it neither
	// corroborates nor vetoes.
	if rt, err := database.LoadBookRuntime(store, b); err == nil {
		if sec, ok := rt.KnownSeconds(); ok {
			f.RuntimeSec = sec
		}
	}
	if b.SeriesID != nil && *b.SeriesID > 0 {
		s, err := store.GetSeriesByID(*b.SeriesID)
		if err != nil {
			return f, fmt.Errorf("series %d: %w", *b.SeriesID, err)
		}
		if s != nil {
			f.SeriesName = s.Name
			if b.SeriesSequence != nil {
				f.SeriesSeq = *b.SeriesSequence
			}
		}
	}
	// A book with no series row whose title named a slot ("Jack Reacher 17:
	// A Wanted Man") keeps that slot: searched as "A Wanted Man", the series
	// and position are what still tell book 17 from the rest, through the
	// series-conflict veto as much as through corroboration.
	if f.SeriesName == "" && parts.Series != "" {
		if seq, err := strconv.Atoi(parts.Position); err == nil && seq > 0 {
			f.SeriesName, f.SeriesSeq = parts.Series, seq
		}
	}
	return f, nil
}

// search runs the ISBN-anchored searches first, then title+author. There is
// deliberately no title-only search: every candidate must match an author, and
// a search without one only adds strangers.
//
// Every search goes through the shared provider-answer cache
// (metafetch.CachedIdentitySearch): candidate-fetch and this op ask Audible
// about the same books, and a book first looked at here, or a duplicate copy
// of one, replays the stored answer -- an empty one included, until Audible's
// negative TTL -- with no request and no token from Audible's bucket. The
// no-match marker still skips the book entirely inside retry_after_days; once
// that window has passed (refresh), or with retry_after_days 0, the read is
// skipped and Audible is asked live, so a retry is a real retry. A failed
// search stores nothing, and a dry run stores nothing at all: no answer row
// and no pointer row.
func (r *asinBackfillRun) search(ctx context.Context, bookID string, f asinBookFacts, refresh bool) ([]metadata.AudibleIdentity, error) {
	return searchAudible(ctx, r.newClient(), asinPCacheView{reads: r.store, writer: r.raw}, bookID, f,
		metafetch.IdentitySearchCache{Refresh: refresh, ReadOnly: r.dry})
}

// searchAudible is asinBackfillRun.search over any client and cache.
func searchAudible(ctx context.Context, client audibleIdentitySearcher, cache asinPCacheView, bookID string, f asinBookFacts, use metafetch.IdentitySearchCache) ([]metadata.AudibleIdentity, error) {
	ask := func(q metadata.AudibleIdentityQuery) ([]metadata.AudibleIdentity, error) {
		return metafetch.CachedIdentitySearch(ctx, cache, bookID, client, q, use)
	}
	var out []metadata.AudibleIdentity
	seenISBN := map[string]bool{}
	for _, isbn := range f.ISBNs {
		n := normISBN13(isbn)
		if n == "" || seenISBN[n] {
			continue
		}
		seenISBN[n] = true
		res, err := ask(metadata.AudibleIdentityQuery{Keywords: n, NumResults: asinISBNSearchResults})
		if err != nil {
			return nil, fmt.Errorf("isbn %s: %w", n, err)
		}
		out = append(out, res...)
	}
	res, err := ask(metadata.AudibleIdentityQuery{
		Title: f.Title, Author: f.Authors[0], NumResults: asinTitleSearchResults,
	})
	if err != nil {
		return nil, fmt.Errorf("title+author: %w", err)
	}
	out = append(out, res...)
	if len(res) == 0 {
		// Audible's title filter can miss on a long "Title: Subtitle"; retry
		// with the head. Still with the author.
		if head, _, ok := splitSubtitle(stripSeriesParen(f.Title)); ok {
			res, err = ask(metadata.AudibleIdentityQuery{
				Title: head, Author: f.Authors[0], NumResults: asinTitleSearchResults,
			})
			if err != nil {
				return nil, fmt.Errorf("title head+author: %w", err)
			}
			out = append(out, res...)
		}
	}
	return out, nil
}

// ownerRejected reports whether the owner rejected Audible's record
// (its title, ASIN and ISBN) for bookID: the same match every candidate
// apply refuses (metafetch.RejectedSet, identifiers across sources). A
// failed read is returned, never read as "not rejected". Writing a
// rejected record's ASIN would anchor every later identity check and
// Audnexus lookup on the edition the owner said is wrong.
func (r *asinBackfillRun) ownerRejected(bookID, title, asin, isbn string) (bool, error) {
	return audibleRecordRejected(r.store, bookID, title, asin, isbn)
}

// audibleRecordRejected is ownerRejected over any store that reads rejections.
func audibleRecordRejected(store metafetch.RejectedCandidateReader, bookID, title, asin, isbn string) (bool, error) {
	rejected, err := metafetch.LoadRejectedCandidates(store, bookID)
	if err != nil {
		return false, fmt.Errorf("read owner rejections: %w", err)
	}
	return rejected.Matches("Audible", title, metafetch.CandidateIdentifiers(asin, "", "", isbn)), nil
}

// refuseOwnerRejected counts and logs a match left alone because the owner
// rejected it, and in a live run remembers it under markerKey like a miss,
// so the next run inside the retry window does not ask Audible again.
func (r *asinBackfillRun) refuseOwnerRejected(bookID, markerKey, asin string) {
	r.tally.addOwnerRejected()
	r.log.Info("the owner rejected this Audible record for the book; nothing written: book_id=%s asin=%s",
		logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(asin))
	if !r.dry {
		r.markRaw(markerKey, asinMissMarker{At: r.now().UTC(), Outcome: asinRejectOwnerRejected})
	}
}

// apply writes the matched ASIN (or, in a dry run, logs it). A record the
// owner rejected for the book is never written: checked inside the write's
// Modify (under the book's write stripe, where RecordRejection writes too),
// and on the dry run's read so its preview matches. written reports that the
// book now has the ASIN (or, in a dry run, would).
func (r *asinBackfillRun) apply(ctx context.Context, b *database.Book, locks database.FieldLocks, title string, d asinDecision) (written bool, err error) {
	bookID := b.ID
	t := r.tally
	evidence := strings.Join(d.Evidence, "+")
	if r.dry {
		rejected, rerr := r.ownerRejected(bookID, d.Title, d.ASIN, d.ISBN)
		if rerr != nil {
			r.bookError(bookID, "read owner rejections", rerr)
			return false, nil
		}
		if rejected {
			r.refuseOwnerRejected(bookID, asinMissKey(bookID), d.ASIN)
			return false, nil
		}
		t.matchedWritten.Add(1)
		// The same conditions the live write applies, on the row and locks
		// this run already read, so the preview is what a live run would do.
		wouldISBN := d.ISBN != "" && bookHasNoISBN(b) && !locks.Locked(database.FieldKeyISBN13)
		pr := asinProposal{BookID: bookID, Title: title, ASIN: d.ASIN, AudibleTitle: d.Title, Evidence: d.Evidence, Via: "match"}
		if wouldISBN {
			t.isbnWritten.Add(1)
			pr.ISBN13 = d.ISBN
		}
		t.propose(pr)
		r.log.Info("would write asin=%s isbn13=%s book_id=%s title=%s audible_title=%s evidence=%s",
			d.ASIN, writtenOrNone(wouldISBN, d.ISBN), logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(title), logger.SanitizeLogValue(d.Title), evidence)
		return true, nil
	}
	asin := d.ASIN
	isbn := d.ISBN
	isbnWritten := false
	var retiredRow database.Book
	release, gone, err := holdBackfillBook(ctx, r.store.GetBookByID, bookID)
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return false, ctx.Err()
		}
		r.bookError(bookID, "lock book", err)
		return false, nil
	case gone:
		r.skipGoneMeanwhile(bookID)
		return false, nil
	}
	defer release()
	_, err = r.writer.Modify(bookID, func(fresh *database.Book) error {
		// Re-read under the book's lock: a book trashed or merged away during
		// the search is not written, whatever the snapshot said.
		if fresh.IsRetired() {
			retiredRow = *fresh
			return errBookRetiredMeanwhile
		}
		if fresh.ASIN != nil && strings.TrimSpace(*fresh.ASIN) != "" {
			return errASINFilledMeanwhile
		}
		// Re-read the locks under the book's write lock: a lock taken during
		// the search must win.
		locks, lerr := database.LoadFieldLocks(r.store, bookID)
		if lerr != nil {
			return fmt.Errorf("read field locks: %w", lerr)
		}
		if locks.Locked(database.FieldKeyASIN) {
			return errASINFilledMeanwhile
		}
		// The owner's rejections, read under the same lock: fail closed.
		rejected, rerr := r.ownerRejected(bookID, d.Title, asin, isbn)
		if rerr != nil {
			return rerr
		}
		if rejected {
			return errOwnerRejectedRecord
		}
		fresh.ASIN = &asin
		// The matched product's audiobook ISBN rides along, under the same
		// rules: only when the book has no ISBN at all (an ISBN-10 already
		// there may be a print edition, and pairing it with a different
		// ISBN-13 would leave the book disagreeing with itself) and ISBN-13
		// is not locked.
		isbnWritten = false
		if isbn != "" && bookHasNoISBN(fresh) && !locks.Locked(database.FieldKeyISBN13) {
			v := isbn
			fresh.ISBN13 = &v
			isbnWritten = true
		}
		setAudibleDescription(fresh, locks, d.Description)
		return nil
	})
	switch {
	case errors.Is(err, errOwnerRejectedRecord):
		r.refuseOwnerRejected(bookID, asinMissKey(bookID), asin)
	case errors.Is(err, errBookRetiredMeanwhile):
		r.skipRetiredMeanwhile(bookID, &retiredRow)
	case errors.Is(err, errASINFilledMeanwhile):
		t.filledMeanwhile.Add(1)
		r.log.Info("asin filled or locked during the search; left alone: book_id=%s", logger.SanitizeLogValue(bookID))
	case err != nil:
		r.bookError(bookID, "write asin", err)
	default:
		t.matchedWritten.Add(1)
		p := asinProposal{BookID: bookID, Title: title, ASIN: asin, AudibleTitle: d.Title, Evidence: d.Evidence, Via: "match"}
		if isbnWritten {
			t.isbnWritten.Add(1)
			p.ISBN13 = isbn
		}
		t.propose(p)
		r.log.Info("wrote asin=%s isbn13=%s book_id=%s title=%s audible_title=%s evidence=%s",
			asin, writtenOrNone(isbnWritten, isbn), logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(title), logger.SanitizeLogValue(d.Title), evidence)
	}
	return err == nil, nil
}

// fillDetails gives a book that just got its ASIN the rest of what Audible
// knows about it (audible-fill's own body, checks included), so a new ID does
// not wait for a second job. It runs after the ASIN's write has released the
// book's lock, since it asks Audible again: the search's answer can come from
// a shared cache that keeps only identity. A dry run reads the book as if it
// had the ASIN.
func (r *asinBackfillRun) fillDetails(ctx context.Context, b database.Book, asin string) error {
	if !r.dry {
		fresh, err := r.store.GetBookByID(b.ID)
		if err != nil || fresh == nil {
			r.log.Warn("reading the book back failed; its details are left to audible-fill: book_id=%s err=%v", logger.SanitizeLogValue(b.ID), err)
			return nil
		}
		b = *fresh
	} else {
		b.ASIN = &asin
	}
	return r.fill.fillBook(ctx, b)
}

func asinMissKey(bookID string) string { return asinMissKeyPrefix + bookID }

// recentMarker reports whether the marker at key is younger than the retry
// window. A malformed marker is treated as absent (the book is simply looked
// at again); a read error is returned.
func (r *asinBackfillRun) recentMarker(key string) (bool, error) {
	_, recent, err := r.markerAge(key)
	return recent, err
}

// markerAge reports whether a marker is at key (present) and whether it is
// younger than the retry window (recent). A malformed marker is treated as
// absent; a read error is returned.
func (r *asinBackfillRun) markerAge(key string) (present, recent bool, err error) {
	raw, err := r.store.GetRaw(key)
	if err != nil {
		return false, false, err
	}
	if len(raw) == 0 {
		return false, false, nil
	}
	var m asinMissMarker
	if json.Unmarshal(raw, &m) != nil || m.At.IsZero() {
		return false, false, nil
	}
	return true, r.now().Sub(m.At) < r.retry, nil
}

// markMiss records a genuine (error-free) no-match or ambiguous search. A dry
// run writes nothing, markers included.
func (r *asinBackfillRun) markMiss(bookID string, d asinDecision) {
	passing := append([]string(nil), d.Passing...)
	sort.Strings(passing)
	r.markRaw(asinMissKey(bookID), asinMissMarker{At: r.now().UTC(), Outcome: d.Outcome, Passing: passing})
}

// markRaw stores one marker. A dry run writes nothing. A failed write only
// means the book is looked at again next run.
func (r *asinBackfillRun) markRaw(key string, m asinMissMarker) {
	if r.dry {
		return
	}
	data, err := json.Marshal(m)
	if err == nil {
		err = r.raw.SetRawASINMiss(key, data)
	}
	if err != nil {
		r.log.Warn("recording the no-match marker failed (book will be looked at again next run): key=%s err=%s",
			logger.SanitizeLogValue(key), logger.SanitizeLogValue(err.Error()))
	}
}

// bookHasNoISBN reports whether the book carries neither ISBN-13 nor ISBN-10.
func bookHasNoISBN(b *database.Book) bool {
	for _, v := range []*string{b.ISBN13, b.ISBN10} {
		if v != nil && strings.TrimSpace(*v) != "" {
			return false
		}
	}
	return true
}

func writtenOrNone(written bool, isbn string) string {
	if !written {
		return "-"
	}
	return isbn
}

func isbnMissKey(bookID string) string { return isbnMissKeyPrefix + bookID }

// fillISBNByASIN handles a book that already has an ASIN but no ISBN: it looks
// the product up BY THAT ASIN (an exact identity, so there is no matching gate
// to pass) and writes the audiobook ISBN when Audible has one. The ASIN itself
// is never changed. The existing ASIN is NOT trusted blindly: some were
// written by the old isbn-enrichment job's title-prefix matching. The
// looked-up product's title and author must agree with the book (the gate's
// title and author rules); a product that disagrees is reported as
// asin_suspect, listed for the owner, and nothing is written. A product
// Audible does not carry, one without an ISBN, or a suspect one is recorded as
// an ISBN miss so the next run does not fetch it again inside the retry window.
func (r *asinBackfillRun) fillISBNByASIN(ctx context.Context, b *database.Book, title string, authors []string) error {
	t := r.tally
	locks, err := database.LoadFieldLocks(r.store, b.ID)
	if err != nil {
		r.bookError(b.ID, "read field locks", err)
		return nil
	}
	if locks.Locked(database.FieldKeyISBN13) {
		t.skippedLocked.Add(1)
		return nil
	}
	if r.retry > 0 {
		recent, err := r.recentMarker(isbnMissKey(b.ID))
		if err != nil {
			r.bookError(b.ID, "read isbn no-match marker", err)
			return nil
		}
		if recent {
			t.skippedRecentISBNMiss.Add(1)
			return nil
		}
	}
	if n := t.searched.Add(1); r.limit > 0 && n > r.limit {
		t.searched.Add(-1)
		t.skippedLimit.Add(1)
		return nil
	}

	asin := strings.TrimSpace(*b.ASIN)
	t.isbnLookups.Add(1)
	id, err := r.newClient().LookupIdentityByASIN(ctx, asin)
	if err != nil {
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.bookError(b.ID, "Audible ASIN lookup", err)
		if t.consecutive.Add(1) >= asinBackfillMaxConsecutiveErrors {
			return fmt.Errorf("%s: %d books in a row failed their Audible request; stopping (last: %w)",
				asinBackfillOpID, asinBackfillMaxConsecutiveErrors, err)
		}
		return nil
	}
	t.consecutive.Store(0)

	isbn := ""
	// The product must be the one asked for: Audible can answer an old ASIN
	// with its replacement, and that product's ISBN is not this book's.
	if id != nil && candidateManualOnly(*id) {
		t.skippedManualOnly.Add(1)
		return nil
	}
	if id != nil && strings.EqualFold(strings.TrimSpace(id.ASIN), asin) {
		facts, ferr := r.bookFacts(b, title, authors)
		if ferr != nil {
			r.bookError(b.ID, "read book facts", ferr)
			return nil
		}
		switch v, reason, detail := checkKnownIdentity(facts, *id); v {
		case identityOK:
			isbn = normISBN13(id.ISBN)
		default:
			// Suspect: a hard veto fired (runtime, series position,
			// volume, box set, edition) -- the ASIN very likely names a
			// different product. Unverified: only the title or author
			// rule failed, which a differently formatted title ("Mistborn
			// 1 - The Final Empire") or credit can cause on a correct
			// ASIN. Neither writes an ISBN; both are listed apart.
			via := "asin_unverified"
			if v == identitySuspect {
				via = "asin_suspect"
				t.asinSuspect.Add(1)
			} else {
				t.asinUnverified.Add(1)
			}
			t.addKnownIdentityReason(v, reason)
			t.propose(asinProposal{BookID: b.ID, Title: title, ASIN: asin, AudibleTitle: id.Title, Via: via, Reasons: []string{detail}})
			r.log.Info("existing asin not confirmed (%s): %s; no isbn written: book_id=%s asin=%s title=%s audible_title=%s",
				via, logger.SanitizeLogValue(detail), logger.SanitizeLogValue(b.ID), asin, logger.SanitizeLogValue(title), logger.SanitizeLogValue(id.Title))
			r.markRaw(isbnMissKey(b.ID), asinMissMarker{At: r.now().UTC(), Outcome: via})
			return nil
		}
	}
	if isbn == "" {
		t.isbnNone.Add(1)
		r.markRaw(isbnMissKey(b.ID), asinMissMarker{At: r.now().UTC(), Outcome: "no_isbn"})
		return nil
	}

	// The product the book's ASIN names may be the record the owner
	// rejected for the book: its ISBN would extend that record. Checked on
	// the dry run's read and again inside the write's Modify.
	if r.dry {
		rejected, rerr := r.ownerRejected(b.ID, id.Title, asin, isbn)
		if rerr != nil {
			r.bookError(b.ID, "read owner rejections", rerr)
			return nil
		}
		if rejected {
			r.refuseOwnerRejected(b.ID, isbnMissKey(b.ID), asin)
			return nil
		}
		t.isbnWritten.Add(1)
		t.propose(asinProposal{BookID: b.ID, Title: b.Title, ASIN: asin, ISBN13: isbn, AudibleTitle: id.Title, Via: "asin_lookup"})
		r.log.Info("would write isbn13=%s from asin=%s book_id=%s",
			isbn, asin, logger.SanitizeLogValue(b.ID))
		return nil
	}
	var retiredRow database.Book
	release, gone, err := holdBackfillBook(ctx, r.store.GetBookByID, b.ID)
	switch {
	case err != nil:
		if ctx.Err() != nil {
			return ctx.Err()
		}
		r.bookError(b.ID, "lock book", err)
		return nil
	case gone:
		r.skipGoneMeanwhile(b.ID)
		return nil
	}
	defer release()
	_, err = r.writer.Modify(b.ID, func(fresh *database.Book) error {
		if fresh.IsRetired() {
			retiredRow = *fresh
			return errBookRetiredMeanwhile
		}
		if fresh.ASIN == nil || !strings.EqualFold(strings.TrimSpace(*fresh.ASIN), asin) || !bookHasNoISBN(fresh) {
			return errISBNFilledMeanwhile
		}
		locks, lerr := database.LoadFieldLocks(r.store, b.ID)
		if lerr != nil {
			return fmt.Errorf("read field locks: %w", lerr)
		}
		if locks.Locked(database.FieldKeyISBN13) {
			return errISBNFilledMeanwhile
		}
		rejected, rerr := r.ownerRejected(b.ID, id.Title, asin, isbn)
		if rerr != nil {
			return rerr
		}
		if rejected {
			return errOwnerRejectedRecord
		}
		v := isbn
		fresh.ISBN13 = &v
		setAudibleDescription(fresh, locks, id.Description)
		return nil
	})
	switch {
	case errors.Is(err, errOwnerRejectedRecord):
		r.refuseOwnerRejected(b.ID, isbnMissKey(b.ID), asin)
	case errors.Is(err, errBookRetiredMeanwhile):
		r.skipRetiredMeanwhile(b.ID, &retiredRow)
	case errors.Is(err, errISBNFilledMeanwhile):
		t.filledMeanwhile.Add(1)
		r.log.Info("isbn filled, locked or asin changed during the lookup; left alone: book_id=%s", logger.SanitizeLogValue(b.ID))
	case err != nil:
		r.bookError(b.ID, "write isbn", err)
	default:
		t.isbnWritten.Add(1)
		t.propose(asinProposal{BookID: b.ID, Title: b.Title, ASIN: asin, ISBN13: isbn, AudibleTitle: id.Title, Via: "asin_lookup"})
		r.log.Info("wrote isbn13=%s from asin=%s book_id=%s", isbn, asin, logger.SanitizeLogValue(b.ID))
	}
	return nil
}

// manualOnly reports whether the book belongs to a library the owner applies
// by hand (applygate's Doctor Who / Big Finish / Torchwood rule). A store
// read failure is an error, never "not manual-only".
func (r *asinBackfillRun) manualOnly(b *database.Book, searchTitle string) (bool, error) {
	return bookManualOnly(r.store, b, searchTitle)
}

// setAudibleDescription writes Audible's full description onto a row the op
// is already writing an identifier to from the same product (owner, 2026-12-13:
// the ASIN backfill pulls the product, so it keeps its description too),
// unless the description is locked or Audible sent none. Books the op does
// not write are description-backfill's.
func setAudibleDescription(fresh *database.Book, locks database.FieldLocks, desc string) {
	desc = strings.TrimSpace(desc)
	if desc == "" || locks.Locked(database.FieldKeyDescription) {
		return
	}
	if fresh.Description != nil && sameText(*fresh.Description, desc) {
		return
	}
	fresh.Description = &desc
}

// manualOnlyReads is what the owner-manual guard reads.
type manualOnlyReads interface {
	database.BookFilesGetter
	database.BookAuthorReader
	applygate.ManualOnlyTagReader
	GetSeriesByID(id int) (*database.Series, error)
}

// bookManualOnly is asinBackfillRun.manualOnly over any store with the
// guard's readers, so description-backfill applies the same owner rule.
func bookManualOnly(store manualOnlyReads, b *database.Book, searchTitle string) (bool, error) {
	g := applygate.BulkManualOnlyGuard(applygate.ManualOnlyReaders{Files: store, Series: store, Authors: store, Tags: store}, b, searchTitle)
	if g.ReadErr != "" {
		return false, errors.New(g.ReadErr)
	}
	reason, _ := applygate.ManualOnlyDetail(b, nil, applygate.TranscribedSearch{Query: searchTitle}, g)
	if reason != "" {
		return true, nil
	}
	// The transcribed title is evidence even when the book has a title of
	// its own (an intro that says "Doctor Who" on a book named otherwise).
	if b.TranscribedTitle != nil && applygate.IsOwnerManualOnly(*b.TranscribedTitle, "") {
		return true, nil
	}
	return false, nil
}

// authorsManualOnly reports whether any author credit names a manual-only
// library ("Big Finish Productions", "Doctor Who"). Big Finish ranges outside
// Doctor Who (Sherlock Holmes, Dorian Gray) carry no franchise word in their
// title or series, only in the credit.
func authorsManualOnly(names []string) bool {
	for _, n := range names {
		if applygate.IsOwnerManualOnly("", n) {
			return true
		}
	}
	return false
}

// candidateManualOnly reports whether an Audible product names a manual-only
// library in its title, subtitle, any series or any author credit.
func candidateManualOnly(c metadata.AudibleIdentity) bool {
	if applygate.IsOwnerManualOnly(c.Title, c.Subtitle) || authorsManualOnly(c.Authors) {
		return true
	}
	for _, s := range c.Series {
		if applygate.IsOwnerManualOnly("", s.Title) {
			return true
		}
	}
	return false
}

// isPermanentRequestError reports whether err is Audible refusing the request
// itself (400, 422), as opposed to throttling, auth or an outage. A 404 on a
// search endpoint means something moved on Audible's side, not a bad query,
// so it is an error like any other.
func isPermanentRequestError(err error) bool {
	var pe *metadata.ProviderStatusError
	if !errors.As(err, &pe) {
		return false
	}
	switch pe.Status {
	case 400, 422:
		return true
	}
	return false
}

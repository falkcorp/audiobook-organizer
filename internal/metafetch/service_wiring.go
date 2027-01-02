// file: internal/metafetch/service_wiring.go
// guid: 571bfbf4-238b-49cb-a6d8-b302921dd1c4

package metafetch

import (
	"context"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/books/aitypes"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/openlibrary"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
)

func NewService(db Store) *Service {
	return &Service{db: db}
}

// SetOverrideSources overrides the metadata source chain for testing.
func (mfs *Service) SetOverrideSources(sources []metadata.MetadataSource) {
	mfs.overrideSources = sources
}

// SetASINLookupOverride replaces the live Audible/Audnexus ASIN clients with fn
// for testing (nil restores them); production code never calls it. It is an
// exported setter, like SetOverrideSources above, and not an export_test.go
// hook, because its only callers outside this package are internal/server's
// candidate-fetch tests, which drive the real op and cannot see a _test.go
// file of another package. A build tag would put a tag on every `go test` of
// that package. The ASIN lookup is not on the MetadataSource interface (see
// lookupASIN), so there is no other seam for a failing lookup.
func (mfs *Service) SetASINLookupOverride(fn func(ctx context.Context, providerID, asin string) (*metadata.BookMetadata, error)) {
	mfs.asinLookupOverride = fn
}

// SetClockForTesting replaces the clock the cache's freshness, the owed-source
// backoff and the candidate fetch's selection read (nowUTC, Service.Now) with
// fn, and returns the function that puts the previous one back. Production code
// never calls it. An exported setter for the same reason as
// SetASINLookupOverride: internal/server's tests drive the real selection and
// cannot see this package's _test.go files. The clock is process-wide (its reads
// and writes are atomic), so a test that sets it must not run in parallel with
// another that depends on the real time.
func SetClockForTesting(fn func() time.Time) (restore func()) {
	var p *func() time.Time
	if fn != nil {
		p = &fn
	}
	prev := nowClock.Swap(p)
	return func() { nowClock.Store(prev) }
}

// SetOutcomes installs the per-book outcome ledger. Without one (tests, a
// non-Pebble store) outcomes are discarded.
func (mfs *Service) SetOutcomes(r outcomes.Recorder) {
	mfs.outcomes = r
}

// SetProvenance installs the append-only file ledger that tag writes record
// to (tags_written on success, tag_write_failed on failure).
func (mfs *Service) SetProvenance(r database.FileProvenanceRecorder) {
	mfs.provenance = r
}

// recorder is the outcome recorder, never nil.
func (mfs *Service) recorder() outcomes.Recorder {
	if mfs.outcomes == nil {
		return outcomes.Noop{}
	}
	return mfs.outcomes
}

// recordOutcome records one outcome and logs, never returns, a recording
// failure: the ledger describes a stage and must not fail it.
var outcomeLog = logger.New("metafetch.outcomes")

func (mfs *Service) recordOutcome(ctx context.Context, e outcomes.Entry) {
	if e.OpID == "" {
		e.OpID = outcomes.OpIDFrom(ctx)
	}
	if err := mfs.recorder().Record(ctx, e); err != nil {
		outcomeLog.Warn("outcome ledger: record failed for book %s stage %s: %s",
			logger.SanitizeLogValue(e.BookID), logger.SanitizeLogValue(string(e.Stage)), logger.SanitizeLogValue(err.Error()))
	}
}

// SetActivityService sets the activity service for dual-writing to the unified activity log.
func (mfs *Service) SetActivityService(svc *activity.Service) {
	mfs.activityService = svc
}

// SetSafeWriteDeps installs the Deluge pre-flight guard for cover-art and tag
// writes. Must be called before any cover embedding occurs.
//
// The Importer is dropped: a cover embed or tag write on a protected path is
// REFUSED (tagger.ErrProtectedPathWrite, counted as skipped_protected), never
// imported. An import copied a Deluge-seeding file to RootDir/<basename>,
// outside any book folder, and repointed its row there. A protected book's
// files are written only on its library copy, which lockLibraryCopy resolves.
func (mfs *Service) SetSafeWriteDeps(deps tagger.SafeWriteDeps) {
	deps.Importer = nil
	mfs.safeWriteDeps = deps
}

// SetOLStoreSource sets where local-first Open Library lookups get the dump
// store from. src is called on every lookup and returns nil while there is no
// usable store; it must not block. A nil src means no local store.
func (mfs *Service) SetOLStoreSource(src func() *openlibrary.OLStore) {
	if src == nil {
		mfs.olStoreSource.Store(nil)
		return
	}
	mfs.olStoreSource.Store(&src)
}

// liveOLStore is the current Open Library dump store, or nil. The memoized
// source chain holds this method, not a store, so a store that is closed and
// reopened is picked up without rebuilding the chain.
func (mfs *Service) liveOLStore() *openlibrary.OLStore {
	if src := mfs.olStoreSource.Load(); src != nil {
		return (*src)()
	}
	return nil
}

// wireOpenLibrary points local-first lookups at the Open Library service's
// live store, whatever store that is when a lookup runs: none at start-up and
// one after the first import, or a reopened one after a delete.
func (mfs *Service) wireOpenLibrary(ol *OpenLibraryService) {
	mfs.SetOLStoreSource(ol.LiveStore)
}

// SetDedupEngine sets the dedup engine for post-apply dedup checks.
func (mfs *Service) SetDedupEngine(engine *dedup.Engine) {
	mfs.dedupEngine = engine
}

// SetStarter wires the task starter, through which post-apply dedup checks go
// when dedup.on_import_via_scheduler is on. Call it before jobs start, like
// SetDedupEngine.
func (mfs *Service) SetStarter(start taskstart.Starter) {
	mfs.start = start
}

// SetMetadataScorer injects the pluggable metadata candidate scorer. A nil
// scorer (or a scorer that returns errors at runtime) makes the search
// pipeline fall back to the pre-existing significantWords F1 path, so this
// method is safe to leave unset.
func (mfs *Service) SetMetadataScorer(scorer aitypes.MetadataCandidateScorer) {
	mfs.metadataScorer = scorer
}

// SetMetadataLLMScorer injects the LLM rerank scorer. A nil scorer or a
// scorer that returns errors at runtime makes the rerank pass a no-op, so
// this method is safe to leave unset.
func (mfs *Service) SetMetadataLLMScorer(scorer aitypes.MetadataCandidateScorer) {
	mfs.llmScorer = scorer
}

// SetASINBackfillQueue sets the queue a metadata apply hands a book missing
// an ASIN or ISBN to (metafetch.asin-backfill, Audible only). Wired by the
// metafetch plugin, which owns the op. Nil: an apply queues nothing.
// Safe to call concurrently with an apply.
func (mfs *Service) SetASINBackfillQueue(q *ASINBackfillQueue) {
	mfs.asinBackfillQueue.Store(q)
}

// ASINBackfillQueue returns the queue (may be nil).
func (mfs *Service) ASINBackfillQueue() *ASINBackfillQueue {
	return mfs.asinBackfillQueue.Load()
}

// FileWorkScheduler runs work for bookID off the calling goroutine, through
// the server's file-I/O pool. It takes no lock: the caller cannot know which
// path the work writes (for a protected book it is the library copy's, and a
// rename moves it part-way through), so the file work locks for itself
// through the locker set by SetPathLocker. The server supplies both; metafetch
// cannot import the pool or the lock table without an import cycle.
//
// intent is who is behind the work (FetchIntent). The scheduler must keep it
// with the queued job and persist it with the pool's recovery record, so a job
// replayed after a restart runs under the intent it was queued with and not a
// default.
type FileWorkScheduler func(bookID string, intent FetchIntent, work func())

// SetFileWorkScheduler routes auto-fetch's file work through the file-I/O
// pool, where the manual and batch applies' file work also runs.
func (mfs *Service) SetFileWorkScheduler(s FileWorkScheduler) {
	mfs.fileWorkScheduler = s
}

// SetPathLocker wires the server's per-path write lock into the file work
// (FinishApplyFileWork, FinishAutoFetchFileWork). Each write takes it on the
// path of the files it is about to touch, resolved at that moment: the
// library copy's path for a protected book, the files' current path for the
// cover embed and the rename, and the post-rename path for the tag write. So
// an auto-fetch of book A (library copy B), a manual or batch apply of B, and
// a bulk write-back of B all serialize on B's path.
//
// The lock is not reentrant: no caller may hold it around those calls.
func (mfs *Service) SetPathLocker(lock func(path string) func()) {
	mfs.pathLock = lock
}

// SetFileWriteGate wires a non-blocking take on the server's process-wide
// write-back gate (writeBackFileGate.tryAcquire). A book's tag write uses it to
// run extra per-file writers while slots are free, so one book with 58 files
// no longer writes them strictly one after another, and the process never has
// more concurrent writers than the gate allows. It must never block: the
// callers already hold a slot for the book (batch apply, bulk write-back), and
// a blocking take there would deadlock once every slot was held by a book
// waiting for a second.
func (mfs *Service) SetFileWriteGate(tryAcquire func() (release func(), ok bool)) {
	mfs.fileWriteSlot = tryAcquire
}

// SetOrganizeHooks wires the callbacks of the organizer that makes library
// copies for applies.
func (mfs *Service) SetOrganizeHooks(hooks organizer.OrganizeHooks) {
	mfs.organizeHooks = hooks
}

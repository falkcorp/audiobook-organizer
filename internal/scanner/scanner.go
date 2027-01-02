// file: internal/scanner/scanner.go
// guid: 3c4d5e6f-7a8b-9c0d-1e2f-3a4b5c6d7e8f

package scanner

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math"
	"os"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/dhowden/tag"
	"github.com/oklog/ulid/v2"

	"github.com/falkcorp/audiobook-organizer/internal/appdirs"
	"github.com/falkcorp/audiobook-organizer/internal/audioext"
	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/authorjunk"
	"github.com/falkcorp/audiobook-organizer/internal/authorname"
	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/filehash"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/matcher"
	"github.com/falkcorp/audiobook-organizer/internal/mediainfo"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/nameident"
	"github.com/falkcorp/audiobook-organizer/internal/pathutil"
	"github.com/falkcorp/audiobook-organizer/internal/personname"
	"github.com/falkcorp/audiobook-organizer/internal/scanlock"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	"github.com/falkcorp/audiobook-organizer/internal/versionprimary"

	"github.com/falkcorp/mediacore/tasks"
)

// saveBook is the per-book persistence hook used by ProcessBooksParallel.
// Its signature includes ctx so that callers can propagate cancellation into
// the DB write path and saveBookToDatabase can snapshot config at entry to
// avoid racing with test-teardown config restores (CI race: scanner.go:1700).
// Tests may replace this variable with a no-op; the signature must match.
var saveBook func(ctx context.Context, book *Book) (*ownershipSkip, error) = saveBookToDatabase

// defaultLog is a package-level logger for functions that cannot accept a logger parameter.
var defaultLog = logger.New("scanner")

// scanProgressEvery is how many directories ScanDirectoryParallel processes
// between liveness checkpoints.
//
// The bound that matters is wall-clock, not count: the stuck-op watchdog kills
// an operation after ProgressTimeout (5m) without an UpdateProgress. A single
// directory is scanned in well under a second even when it holds hundreds of
// files, so 20 keeps the gap between checkpoints to seconds while costing one
// progress write per 20 directories rather than one per directory -- the
// reporter persists each update, so checkpointing every single directory would
// add ~13k writes to a full-library scan for no extra safety.
const scanProgressEvery = 20

// Counters for store failures that were previously swallowed silently
// (audit 2026-07-17 H5). Package-level atomics because saveBookToDatabase is
// reached through the saveBook variable, whose fixed signature cannot carry
// per-run state; each ProcessBooksParallel run snapshots the totals at entry
// and logs the delta in its completion summary. Concurrent runs may attribute
// a few of each other's failures to their own summary — acceptable for logs.
var (
	dupLookupErrCount       atomic.Int64 // duplicate-detection hash lookup store errors
	dupLookupSkipCount      atomic.Int64 // files skipped: duplicate status undeterminable
	scanCacheUpdateErrCount atomic.Int64 // UpdateScanCache failures (file re-hashed every scan until it succeeds)
	scanFailCountErrCount   atomic.Int64 // IncrScanFailCount failures
	scanFailIncrPanicCount  atomic.Int64 // IncrScanFailCount panicked (closed store, or a store missing the method)
	// ResetScanFailCount failures and panics. Until 2026-10-03 both were
	// swallowed by a bare recover() plus a discarded error, so a reset that
	// never landed left a file's stale failures counting toward auto-quarantine
	// with nothing in the log. See resetScanFailCount.
	scanFailResetErrCount   atomic.Int64 // ResetScanFailCount returned an error
	scanFailResetPanicCount atomic.Int64 // ResetScanFailCount panicked (closed store, or a store missing the method)

	// The three ways a scan-cache write-back can be abandoned BEFORE
	// UpdateScanCache is ever called. Until 2026-08-24 all three were dropped
	// on the floor by a `dbErr == nil && dbBook != nil` chain with no else, so
	// a store error, a missing row and a vanished file were indistinguishable
	// from a successful write.
	//
	// All three leave the path with no cache entry for that run, and
	// GetScanCacheMap skips rows whose LastScanMtime is nil, so all three cost
	// a re-read next scan. Only scanCacheNoRowCount is PERMANENT: a stat error
	// or a store error is transient and the next scan writes the entry, but a
	// path with no book row can never acquire one however often it is scanned.
	// See writeBackScanCache for why.
	scanCacheStatErrCount   atomic.Int64 // write-back abandoned: os.Stat failed
	scanCacheLookupErrCount atomic.Int64 // write-back abandoned: GetBookByFilePath returned an error
	scanCacheNoRowCount     atomic.Int64 // write-back abandoned: no book row exists at this path
	scanCachePanicCount     atomic.Int64 // write-back recovered from a panic (nil-wrapping store interface)

	// Rescan-age re-arm. UpdateScanCache CLEARS NeedsRescan, so a file that is
	// still inside the rescan-age window has to have the flag put back or the
	// age gate would defer it for a full period on the strength of whatever
	// half-written metadata this pass recorded. See writeBackScanCache.
	scanCacheRearmCount    atomic.Int64 // write-back re-armed NeedsRescan: file still inside the rescan-age window
	scanCacheRearmErrCount atomic.Int64 // MarkNeedsRescan failed after a write-back that needed re-arming

	// createBookFilesForBookWithAudio's own by-path lookup. Split out because a store
	// ERROR and "no row here" are different facts with different consequences,
	// and the original code returned the same "" for both -- silently.
	bookFileLookupErrCount     atomic.Int64 // book lookup failed: chapters and scan-cache write-back skipped for this book
	bookFilePathRecoveredCount atomic.Int64 // no row at the segment path, but the row was found at the normalized directory

	// A same-path replacement whose probe gave no real duration. The merge then
	// drops the old recording's fingerprint and transcript: right for a real
	// replacement, but with ffprobe missing it happens to every one of them.
	replacedProbeNoAudioCount atomic.Int64
)

// Skip-decision counters. The skip decision used to return a bare bool with no
// counter, no log and no metric, so the single most load-bearing number in an
// incremental scan -- how many files it actually avoided re-reading -- was not
// observable at all. A scan that skipped everything and a scan that skipped
// nothing produced byte-identical logs.
//
// The four re-read reasons are counted SEPARATELY rather than as one
// "processed" total because they call for different fixes: "changed" is the
// scan working as designed, "dirty" is a user-requested rescan, "stat error"
// is a filesystem problem, and "cache miss" is the population that gets
// re-read every single tick forever (measured 12.8% of the library on
// 2026-08-24). Collapsing them into one number cannot tell those apart, which
// is the exact question any future skip-rate work has to answer.
var (
	skipUnchangedCount atomic.Int64 // skipped: mtime+size unchanged and no rescan flag
	skipTooFreshCount  atomic.Int64 // skipped: changed, but mtime is inside the rescan-age window
	readCacheMissCount atomic.Int64 // re-read: no scan-cache entry for this path
	readChangedCount   atomic.Int64 // re-read: mtime or size differs from the cached values
	readDirtyCount     atomic.Int64 // re-read: NeedsRescan set (forced per-book rescan)
	readStatErrCount   atomic.Int64 // re-read: os.Stat failed, so no comparison was possible
	readCacheOffCount  atomic.Int64 // re-read: cache disabled for this run (force_update)
)

// warnSampled increments c and logs at Warn on the first occurrence and every
// 1000th after — bounded noise on a mass store failure without ever being
// fully silent. Returns the new count.
//
// The args are file paths and error strings, which a request can choose (the
// folder import hands the scanner a caller-named folder), so the line is
// formatted and sanitised HERE and handed on as one "%s" argument. Not every
// logger.Logger sanitises (the SDK-reporter wrapper in internal/plugins/itunes
// wraps a bare slog.Logger), and a barrier in each implementation is one more
// place to forget; the sink-side barrier is logger.SanitizeLogValue.
func warnSampled(c *atomic.Int64, log logger.Logger, format string, args ...any) int64 {
	n := c.Add(1)
	if n == 1 || n%1000 == 0 {
		if log == nil {
			log = defaultLog
		}
		log.Warn("%s", logger.SanitizeLogValue(fmt.Sprintf(format, args...)))
	}
	return n
}

// activeEmbeddingStore is used for dedup candidate creation during scanning.
// Set by ScanService before starting a scan.
var activeEmbeddingStore *database.EmbeddingStore

// setActiveEmbeddingStore sets the embedding store for dedup detection.
func setActiveEmbeddingStore(es *database.EmbeddingStore) {
	activeEmbeddingStore = es
}

// detectMetadataHashDuplicate checks if a newly created/updated book matches an existing
// book by metadata_source_hash and creates a dedup candidate if found.
func detectMetadataHashDuplicate(book *database.Book, log logger.Logger) {
	if activeEmbeddingStore == nil {
		return
	}
	if getStore() == nil {
		return
	}

	// Compute hash based on current metadata
	hash := computeMetadataSourceHash(book)
	if hash == "" {
		return
	}

	// Check if another book has the same hash
	existing, err := getStore().GetBooksByMetadataSourceHash(hash)
	if err != nil {
		if log != nil {
			log.Warn("Failed to check for metadata hash duplicates for %s: %v", book.ID, err)
		}
		return
	}

	// Find a different book with the same hash
	for _, candidate := range existing {
		if candidate.ID != book.ID {
			if log != nil {
				log.Info("import: metadata hash duplicate detected book=%s existing=%s", book.ID, candidate.ID)
			}
			// Create dedup candidate with high confidence
			dedupCandidate := database.DedupCandidate{
				EntityType: "book",
				EntityAID:  candidate.ID,
				EntityBID:  book.ID,
				Layer:      "metadata_hash_match",
				Similarity: new(float64),
			}
			*dedupCandidate.Similarity = 1.0
			if err := activeEmbeddingStore.UpsertCandidate(dedupCandidate); err != nil && log != nil {
				log.Warn("Failed to create dedup candidate for %s and %s: %v", dedupCandidate.EntityAID, dedupCandidate.EntityBID, err)
			}
			break // Only create one candidate per scanned book
		}
	}
}

// pkgStore is the database the scanner's package-level helpers use.
// Wired by SetStore from NewServer at startup. Free helpers in this
// file (createBookFilesForBookWithAudio, saveBookToDatabase, the inline DB
// lookups inside ProcessBooksParallel) read pkgStore rather than the
// host's database.GetGlobalStore (SERVER-GLOBAL-STORE-AUDIT phase 7).
// Nil-safe — all helpers check before use. Single-writer at startup,
// many readers later; the rwmutex protects against goroutines that
// touch it before NewServer runs (none today, but cheap insurance).
var (
	pkgStore   scannerStore
	pkgStoreMu sync.RWMutex
)

// SetStore wires the database the scanner package's free helpers use
// for book/file/work/hash lookups. Idempotent; pass nil to clear.
func SetStore(s scannerStore) {
	pkgStoreMu.Lock()
	pkgStore = s
	pkgStoreMu.Unlock()
	// A works map loaded from the previous store must never serve this one.
	// Called after pkgStoreMu is released: AcquireWorksLookupCache takes
	// worksLookupMu and then getStore's pkgStoreMu, so that is the order.
	invalidateWorksLookupCache()
}

// getStore returns the package-local store with read-lock protection.
// Used internally by the free helpers in scanner.go and the per-book
// helpers in book_files.go.
func getStore() scannerStore {
	pkgStoreMu.RLock()
	defer pkgStoreMu.RUnlock()
	return pkgStore
}

// aiBatchWorkers was a `const = 4` here until 2026-09-09. It is now
// ai_backend.parse_batch_workers, resolved per run by
// config.Config.ResolveAIParseBatch -- because the old comment's premise ("the
// point is to stop waiting on one request at a time") assumes a backend that
// serves concurrent requests, and Ollama defaults to serving exactly one. On
// such a backend the extra workers do not overlap work, they just queue, and a
// queued batch spends its own deadline waiting. See AIBackendConfig for the
// measurement. The default is unchanged, so nothing moves for a backend that
// does fan out.

type runScanCacheKey struct{}

func withRunScanCache(ctx context.Context, cache map[string]database.ScanCacheEntry) context.Context {
	return context.WithValue(ctx, runScanCacheKey{}, cache)
}

func scanCacheFor(ctx context.Context) map[string]database.ScanCacheEntry {
	// A typed nil is an explicit full read for this run, even if another
	// scan has installed a shared incremental cache.
	if cache, ok := ctx.Value(runScanCacheKey{}).(map[string]database.ScanCacheEntry); ok {
		return cache
	}
	globalScanCacheMu.RLock()
	defer globalScanCacheMu.RUnlock()
	return globalScanCache
}

// globalScanCache is set before a scan and used inside ProcessBooksParallel to
// skip files whose mtime+size are unchanged since the last successful scan.
// Protected by globalScanCacheMu because AcquireScanCache and
// ProcessBooksParallel may be called from different goroutines in tests.
var (
	globalScanCache   map[string]database.ScanCacheEntry
	globalScanCacheMu sync.RWMutex
)

// scanCacheRefs / scanCacheFullRuns reference-count concurrent scan runs that
// share globalScanCache (audit 2026-07-17 R-4): library.scan and
// library.import have distinct ConcurrencyKeys and can run this code path
// concurrently; without refcounting, the first finisher's deferred clear
// nils the cache under the still-running op, silently disabling incremental
// skip mid-run. Both guarded by globalScanCacheMu.
var (
	scanCacheRefs     int
	scanCacheFullRuns int
)

// AcquireScanCache registers a scan run with the shared incremental-skip
// cache and returns an idempotent release func the run must call (defer)
// when it finishes.
//
// Design choice (R-4): a refcount around the existing package-level cache was
// chosen over threading a per-run cache instance through the scan context
// because ProcessBooksParallel (and ProcessBooks wrapping it) is called from
// every scan entry point and a large body of tests; changing its signature
// would ripple through every one of those call sites, while the refcount
// confines the fix to this file.
//
// Rules:
//   - The first acquirer installs its cache; later concurrent acquirers share
//     it (all production callers load the same map from GetScanCacheMap, so
//     sharing is safe).
//   - A run that passes nil requested a FULL scan (incremental skip disabled).
//     Any active full run disables the cache for every concurrent run:
//     skipping unchanged files under a force-rescan would be a correctness
//     bug, whereas re-processing unchanged files under an incremental run is
//     only slower. The cache stays disabled until the last run releases.
//   - The cache is cleared when the last active run releases.
func AcquireScanCache(cache map[string]database.ScanCacheEntry) func() {
	globalScanCacheMu.Lock()
	defer globalScanCacheMu.Unlock()
	scanCacheRefs++
	isFull := cache == nil
	if isFull {
		scanCacheFullRuns++
		globalScanCache = nil
	} else if scanCacheFullRuns == 0 && globalScanCache == nil {
		globalScanCache = cache
	}
	var once sync.Once
	return func() {
		once.Do(func() {
			globalScanCacheMu.Lock()
			defer globalScanCacheMu.Unlock()
			scanCacheRefs--
			if isFull {
				scanCacheFullRuns--
			}
			if scanCacheRefs <= 0 {
				scanCacheRefs = 0
				scanCacheFullRuns = 0
				globalScanCache = nil
			}
		})
	}
}

// worksLookupCache caches a (normalizedTitle|authorID) → workID map for
// scan runs. Without this cache, saveBookToDatabase calls GetAllWorks() once
// per book, producing 50K × 50K = 2.5B lookups on a full scan of the
// production library (MAYDEPLOY-H6). With it, the works table is loaded at
// most once per scan and reused for every book.
//
// The map is consulted only while a scan run holds it (worksLookupReady); it
// is populated lazily otherwise (so test paths that don't initialise it still
// work) and kept coherent with the scanner's own CreateWork calls through
// rememberCreatedWork.
//
// Retention across runs (2026-09-13). The last run's release used to drop the
// map, so every scan restart reloaded the whole works table. A stand-down
// parks and re-queues the scan once per metadata apply, and on production each
// reload was 156,952 works in ~57s: the scan restarted, spent a minute
// reloading, was canceled by the next apply, and never reached its folders.
// The map is now retained after the last release (for worksLookupRetainTTL)
// and reused by the next run when it is still current. "Current" is decided
// by the store's works generation (database.WorkStore.WorksGeneration), which
// every writer of a work row bumps after its commit — CreateWork, UpdateWork,
// DeleteWork and Reset are the complete set of writers of
// work: keys in internal/books/store. The map records the generation read BEFORE
// its load plus the number of works this package created and added to the
// map since (worksLookupOwnWrites). Reuse requires
//
//	store.WorksGeneration() == worksLookupBuiltGen + worksLookupOwnWrites
//
// i.e. every bump since the load is one the map already reflects. Any other
// write (a merge, an edit through the works API, a delete, a write that raced
// the load) makes the equation false and the next run reloads. A scanner
// CreateWork that is counted a moment after another writer's bump can only
// make the check fail, never pass wrongly, because the count never exceeds the
// bumps it corresponds to.
//
// Within one run nothing changed: a write by another path mid-run is not seen
// until the next load, exactly as before, and its worst case is a lookup miss
// that falls through to CreateWork and the isUniqueConstraintError re-query.
//
// Set via AcquireWorksLookupCache / ReleaseWorksLookupCache from
// ScanService.performScanInternal. Protected by worksLookupMu.
var (
	worksLookupCache map[string]string // key = normalizedTitle + "|" + authorID(or "nil")
	worksLookupReady bool              // true while the map is live for lookups (a run holds it)
	worksLookupMu    sync.RWMutex

	// worksLookupReusable is true when the map was fully loaded from the
	// current store and may be reused by a later run if the generation check
	// passes. False after a failed load, a load with no store, or SetStore.
	worksLookupReusable bool
	// worksLookupBuiltGen is the store's works generation read before the load.
	worksLookupBuiltGen uint64
	// worksLookupOwnWrites counts works this package created (and put in the
	// map) since the load; see the reuse equation above.
	worksLookupOwnWrites uint64
	// worksLookupDropTimer drops a retained map after worksLookupRetainTTL
	// with no run holding it; worksLookupDropEpoch invalidates a timer that
	// fires after a newer Acquire/Release.
	worksLookupDropTimer *time.Timer
	worksLookupDropEpoch uint64
)

// worksLookupRetainTTL bounds how long a retained works map (~160K entries on
// production) stays in memory with no scan holding it. It only has to span a
// scan restart: a stand-down's grace plus the time to re-queue.
const worksLookupRetainTTL = 30 * time.Minute

// worksLookupKey builds the cache key used by both lookups and inserts.
func worksLookupKey(normalizedTitle string, authorID *int) string {
	if authorID == nil {
		return normalizedTitle + "|nil"
	}
	return normalizedTitle + "|" + strconv.Itoa(*authorID)
}

// initWorksLookupCacheLocked loads the works map; callers must hold
// worksLookupMu. It returns an error only when ctx was canceled during the
// load; the partial map is then discarded and the cache left not ready. Any
// other load failure leaves an empty, enabled, non-reusable map.
func initWorksLookupCacheLocked(ctx context.Context) error {
	store := getStore()
	if store == nil {
		worksLookupCache = make(map[string]string)
		worksLookupReady = true
		worksLookupReusable = false
		return nil
	}
	gen := store.WorksGeneration()
	start := time.Now()
	m := make(map[string]string)
	err := store.ForEachWork(ctx, func(w database.Work) error {
		m[worksLookupKey(util.NormalizeString(w.Title), w.AuthorID)] = w.ID
		return nil
	})
	if err != nil && ctx.Err() != nil {
		worksLookupCache = nil
		worksLookupReady = false
		worksLookupReusable = false
		defaultLog.Info("works lookup cache: load canceled after %d works (%s)",
			len(m), time.Since(start).Round(time.Millisecond))
		return fmt.Errorf("works lookup load canceled: %w", ctx.Err())
	}
	if err != nil {
		defaultLog.Warn("works lookup cache: loading works failed: %v", err)
		worksLookupCache = make(map[string]string)
		worksLookupReady = true
		worksLookupReusable = false
		return nil
	}
	worksLookupCache = m
	worksLookupReady = true
	worksLookupReusable = true
	worksLookupBuiltGen = gen
	worksLookupOwnWrites = 0
	defaultLog.Info("works lookup cache: loaded %d works in %s",
		len(m), time.Since(start).Round(time.Millisecond))
	return nil
}

// invalidateWorksLookupCache marks any retained map unusable for a later run.
// SetStore calls it: a map loaded from one store must never serve another
// (test stores can share a generation value).
func invalidateWorksLookupCache() {
	worksLookupMu.Lock()
	defer worksLookupMu.Unlock()
	worksLookupReusable = false
	if worksLookupRefs == 0 {
		stopWorksLookupDropTimerLocked()
		worksLookupCache = nil
		worksLookupReady = false
	}
}

// worksLookupRefs reference-counts concurrent scan runs sharing the works
// lookup cache (audit 2026-07-17 R-4). Guarded by worksLookupMu. Without it,
// the first finishing run's deferred clear dropped the cache under a
// still-running concurrent run, degrading every remaining saveBookToDatabase
// call to an O(N) GetAllWorks scan per book.
var worksLookupRefs int

// AcquireWorksLookupCache registers a scan run with the shared works lookup
// cache. A concurrent run's live map is shared; otherwise a retained map from
// an earlier run is reused when the works generation shows no work row changed
// since it was loaded (see the reuse equation on worksLookupCache); otherwise
// the works table is loaded, cancelably. It returns an error only when ctx was
// canceled during that load, in which case the run is NOT registered and must
// not call ReleaseWorksLookupCache. On success pair it with a deferred
// ReleaseWorksLookupCache.
func AcquireWorksLookupCache(ctx context.Context) error {
	worksLookupMu.Lock()
	defer worksLookupMu.Unlock()
	if worksLookupReady && worksLookupCache != nil {
		worksLookupRefs++
		return nil // already live: populated by a concurrent run
	}
	stopWorksLookupDropTimerLocked()
	if store := getStore(); store != nil && worksLookupReusable && worksLookupCache != nil {
		if cur := store.WorksGeneration(); cur == worksLookupBuiltGen+worksLookupOwnWrites {
			worksLookupReady = true
			worksLookupRefs++
			defaultLog.Info("works lookup cache: reusing %d works from the previous run (no work row changed)",
				len(worksLookupCache))
			return nil
		}
		defaultLog.Info("works lookup cache: works changed since the previous run; reloading")
	}
	if err := initWorksLookupCacheLocked(ctx); err != nil {
		return err
	}
	worksLookupRefs++
	return nil
}

// ReleaseWorksLookupCache decrements the refcount. When the last active scan
// run finishes the map stops serving lookups; a reusable map is retained for
// worksLookupRetainTTL so a restarted run can skip the reload, anything else
// is dropped.
func ReleaseWorksLookupCache() {
	worksLookupMu.Lock()
	defer worksLookupMu.Unlock()
	if worksLookupRefs > 0 {
		worksLookupRefs--
	}
	if worksLookupRefs != 0 {
		return
	}
	worksLookupReady = false
	if !worksLookupReusable || worksLookupCache == nil {
		worksLookupCache = nil
		worksLookupReusable = false
		return
	}
	stopWorksLookupDropTimerLocked()
	epoch := worksLookupDropEpoch
	worksLookupDropTimer = time.AfterFunc(worksLookupRetainTTL, func() {
		worksLookupMu.Lock()
		defer worksLookupMu.Unlock()
		if worksLookupDropEpoch != epoch || worksLookupRefs != 0 {
			return
		}
		worksLookupCache = nil
		worksLookupReady = false
		worksLookupReusable = false
		worksLookupDropTimer = nil
	})
}

// stopWorksLookupDropTimerLocked cancels a pending retained-map drop. Callers
// hold worksLookupMu. Bumping the epoch covers a timer that already fired and
// is waiting on the mutex.
func stopWorksLookupDropTimerLocked() {
	worksLookupDropEpoch++
	if worksLookupDropTimer != nil {
		worksLookupDropTimer.Stop()
		worksLookupDropTimer = nil
	}
}

// lookupWorkID returns the cached workID for (normalizedTitle, authorID), or
// "" if no match. Falls back to a one-shot GetAllWorks() scan when the cache
// isn't live (test paths and any code that calls saveBook outside a
// ScanService-driven scan). A retained, idle map is never consulted here: it
// is only trusted after AcquireWorksLookupCache's generation check.
func lookupWorkID(normalizedTitle string, authorID *int) string {
	key := worksLookupKey(normalizedTitle, authorID)
	worksLookupMu.RLock()
	ready := worksLookupReady
	if ready {
		id, ok := worksLookupCache[key]
		worksLookupMu.RUnlock()
		if ok {
			return id
		}
		return ""
	}
	worksLookupMu.RUnlock()

	// Cache not initialised (test/legacy path) — do the old per-call scan.
	store := getStore()
	if store == nil {
		return ""
	}
	works, err := store.GetAllWorks()
	if err != nil {
		return ""
	}
	for _, w := range works {
		if util.NormalizeString(w.Title) == normalizedTitle &&
			((authorID == nil && w.AuthorID == nil) ||
				(authorID != nil && w.AuthorID != nil && *authorID == *w.AuthorID)) {
			return w.ID
		}
	}
	return ""
}

// rememberCreatedWork records a Work this package just CREATED (a successful
// CreateWork, which bumped the store's works generation once) in the live
// cache so subsequent books resolve it without re-querying, and counts the
// write so the map stays reusable across a restart (see worksLookupOwnWrites).
func rememberCreatedWork(w *database.Work) {
	rememberWork(w, true)
}

// rememberResolvedWork records a Work found by re-query (no write by us, so no
// generation bump to account for).
func rememberResolvedWork(w *database.Work) {
	rememberWork(w, false)
}

func rememberWork(w *database.Work, created bool) {
	if w == nil {
		return
	}
	worksLookupMu.Lock()
	defer worksLookupMu.Unlock()
	if !worksLookupReady || worksLookupCache == nil {
		return
	}
	worksLookupCache[worksLookupKey(util.NormalizeString(w.Title), w.AuthorID)] = w.ID
	if created {
		worksLookupOwnWrites++
	}
}

// skipReason explains why a file was skipped or re-read. It exists so the scan
// summary can report WHICH reason dominated, not just a processed count.
type skipReason int

const (
	reasonUnchanged skipReason = iota // skipped
	reasonCacheOff                    // re-read: cache disabled for the run
	reasonCacheMiss                   // re-read: path absent from the cache
	reasonChanged                     // re-read: mtime or size differs
	reasonDirty                       // re-read: NeedsRescan set
	reasonTooFresh                    // skipped: changed, but inside the rescan-age window
	// re-read: os.Stat failed, which is no evidence the file is unchanged.
	// Added 2026-08-24 with classifySkipBook: the single-file path counted this
	// inline at the call site, which left the rollup with no way to report it.
	reasonStatErr
)

// rescanFreshCutoff returns the mtime at or below which a CHANGED file is
// considered settled enough to re-read. A file whose mtime is strictly greater
// than the cutoff changed too recently and is left alone until it goes quiet.
//
// A non-positive minAgeHours disables the gate, and it returns math.MaxInt64 to
// do it rather than 0: the comparison is `mtime > cutoff`, so the value that
// makes it never fire is the largest one, not the smallest. Returning 0 would
// invert the intent and gate every file with a post-epoch mtime -- i.e. all of
// them.
func rescanFreshCutoff(now time.Time, minAgeHours int) int64 {
	if minAgeHours <= 0 {
		return math.MaxInt64
	}
	return now.Add(-time.Duration(minAgeHours) * time.Hour).Unix()
}

// rescanGateNow is the rescan-age gate as configured at now: its cutoff
// (rescanFreshCutoff) and the MinRescanAgeHours behind it, for the callers that
// log the setting. It is the one place the scanner reads that setting, so the
// walk's ownership check (deferGroupsToOwnership), the run's worker skip check
// and the scan-cache write-back cannot disagree on what "fresh" is.
func rescanGateNow(now time.Time) (cutoff int64, minAgeHours int) {
	minAgeHours = config.AppConfig.MinRescanAgeHours
	return rescanFreshCutoff(now, minAgeHours), minAgeHours
}

// classifySkipFile decides whether a file can be skipped, and says why. The
// order of the checks matters for attribution: a dirty entry whose mtime also
// changed is reported as dirty, because the forced rescan is the reason a
// caller would care about.
//
// freshCutoff is the rescan-age gate (rescanFreshCutoff). It applies to exactly
// ONE branch -- a file that is in the cache, is not flagged for rescan, and has
// changed -- and that narrowness is the whole design:
//
//   - a path with NO cache entry is new and is read immediately, so discovery
//     is never delayed by the gate;
//   - NeedsRescan is checked FIRST, so an explicitly forced per-file rescan
//     bypasses the gate;
//   - a force_update run passes cache == nil, so the gate is never consulted at
//     all on a full sweep.
//
// Those are the two "unless" clauses the gate was specified with, and they are
// satisfied structurally rather than by a flag this function has to be told
// about.
func classifySkipFile(filePath string, mtime int64, size int64, cache map[string]database.ScanCacheEntry, freshCutoff int64) (bool, skipReason) {
	if cache == nil {
		return false, reasonCacheOff
	}
	entry, found := cache[filePath]
	if !found {
		return false, reasonCacheMiss
	}
	if entry.NeedsRescan {
		return false, reasonDirty
	}
	if entry.Mtime != mtime || entry.Size != size {
		// Strictly greater: a file whose mtime is EXACTLY the cutoff has aged
		// the full period and is re-read. Using >= here would hold it one more
		// scan for no reason.
		if mtime > freshCutoff {
			return true, reasonTooFresh
		}
		return false, reasonChanged
	}
	return true, reasonUnchanged
}

// classifySkipBook applies classifySkipFile across every file a book owns and
// skips the book only if EVERY one of them is skippable.
//
// Skipping is per FILE; processing is per BOOK. A book with six files where five
// are unchanged and one changed must still be reprocessed in full, because its
// duration, size and chapter timeline are all functions of the whole set.
// Deciding the other way -- reprocessing only the changed file -- silently
// corrupts exactly the aggregates RecomputeBookAggregates' partial-data rule
// exists to protect.
//
// The file set comes from the WALK (Book.SegmentFiles), never from Book.FilePath.
// That is deliberate and load-bearing: the per-file scan cache is a stepping
// stone to dropping Book.FilePath normalisation entirely, and a rollup that
// grouped by book path would re-introduce the dependency the schema change is
// paying to remove. TestClassifySkipBookIgnoresTheBookPath pins it -- the rollup
// must stay CORRECT when Book.FilePath is stale, empty or wrong, not merely
// avoid mentioning it.
//
// The reported reason is the FIRST file that refused to skip. A book re-read
// because one segment changed is attributed "changed", not to whatever the other
// five happened to be, so the summary names the reason a caller would act on.
//
// stat is injected so the decision is testable without touching a filesystem.
func classifySkipBook(files []string, cache map[string]database.ScanCacheEntry, freshCutoff int64,
	stat func(string) (os.FileInfo, error),
) (bool, skipReason) {
	if len(files) == 0 {
		return false, reasonCacheMiss
	}
	// A cache-disabled run is decided once for the whole book: consulting it per
	// file would report cacheOff N times for one book and inflate the summary.
	if cache == nil {
		return false, reasonCacheOff
	}
	deferred := false
	for _, f := range files {
		fi, err := stat(f)
		if err != nil {
			// A stat failure is no evidence the file is unchanged, so it forces
			// the re-read -- same rule the single-file path already applies.
			return false, reasonStatErr
		}
		skip, reason := classifySkipFile(f, fi.ModTime().Unix(), fi.Size(), cache, freshCutoff)
		if !skip {
			return false, reason
		}
		// tooFresh also skips, but it means "changed, come back later" rather
		// than "nothing to do". Collapsing it into unchanged here would hide
		// deferred work in the skip total -- and the run summary breaks the two
		// apart precisely so a library that is churning does not read as a
		// cache doing its job.
		if reason == reasonTooFresh {
			deferred = true
		}
	}
	if deferred {
		return true, reasonTooFresh
	}
	return true, reasonUnchanged
}

// scannedNameIdentifiers reads an ASIN and an ISBN out of the names of the
// book's files and its folder (internal/nameident), and an ASIN out of a
// ripper's tag in its file, or nil when there are none. The result is stored as
// Book.NameIdentifiers and never as the book's ASIN/ISBN: a name or a ripper's
// tag is evidence of an edition, not proof of one. A tag and a name that
// disagree name no ASIN.
func scannedNameIdentifiers(b *Book) *database.NameIdentifiers {
	paths := append(slices.Clone(scanFileSetFor(b)), b.FilePath)
	f := nameident.Extract(paths...)
	switch {
	case b.FileTagASIN == "" || b.FileTagASIN == f.ASIN:
	case f.ASIN == "":
		f.ASIN, f.ASINSource = b.FileTagASIN, nameident.SourceFileTag
	default:
		f.ASIN, f.ASINSource = "", ""
	}
	if f.Empty() {
		return nil
	}
	return &database.NameIdentifiers{ASIN: f.ASIN, ASINSource: f.ASINSource, ISBN13: f.ISBN13, ISBNSource: f.ISBNSource}
}

// scanFileSetFor returns every file the scan considers part of this book.
//
// SegmentFiles is the walk's own grouping and is the authority when present. It
// is used in preference to Book.FilePath on purpose: see classifySkipBook.
func scanFileSetFor(b *Book) []string {
	if len(b.SegmentFiles) > 0 {
		return b.SegmentFiles
	}
	if b.FilePath == "" {
		return nil
	}
	return []string{b.FilePath}
}

// recordSkipDecision counts one classifySkipFile verdict.
func recordSkipDecision(reason skipReason) {
	switch reason {
	case reasonUnchanged:
		skipUnchangedCount.Add(1)
	case reasonTooFresh:
		skipTooFreshCount.Add(1)
	case reasonCacheOff:
		readCacheOffCount.Add(1)
	case reasonCacheMiss:
		readCacheMissCount.Add(1)
	case reasonChanged:
		readChangedCount.Add(1)
	case reasonDirty:
		readDirtyCount.Add(1)
	case reasonStatErr:
		readStatErrCount.Add(1)
	}
}

// isExcludedPath checks whether a path matches any configured exclude pattern,
// or is a file the app was still making.
func isExcludedPath(path string) bool {
	if audioext.IsScratch(path) {
		return true
	}
	for _, pattern := range config.AppConfig.ExcludePatterns {
		if pattern == "" {
			continue
		}
		if matched, err := filepath.Match(pattern, filepath.Base(path)); err == nil && matched {
			return true
		}
		if matched, err := filepath.Match(pattern, path); err == nil && matched {
			return true
		}
	}
	return false
}

// Book represents an audiobook file
type Book struct {
	FilePath  string
	Title     string
	Author    string
	Series    string
	Position  int
	Format    string
	Duration  int
	Narrator  string
	Language  string
	Publisher string
	// Description is the file's own blurb (metadata.Metadata.BookDescription).
	// It only ever fills a book that has none.
	Description string
	// Year is the release year the AI filename parse returned, and nothing
	// else sets it: the scan derives no year of its own. Only the queued
	// library.ai-parse saver (saveAIFieldsToPrimary) reads it, as a gap-fill
	// of audiobook_release_year. saveBookToDatabase ignores it.
	Year int
	// AIConfidence is the model's self-reported confidence (high, medium, low,
	// or empty) for the AI parse that filled this book. Only the queued
	// library.ai-parse saver reads it, to tag the change-history source.
	AIConfidence     string
	BookOrganizerID  string // Embedded AUDIOBOOK_ORGANIZER_ID for re-linking
	ASIN             string
	FileTagASIN      string // A ripper's ASIN tag: search evidence, never the book's ASIN
	OpenLibraryID    string
	HardcoverID      string
	SegmentFiles     []string // For multi-file books grouped by album in mixed directories
	GoogleBooksID    string
	FileHash         string            // Pre-computed hash from ProcessFile (avoids double-read)
	SegmentHashes    map[string]string // filePath→hash written back by saveBookToDatabase dedup loop
	LibraryState     string            // If set, overrides the default "imported" state in saveBookToDatabase
	SourceImportPath string            // Top-level import path this file was discovered in; set by scan_service

	// fileMediaInfo is the media info ProcessFile already read from FilePath
	// (single-file books only; nil otherwise). createSingleFileBookFile hands
	// it to the book_file row builder so the row gets the duration and codec
	// this scan already paid for, instead of Duration 0 and no codec.
	fileMediaInfo *mediainfo.MediaInfo

	// sharesDirectory marks a multi-file book that is one of SEVERAL books
	// found in the same directory (markSharedDirectory, and the
	// oversized-directory sub-grouping). Such a book keeps its FilePath on its first
	// file instead of being normalized to the directory: normalizing would
	// give every sub-group the same FilePath, and a directory path claimed by
	// several books is one the organizer would move wholesale.
	sharesDirectory bool

	// looseIn is set on a single-file book whose folder has others named like it
	// but for a number (markLoosePieces).
	looseIn *pieceGroup

	// timeRangeName is set on a book put together from a splitting tool's
	// pieces (timeRangeBooks): the recording's name as the piece names give
	// it. timeRange is set on every such book, named or not.
	timeRange     bool
	timeRangeName string

	// discWork is set on a book put together from sibling disc folders
	// (joinDiscFolders): the folder that names the work, which is never one of
	// the disc folders.
	discWork string

	// copyPaths is set on a book whose folder holds the same recording again
	// in another cut (splitWholeCopies): the other copy's files. The save links
	// the two as versions.
	copyPaths []string

	// directoryFiles is, for a directory-shaped book (FilePath is the folder,
	// no SegmentFiles), the audio files of that folder this scan decided to
	// claim, in the order the walk handed them over. It is the filtered list:
	// the walk leaves out files of an unfinished torrent and, when Deluge
	// could not be asked, files written moments ago (partial_downloads.go),
	// and a book that re-listed its folder with os.ReadDir would mint
	// book_file rows for exactly the files that guard held out. Everything
	// that enumerates a directory book's files -- scannedFilesOf, the row
	// minting, the first-file metadata read -- reads this instead. nil on any
	// other book, and on a directory book built outside groupFilesIntoBooks,
	// where the folder is listed as it always was.
	directoryFiles []string

	// folderParse holds the identity values this scan took from the folder
	// parse (metadata.ExtractMetadataFromFolderWith via AssembleBookMetadataWith), so
	// a rescan of an EXISTING row never takes them (folderDerivedLocks).
	folderParse folderParsed
	// positionFromTitle is true when Position was read off the title
	// (seriesFromTitle), not from a tag or the folder parse: a row whose
	// title is held holds that position too (folderDerivedLocks).
	positionFromTitle bool
	// positionTagged is true when Position is from the file's tag for the
	// number. albumTag is the file's album tag. Both say whether a book already
	// in the library may take the number (scannedIdentity.numbers).
	positionTagged bool
	albumTag       string

	// chapterSequence marks a book consolidateChapterGroups built from one
	// chapter key, three or more files, every file short. That is proof it is
	// one work rather than an author shelf, so createBookFilesForBookWithAudio's
	// maxDirectoryBookFiles backstop does not apply to it.
	chapterSequence bool

	// handBack is set on a book deferGroupsToOwnership handed back to the
	// existing book that owns its files: the book the save must resolve, or
	// refuse the part (handBackTarget). Zero on every other book.
	handBack handBackTarget

	// besideHeld is set on the own files of a book whose folder also holds files
	// the scan held back (ownFilesBook): the folder's first file may be one of
	// those, so it is not read for this book.
	besideHeld bool

	// rowSnaps is the scanner's snapshot of each book row it holds the scan
	// lock for (scan_book_lock.go), keyed by row ID: taken under the lock
	// before the tag read and refreshed after every write the scanner makes,
	// so the rescan merge can tell another writer's change from its own.
	rowSnaps map[string]rowSnap
	// createdRowID is the row THIS scan created for the book (CreateBook in
	// saveBookToDatabase). The inline AI phase re-saves a new import through
	// saveBookToDatabase, which then finds that row; it is a new import, so
	// the identity hold (holdIdentityForExisting) does not apply to it.
	createdRowID string
	// firstScanned is what this scan first read for the book's identity,
	// before a hold replaced it with the row's values; a later save of the
	// same book (the inline AI phase) proposes against it
	// (scannedIdentityFor).
	firstScanned *scannedIdentity
	// scanLockExtra lists rows a previous attempt at this book discovered
	// mid-save without holding their lock; the restart locks them up front.
	scanLockExtra []string
	// newRowID is the id a row this scan creates for the book is created
	// under. It is minted once, before the book is locked, and is in every
	// lock set the scanner takes for the book (resolveScanLockSet), so the
	// new row is held (its core ref and its scan lock) from before it exists:
	// no other run can list and lock it while the scan is still writing it,
	// and the rows CreateBook stages with it (its ident: rows) are written
	// under its lock. Cleared once the row is created.
	newRowID string
}

// ScanDirectory scans the given directory for audiobook files.
// If scanLog is nil, a default logger is used.
func ScanDirectory(ctx context.Context, rootDir string, scanLog logger.Logger) ([]Book, error) {
	return ScanDirectoryParallel(ctx, rootDir, 1, scanLog)
}

// incrScanFailCount bumps filePath's scan-fail counter after a failed read.
// The quarantine service quarantines a book whose counter reaches its
// threshold, so an increment that never lands disables auto-quarantine for
// that file. It used to sit unguarded inline: an error was logged, but a
// panic out of the store call crashed the process mid-scan.
func incrScanFailCount(filePath string, scanLog logger.Logger) {
	callScanFailStore("IncrScanFailCount", filePath, scanLog,
		&scanFailCountErrCount, &scanFailIncrPanicCount,
		"auto-quarantine will not see this failure",
		func(s scannerStore, key string) error {
			_, err := s.IncrScanFailCount(key)
			return err
		})
}

// resetScanFailCount clears filePath's scan-fail counter after a successful
// parse, so transient failures do not accumulate toward auto-quarantine.
//
// Until 2026-10-03 this ran inside `defer func() { recover() }()` with the
// error discarded, so a panic and an error were both silent while the
// increment beside it logged. A reset that never lands is not harmless: the
// file's earlier failures keep counting, and enough later transient ones
// quarantine a file that parses.
func resetScanFailCount(filePath string, scanLog logger.Logger) {
	callScanFailStore("ResetScanFailCount", filePath, scanLog,
		&scanFailResetErrCount, &scanFailResetPanicCount,
		"earlier failures keep counting toward auto-quarantine",
		func(s scannerStore, key string) error {
			return s.ResetScanFailCount(key)
		})
}

// callScanFailStore runs one scan-fail counter write for filePath against the
// package store, keyed by database.ScanFailKey -- the same function the
// quarantine service reads with, so the writer and the reader cannot diverge.
//
// An error is logged (sampled) with consequence and counted in errCount; the
// counters feed the run summary.
//
// A panic is recovered, logged (sampled) and counted in panicCount, never
// swallowed. The recover is needed: there are two demonstrated panic sources
// at these calls and no worker-level recover in ProcessBooksParallel above
// them, so an unguarded panic here takes down the whole process. It does not
// keep a scan alive on a closed store -- the scan's next unguarded store call
// still panics, which is correct -- it keeps a best-effort counter write from
// being that call, and makes the failure visible either way:
//   - "pebble: closed": PebbleStore's counter methods are raw db.Set/Delete
//     calls, which panic when the store was closed under a still-running scan
//     (observed in the test suite, audit 2026-09).
//   - test fakes that embed a nil scannerStore and do not implement the
//     method; the call then dereferences the nil interface.
//
// It is the same logging recover writeBackScanCache uses.
func callScanFailStore(op, filePath string, scanLog logger.Logger, errCount, panicCount *atomic.Int64,
	consequence string, call func(s scannerStore, key string) error) {
	defer func() {
		if r := recover(); r != nil {
			warnSampled(panicCount, scanLog, "%s for %s recovered from panic: %v", op, filePath, r)
		}
	}()
	gs := getStore()
	if gs == nil {
		return
	}
	if err := call(gs, database.ScanFailKey(filePath)); err != nil {
		warnSampled(errCount, scanLog, "%s failed for %s: %v (%s)", op, filePath, err, consequence)
	}
}

// writeBackScanCache stamps the scan cache for filePath so the next incremental
// scan can skip it.
//
// This replaces two inlined copies, which were similar but NOT identical: the
// main path abandoned the write on three conditions (stat, lookup, no row)
// while the suspicious-file path had only two, because it reused an os.FileInfo
// its enclosing scope had already taken. They also recovered differently -- the
// suspicious-file copy used a bare `defer func() { recover() }()` that swallowed
// the panic, the main one logged it. Unifying keeps the logging recover.
//
// fi is the FileInfo the caller already holds, or nil to stat internally. The
// suspicious-file path MUST pass its own, and this is not an optimisation.
// That path stats a file, finds it under the minimum-size threshold, marks it
// LibraryState="suspicious", and then hashes the whole file -- a wide window in
// which a still-downloading file can grow past the threshold. Stamping the
// cache with a re-stat's POST-growth mtime/size makes the next scan's
// classifySkipFile (which compares only NeedsRescan/Mtime/Size, never
// LibraryState) skip the file, so it stays flagged suspicious permanently.
// Stamping the size the decision was actually made on leaves a mismatch, the
// next scan re-reads, and the flag clears itself. Partially-written files are
// not hypothetical here: 41.8% of book_file rows have no bytes.
//
// The three causes are counted individually because the fixes differ and the
// volumes differ by orders of magnitude: a stat error is a race with a moving
// file, a lookup error is a store problem, and "no row" is structural --
// saveBookToDatabase returns early without creating a row for a file that
// duplicates an already-version-linked book, so those paths can NEVER acquire a
// cache entry no matter how many times they are scanned. Only the last is
// self-perpetuating, and it selects for exactly the files that are most
// expensive to process.
func writeBackScanCache(filePath string, fi os.FileInfo, scanLog logger.Logger) {
	writeBackScanCacheForRun(filePath, fi, scanLog, nil)
}

func writeBackScanCacheForRun(filePath string, fi os.FileInfo, scanLog logger.Logger, notices *FileFailures) {
	// Recover guard: getStore() may return a non-nil interface wrapping a nil
	// concrete pointer (happens in tests).
	defer func() {
		if r := recover(); r != nil {
			// Sampled: if getStore() ever returns a non-nil interface wrapping
			// a nil pointer this fires once per file, and an unsampled Warn
			// across a 44k-file library buries everything else in the log.
			warnSampled(&scanCachePanicCount, scanLog, "scan cache update recovered from panic: %v", r)
		}
	}()

	store := getStore()
	if store == nil {
		return
	}

	if fi == nil {
		var statErr error
		fi, statErr = os.Stat(filePath)
		if statErr != nil {
			warnSampled(&scanCacheStatErrCount, scanLog,
				"scan cache write-back skipped for %s: stat failed: %v (file will be re-read next scan)", filePath, statErr)
			return
		}
	}

	dbBook, dbErr := store.GetBookByFilePath(filePath)
	if dbErr != nil {
		warnSampled(&scanCacheLookupErrCount, scanLog,
			"scan cache write-back skipped for %s: book lookup failed: %v (file will be re-read next scan)", filePath, dbErr)
		return
	}
	if dbBook == nil {
		// Not an error, and deliberately not warnSampled: on a library with
		// many duplicate files this is the common case, not the exception. The
		// count lands in the run summary instead.
		scanCacheNoRowCount.Add(1)
		notices.notice("no book row for scan-cache update", filePath)
		scanLog.Debug("scan cache: no book row for %s", filePath)
		return
	}

	if uerr := store.UpdateScanCache(dbBook.ID, fi.ModTime().Unix(), fi.Size()); uerr != nil {
		// Silent failure meant the file was re-hashed every scan forever (H5).
		warnSampled(&scanCacheUpdateErrCount, scanLog,
			"UpdateScanCache failed for %s: %v (file will be re-hashed next scan)", filePath, uerr)
		return
	}

	// Re-arm NeedsRescan when the file is still inside the rescan-age window.
	//
	// UpdateScanCache CLEARS NeedsRescan by design. Without this, the
	// rescan-age gate would introduce a regression in exactly the population it
	// exists to protect: a file discovered part-way through being written is a
	// cache MISS, so it is read immediately and a row is created from whatever
	// bytes existed at that moment; when the write finishes, the mtime change
	// makes it reasonChanged, and the gate would then defer that half-written
	// row for a full period. Before the gate that case self-healed on the very
	// next scan.
	//
	// reasonDirty is checked before the gate, so NeedsRescan is the one
	// existing mechanism that already means "read this again regardless". This
	// covers both halves -- the row just created for a fresh file, and a
	// re-read of a file that is STILL moving -- because every processed file
	// reaches this same write-back.
	//
	// A multi-file book's path is its DIRECTORY, and a directory's mtime moves
	// whenever anything in it is created or renamed (a cover written, a tag
	// write-back's temp-file rename, organize), not when the audio is still
	// being written. Re-arming on it kept books flagged for days after our own
	// writes and pulled their folders back into every scan (prod 2026-12-20:
	// ~40.6k flagged books). Such a book is re-armed from its segments' own
	// mtimes instead (writeBackSegmentScanCache).
	if fi.IsDir() {
		return
	}
	if cutoff, _ := rescanGateNow(time.Now()); fi.ModTime().Unix() > cutoff {
		if merr := store.MarkNeedsRescan(dbBook.ID); merr != nil {
			// Not silent: losing this leaves a still-changing file gated for a
			// full period on half-written metadata, which is the precise
			// failure the re-arm exists to prevent.
			warnSampled(&scanCacheRearmErrCount, scanLog,
				"MarkNeedsRescan failed for %s: %v (a still-changing file may be deferred by the rescan-age gate)", filePath, merr)
			return
		}
		scanCacheRearmCount.Add(1)
	}
}

// bookSizeOf is the size the suspicious-file guard judges a scanned book by:
// its own file for a single-file book, the sum of every segment that stats
// for a segment-list book. fi is the stat of the book's FilePath.
func bookSizeOf(book Book, fi os.FileInfo) int64 {
	if len(book.SegmentFiles) <= 1 {
		return fi.Size()
	}
	var total int64
	for _, seg := range book.SegmentFiles {
		if sfi, err := os.Stat(seg); err == nil {
			total += sfi.Size()
		}
	}
	return total
}

// fileScanCacheStamper is the per-file scan-cache writer (the store's
// UpdateBookFileScanCache). It is asserted, not part of scannerStore, so the
// many scanner test fakes need not grow a method they never exercise.
type fileScanCacheStamper interface {
	UpdateBookFileScanCache(filePath string, mtime, size int64) (bool, error)
}

var (
	segmentStampCount     atomic.Int64 // multi-file segments stamped after processing
	segmentStampFreshSkip atomic.Int64 // left unstamped: still inside the rescan-age window
	segmentStampErrCount  atomic.Int64 // stat or store failure stamping a segment
)

// writeBackSegmentScanCache stamps the scan cache of every segment file of a
// multi-file book the scan just processed.
//
// writeBackScanCache stamps only the book row's path, which for a multi-file
// book is its DIRECTORY, and mirrors that stamp onto a file row only for a
// single-file book. The cache the walk reads is per FILE (GetScanCacheMap is
// built from book_file rows), so no segment of a multi-file book ever got a
// stamp: every discovery pass saw all of them as "new" and queued the whole
// folder again. On prod 2026-12-20 one incremental scan re-queued ~298k files,
// ~230k of them under the library folder, none of which had changed.
//
// A segment still inside the rescan-age window is left unstamped, and the
// book (at bookPath) is re-armed with MarkNeedsRescan, so the next scan walks
// its folder and reads it again: the same "it may still be being written"
// handling the single-file write-back gives a fresh file. Whether a book is
// re-armed is decided by its segments' mtimes, never its directory's.
func writeBackSegmentScanCache(bookPath string, paths []string, scanLog logger.Logger) {
	store := getStore()
	st, ok := store.(fileScanCacheStamper)
	if !ok {
		return
	}
	cutoff, _ := rescanGateNow(time.Now())
	fresh := false
	defer func() {
		if !fresh {
			return
		}
		b, err := store.GetBookByFilePath(bookPath)
		if err != nil || b == nil {
			return
		}
		if err := store.MarkNeedsRescan(b.ID); err != nil {
			warnSampled(&scanCacheRearmErrCount, scanLog,
				"MarkNeedsRescan failed for %s: %v (a still-changing segment may be deferred by the rescan-age gate)", bookPath, err)
			return
		}
		scanCacheRearmCount.Add(1)
	}()
	trash := trashedOwners{}
	for _, path := range paths {
		fi, err := os.Stat(path)
		if err != nil {
			segmentStampErrCount.Add(1)
			continue
		}
		if left, err := trash.rowAt(store, path); left || err != nil {
			if err != nil {
				segmentStampErrCount.Add(1)
			}
			continue
		}
		if fi.ModTime().Unix() > cutoff {
			segmentStampFreshSkip.Add(1)
			fresh = true
			continue
		}
		if _, err := st.UpdateBookFileScanCache(path, fi.ModTime().Unix(), fi.Size()); err != nil {
			warnSampled(&segmentStampErrCount, scanLog,
				"scan cache: could not stamp segment %s: %v (it will be queued again next scan)", path, err)
			continue
		}
		segmentStampCount.Add(1)
	}
}

// readScanDir lists a folder whose files a scan is about to group. A seam for
// the unreadable-folder test, which root's permissions would defeat.
var readScanDir = os.ReadDir

// ScanDirectoryParallel scans directory with parallel workers for improved performance.
// If scanLog is nil, a default logger is used.
func ScanDirectoryParallel(ctx context.Context, rootDir string, workers int, scanLog logger.Logger) ([]Book, error) {
	if scanLog == nil {
		scanLog = logger.New("scanner")
	}
	if workers < 1 {
		workers = 1
	}

	scanLog.Info("Scanning for audiobook files (using %d workers)...", workers)

	// Files that belong to a torrent still downloading are left out of the walk
	// (partial_downloads.go). A scan run carries the tally and the one torrent
	// fetch on ctx; a direct caller (the folder watcher, library.import) gets
	// its own and reports it when this walk ends.
	ctx, deferrals, ownDeferrals := withScanDeferrals(ctx)
	deferrals.ensureFetched(ctx, scanLog, func() []string {
		return unfinishedGuardRoots(scanLog)
	})
	unfinished := deferrals.unfinished()
	// The walk root's symlink-resolved form, taken once, so each directory the
	// walk reaches is matched without a resolution of its own.
	var resolvedRootDir string
	if unfinished != nil {
		if r, rerr := pathutil.ResolveExistingPrefix(rootDir); rerr == nil {
			resolvedRootDir = r
		}
	}
	if ownDeferrals {
		defer deferrals.reportSummary(scanLog)
	}

	// Counted on this call's own counters, not package globals: a concurrent
	// walk must not add its refusals to this one's summary.
	ctx, walkCounts := withScanRunCounters(ctx)
	defer func() {
		if d := walkCounts.oversizedGroups.Load(); d > 0 {
			scanLog.Warn("scan walk summary: %d same-title group(s) in oversized directories were not imported (%d files): "+
				"neither a proven single book (every file short) nor a proven shelf (every file long); see the per-group warnings",
				d, walkCounts.oversizedFiles.Load())
		}
		if d := walkCounts.groupsDeferred.Load(); d > 0 {
			scanLog.Info("scan walk summary: %d grouped book(s) (%d files) were not applied because their files already belong to separate books; "+
				"the books owning their files were scanned on their own, %d file(s) no one book owns were left unimported until the folder has one owner, "+
				"and the folders are candidates for the fragment-consolidation repair (up to %d listed above)",
				d, walkCounts.groupsDeferredFiles.Load(), walkCounts.groupsDeferredUnimported.Load(), MaxFileFailureSamples)
		}
	}()

	// Collect all directories first
	var dirs []string
	visitedInodes := make(map[uint64]struct{})
	var visitedMu sync.Mutex

	// walkErrCount tallies non-fatal walk/read/stat failures so dropped
	// subtrees are visible in the scan summary instead of silent
	// (audit 2026-07-17 R-5/M8). Atomic: ReadDir failures occur in workers.
	var walkErrCount atomic.Int64

	// dirsFound / dirsScanned / filesScanned drive the liveness checkpoints
	// below. Every phase of this function used to run silently; see the
	// comments at each UpdateProgress call for why that killed the 2026-08-16
	// rescan.
	//
	// Directory counters alone are not sufficient: a library kept as one flat
	// folder of tens of thousands of files has exactly one directory, so the
	// per-directory checkpoints fire once, at the end. filesScanned is what
	// covers that shape.
	var dirsFound atomic.Int64
	var dirsScanned atomic.Int64
	var filesScanned atomic.Int64

	// Operators with unusually slow storage can widen the interval; 0 or unset
	// means the default.
	every := config.AppConfig.ScanProgressEvery
	if every <= 0 {
		every = scanProgressEvery
	}

	registerDirectory := func(path string, info os.FileInfo) bool {
		if info == nil {
			return false
		}
		statInfo, err := os.Stat(path)
		if err != nil {
			walkErrCount.Add(1)
			scanLog.Warn("scan walk: cannot stat %s: %v (subtree skipped)", path, err)
			return false
		}
		if !statInfo.IsDir() {
			return false
		}
		inode, ok := getInode(statInfo)
		if !ok {
			dirs = append(dirs, path)
			return true
		}
		visitedMu.Lock()
		defer visitedMu.Unlock()
		if _, seen := visitedInodes[inode]; seen {
			scanLog.Warn("potential symlink loop detected, skipping already visited directory: %s", path)
			return false
		}
		visitedInodes[inode] = struct{}{}
		dirs = append(dirs, path)
		return true
	}

	// Built once from the process config, exactly as the count walk in
	// service.go does. The two walks MUST agree on what they skip: if the
	// counter walks a subtree discovery skips, the progress denominator counts
	// files that will never be scanned and the bar can never reach 100%.
	app := appdirs.Current()
	directOnly, _ := ctx.Value(pendingDirectOnly{}).(bool)
	// onlyFile is rootDir when a person named one file: its folder is listed, and
	// everything beside it is passed over.
	onlyFile := ""
	if fi, serr := os.Stat(rootDir); serr == nil && fi.Mode().IsRegular() {
		onlyFile = filepath.Clean(rootDir)
		dirs = []string{filepath.Dir(onlyFile)}
	}
	err := filepath.WalkDir(rootDir, func(path string, d fs.DirEntry, err error) error {
		// Abort discovery promptly on cancellation. This walk visits every
		// directory under an import root (11,998 of them under one prod root),
		// so without this check a scan cancelled mid-discovery keeps walking for
		// minutes — long past the registry's abandon grace. Returning the ctx
		// error stops WalkDir and propagates via the `if err != nil` return
		// below. Root cause of the 2026-09-06 stand-down failure: a resumed scan
		// cancelled during this phase ran ~9 min before the outer folder loop's
		// ctx check could fire, so the stand-down abandoned it and hung.
		if cerr := ctx.Err(); cerr != nil {
			return cerr
		}
		if err != nil {
			if path == rootDir {
				return err
			}
			walkErrCount.Add(1)
			scanLog.Warn("scan walk: error at %s: %v (subtree skipped)", path, err)
			return nil
		}
		if directOnly && path != rootDir {
			if d.IsDir() {
				return filepath.SkipDir
			}
			if d.Type()&os.ModeSymlink != 0 {
				return nil
			}
		}
		info, err := d.Info()
		if err != nil {
			walkErrCount.Add(1)
			scanLog.Warn("scan walk: cannot read entry info for %s: %v (entry skipped)", path, err)
			return nil
		}
		if info.Mode()&os.ModeSymlink != 0 {
			// A link into a folder whose torrent is still downloading is not
			// walked either (the link's target is resolved for the check).
			if unfinished.covers(path) {
				deferrals.notePartial(path, true)
				return nil
			}
			// Symlinked directories are registered for scanning. Non-directory
			// symlinks return false and are intentionally ignored; stat
			// failures are warn-logged + counted inside registerDirectory (M8).
			_ = registerDirectory(path, info)
			return nil
		}
		if d.IsDir() && unfinished.coversWalkedDir(path, rootDir, resolvedRootDir) {
			// The folder of a torrent still below 100%: nothing under it is read
			// until the torrent finishes.
			deferrals.notePartial(path, true)
			return filepath.SkipDir
		}
		if d.IsDir() {
			// Generalises what used to be a single hard-coded `.failed` check.
			// The app keeps its own state inside the library tree (.backups,
			// .itunes-writeback, .failed), and naming them one at a time meant
			// every new hidden directory had to remember to add itself to a
			// list it did not know existed.
			if pathutil.ShouldSkipDir(rootDir, path, app) {
				return filepath.SkipDir
			}
			if !registerDirectory(path, info) {
				return filepath.SkipDir
			}
			// Checkpoint during discovery. Until 2026-08-16 this walk ran
			// start-to-finish without a single UpdateProgress, so on a large
			// import root it looked identical to a hung process: the caller
			// had logged "Scanning folder N/M" and then went quiet for as long
			// as the walk took. The stuck-op watchdog kills an operation after
			// ProgressTimeout (5m) of silence, which is exactly how the
			// 2026-08-16 rescan died -- mid-walk of a folder holding 17,469
			// books, with the process demonstrably busy the whole time.
			//
			// The total is genuinely unknown while discovering, so report an
			// INDETERMINATE total (0). The UI renders total<=0 as an animated
			// bar plus the count from the message, instead of a determinate bar
			// pinned at 100% (which is what total==current produced until
			// 2026-09-09). total=0 still touches the watchdog liveness clock
			// (reporter_db.UpdateProgress stamps it before reading any value),
			// so the anti-hang guarantee above is preserved.
			if n := int(dirsFound.Add(1)); n%every == 0 {
				scanLog.UpdateProgress(n, 0, fmt.Sprintf("Discovering folders: %d found (%s)", n, filepath.Base(path)))
			}
		}
		return nil
	})
	if err != nil {
		return nil, err
	}

	// Parallel scan of directories
	var mu sync.Mutex
	var books []Book
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, workers)

	// listDir lists the audio files directly in one folder that this scan may
	// claim. A folder that cannot be read is counted and logged.
	listDir := func(scanDir string) ([]string, error) {
		entries, err := readScanDir(scanDir)
		if err != nil {
			walkErrCount.Add(1)
			scanLog.Warn("scan walk: cannot read directory %s: %v (directory skipped)", scanDir, err)
			return nil, err
		}

		// The directory's resolved form is taken once, so each file below is
		// matched against the unfinished torrents without its own resolve.
		var resolvedDir string
		if unfinished != nil {
			if r, rerr := pathutil.ResolveExistingPrefix(scanDir); rerr == nil {
				resolvedDir = r
			}
		}

		// Collect all supported audio files in this directory
		var audioFiles []string
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			path := filepath.Join(scanDir, entry.Name())
			if onlyFile != "" && path != onlyFile || isExcludedPath(path) {
				continue
			}
			ext := strings.ToLower(filepath.Ext(path))
			if slices.Contains(config.AppConfig.SupportedExtensions, ext) {
				if takenOffItsBook(getStore(), path, entry, scanLog) {
					continue
				}
				// A file of a torrent still below 100% is skipped before any
				// tag read or scan-cache entry, so it is read afresh by the
				// first scan after the torrent finishes.
				if unfinished.coversEntry(path, resolvedDir, entry) {
					deferrals.notePartial(path, false)
					continue
				}
				// Deluge could not be asked: a file written moments ago may be
				// a download in flight, so it waits for the next scan.
				if deferrals.holdRecent(entry) {
					deferrals.noteRecent(path)
					continue
				}
				audioFiles = append(audioFiles, path)
			}
		}
		return audioFiles, nil
	}

	// Sibling disc folders are one unit of work, so one worker sees the whole
	// book (disc_folders.go).
	//
	// rootSetErr is set when rootDir is itself a folder of a set that could not
	// be read whole. Nothing was read then, so the scan fails and a queued
	// folder is tried again.
	var rootSetErr error
	units := [][]string{dirs}
	if onlyFile == "" {
		units = scanUnits(ctx, rootDir, dirs, func(dir string) bool {
			return !unfinished.covers(dir) && !pathutil.ShouldSkipDir(filepath.Dir(dir), dir, app)
		})
	}
	for _, unit := range units {
		// Stop dispatching new per-directory work once cancelled, mirroring
		// ProcessBooksParallel's guard. Combined with the worker-start check
		// below, a cancelled scan drains the in-flight workers and returns
		// within ~one directory instead of scanning all of them.
		if ctx.Err() != nil {
			break
		}
		scanDir := unit[0]
		wg.Go(func() {
			semaphore <- struct{}{} // Acquire
			defer func() {
				<-semaphore // Release
				// Checkpoint per completed directory. This is the long phase
				// -- it stats and group-detects every audio file under each
				// directory -- and it reported nothing at all until
				// 2026-08-16. Unlike the discovery walk above, the denominator
				// is known here, so this is real progress rather than a
				// growing count.
				if n := int(dirsScanned.Add(1)); n%every == 0 || n == len(units) {
					scanLog.UpdateProgress(n, len(units),
						fmt.Sprintf("Scanning folders: %d/%d (%s)", n, len(units), filepath.Base(scanDir)))
				}
			}()

			// A worker that started queuing before cancellation returns without
			// doing the (expensive) per-directory tag read; the deferred release
			// still runs.
			if ctx.Err() != nil {
				return
			}

			// One list per folder of the unit: a set of sibling disc folders is
			// read together, any other folder on its own.
			lists := make([][]string, 0, len(unit))
			for _, dir := range unit {
				if ctx.Err() != nil {
					return
				}
				audioFiles, err := listDir(dir)
				if err != nil {
					// The folders of a set are pieces of one book. Read without
					// one of them, the rest would be saved as a book each or as
					// a book with a hole, so the set waits for the next scan.
					if len(unit) > 1 {
						scanLog.Warn("scan walk: %d sibling folders of %s left for the next scan", len(unit), filepath.Dir(dir))
					}
					if len(unit) > 1 && slices.Contains(unit, rootDir) {
						mu.Lock()
						rootSetErr = fmt.Errorf("read a sibling folder of %s: %w", rootDir, err)
						mu.Unlock()
					}
					return
				}
				lists = append(lists, audioFiles)
			}

			// Group files into logical books using album tags.
			//
			// The per-file checkpoint is what keeps a single-huge-directory
			// library alive: with one directory the per-directory counters
			// above fire once, at the very end, so this callback is the only
			// thing reporting during what may be hours of tag reading.
			noteFile := func() {
				if n := int(filesScanned.Add(1)); n%every == 0 {
					// Indeterminate total (0): the file count for this phase is
					// not a bounded denominator (it is still climbing), so the UI
					// shows an animated bar + the count rather than a bar pinned
					// at 100% from total==current. See the discovery-phase note.
					scanLog.UpdateProgress(n, 0,
						fmt.Sprintf("Reading tags: %s%d files (%s)", scanModeLead(ctx), n, filepath.Base(scanDir)))
				}
			}
			var localBooks []Book
			if joined, ok := joinDiscFolders(ctx, unit, lists, noteFile); ok {
				localBooks = []Book{joined}
			} else {
				for _, audioFiles := range lists {
					localBooks = append(localBooks, groupFilesIntoBooks(ctx, audioFiles, noteFile)...)
				}
			}

			localBooks = readRefusedAsOwners(ctx, localBooks)

			// Merge results
			if len(localBooks) > 0 {
				mu.Lock()
				books = append(books, localBooks...)
				mu.Unlock()
			}
		})
	}

	wg.Wait()

	// A cancelled discovery pass returns the ctx error rather than a partial
	// book set: the caller (scanFolder) treats a scan error as "do not
	// auto-organize", and the run unwinds so the registry sees a clean cancel.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	if rootSetErr != nil {
		return nil, rootSetErr
	}

	// Surface dropped-subtree count in the scan summary (R-5): each failure was
	// warn-logged above, but a single aggregate makes a mass-failure obvious.
	if n := walkErrCount.Load(); n > 0 {
		scanLog.Warn("scan walk summary: walk_errors=%d (directories or entries skipped due to I/O errors; library may be undercounted)", n)
	}

	// Prevention post-pass: groupFilesIntoBooks runs per-leaf-dir, so a book laid
	// out as one chapter per "<prefix> - N" subdir shatters into one book per
	// chapter. Coalesce those siblings into one multi-file book before persisting.
	// Path-based + prefix⊆parent guard; gated OFF by default (see CoalesceShatteredSiblings).
	if config.AppConfig.CoalesceShatteredSiblings {
		before := len(books)
		books = coalesceShatteredSiblings(ctx, books)
		if len(books) != before {
			logger.InfoCtx(ctx, "scanner shattered-sibling coalesce", "books_before", before, "books_after", len(books))
		}
	}

	return onePerOwner(books), nil
}

// scannedBookDuration is the duration a scan may write to Book.Duration from mi:
// the one read from the audio stream, and none when it is absent or only an
// estimate.
func scannedBookDuration(mi *mediainfo.MediaInfo) (sec int, ok bool) {
	if mi == nil || mi.Duration <= 0 || mi.DurationEstimated {
		return 0, false
	}
	return mi.Duration, true
}

// newFileHasNoBook reports whether the store positively says path has no book
// row. A store that cannot say (none installed, a read error) answers false:
// treated as "has a row", so nothing is refused on a guess.
func newFileHasNoBook(path string) bool {
	store := getStore()
	if store == nil {
		return false
	}
	existing, err := store.GetBookByFilePath(path)
	return err == nil && existing == nil
}

// newFileAudioUnreadable reports whether path is a file the scan has no book
// for yet whose audio cannot be read either. It is asked only after the tag
// read failed. A file that already has a row keeps the old behaviour (the row
// is updated, not refused), a store that cannot say is treated as "has a row",
// and a probe that could not run (ffprobe missing, a dead mount) does not make
// a file unreadable (bookfileaudio.AudioUnreadable).
func newFileAudioUnreadable(path string, scanLog logger.Logger) bool {
	if !newFileHasNoBook(path) {
		return false
	}
	unreadable, why := bookfileaudio.AudioUnreadable(path)
	if unreadable {
		scanLog.Debug("not creating a book for %s: tags and audio are both unreadable (%s)",
			logger.SanitizeLogValue(path), logger.SanitizeLogValue(why))
	}
	return unreadable
}

// ProcessBooks processes the discovered books to extract metadata and identify series.
// If scanLog is nil, a default logger is used.
func ProcessBooks(books []Book, scanLog logger.Logger) error {
	return ProcessBooksParallel(context.Background(), books, config.AppConfig.ConcurrentScans, nil, scanLog)
}

// BookProgress is one progress report of ProcessBooksParallel.
type BookProgress struct {
	Processed int // books finished so far
	Total     int // len(books)
	// Done is the path of the book that just finished, "" when this report
	// only changes InProgress.
	Done string
	// InProgress is the path of the book that has been in a worker longest and
	// is still there, "" when none is. A book that never returns stays named
	// while the other workers finish around it.
	InProgress string
	// InProgressSince is when a worker took InProgress, so a caller running
	// several of these calls at once can tell which hung book is the oldest.
	InProgressSince time.Time
}

// bookEvent is what a worker sends the progress goroutine: it took a book
// (start), finished it (done), or let it go to a later round (neither).
type bookEvent struct {
	idx         int
	path        string
	since       time.Time // set on start
	start, done bool
}

// ProcessBooksParallel processes books with parallel workers for improved performance.
// If scanLog is nil, a default logger is used.
//
// progressFn, if not nil, is called from one goroutine: once for every book
// that finishes, and also when the book to name as InProgress changes without a
// book finishing.
//
// onAIPhaseWarning, if supplied (there is normally at most one; variadic only
// so every existing caller and test needs no change, matching
// groupFilesIntoBooks' onFileScanned above), is invoked with each line of a
// failed inline AI-parse phase's AIPhaseSummary -- see AIPhaseSummary.ReportTo
// for why this exists and why it is NOT routed through UpdateProgress.
func ProcessBooksParallel(ctx context.Context, books []Book, workers int, progressFn func(BookProgress), scanLog logger.Logger, onAIPhaseWarning ...func(string)) error {
	if scanLog == nil {
		scanLog = logger.New("scanner")
	}
	if workers < 1 {
		workers = 1
	}

	scanLog.Info("Processing audiobook metadata (using %d workers)...", workers)

	// While memdb is not serving, every file's retired-content check re-reads
	// every retired row. Hold one cache of them for the run; the store drops it
	// when the last overlapping scan closes, and bumps its generation on any
	// retire, un-retire, rehome or retired-row hash write that changes what a
	// retired row answers to, so a worker never reads a stale answer
	// (database.BeginRetiredHashScope). This is the one entry every scan path
	// reaches the lookup through: ProcessBooks, the library scan's chunks and
	// the folder auto-scan. PerformScan opens a scope of its own around all of
	// its chunks, which this one nests inside (the store counts them), so the
	// cache survives from chunk to chunk; the other entries get this one.
	defer database.BeginRetiredHashScope(getStore())()

	// Per-file failures are counted and surfaced into the op log, not just
	// printed: see scan_failures.go. A run started by PerformScan carries its
	// collector on ctx so the count spans every folder and chunk; a direct
	// caller gets one of its own and the summary is reported here.
	failures := fileFailuresFrom(ctx)
	ownFailures := failures == nil
	skips := ownershipSkipsFrom(ctx)
	ownSkips := skips == nil
	// What this run leaves for a later scan (an unreadable new file). A scan
	// run carries one on ctx; a direct caller gets its own, reported below.
	deferrals := scanDeferralsFrom(ctx)
	ownDeferrals := deferrals == nil
	if ownDeferrals {
		deferrals = &scanDeferrals{}
	}
	if ownSkips {
		skips = &OwnershipSkips{}
	}
	if ownFailures {
		failures = &FileFailures{}
	}

	// Read once, so every book of the run is judged by the same list.
	exts := config.AppConfig.SupportedExtensions

	total := len(books)
	// total is a count of grouped BOOKS (len(books)), not files; a multi-file
	// audiobook is one unit here. The label said "files" until 2026-09-09.
	scanLog.Info("scan started: %d books to process", total)

	// Snapshot swallowed-store-failure counters so the completion summary can
	// report this run's delta (audit 2026-07-17 H5).
	dupLookupErrStart := dupLookupErrCount.Load()
	dupLookupSkipStart := dupLookupSkipCount.Load()
	// This run's own ownership/ceiling/append outcomes (see scanRunCounters):
	// every worker below uses this ctx.
	ctx, runCounts := withScanRunCounters(ctx)
	// processedSoFar mirrors the progress goroutine's count for the lock-wait
	// beat (withScanBeat): a worker blocked on an apply reports the run's
	// current position rather than advancing it.
	var processedSoFar atomic.Int64
	ctx = withScanBeat(ctx, func(message string) {
		scanLog.UpdateProgress(int(processedSoFar.Load()), len(books), message)
	})
	scanCacheErrStart := scanCacheUpdateErrCount.Load()
	scanFailCountErrStart := scanFailCountErrCount.Load()
	scanFailIncrPanicStart := scanFailIncrPanicCount.Load()
	scanFailResetErrStart := scanFailResetErrCount.Load()
	scanFailResetPanicStart := scanFailResetPanicCount.Load()
	scanCacheStatErrStart := scanCacheStatErrCount.Load()
	scanCacheLookupErrStart := scanCacheLookupErrCount.Load()

	scanCachePanicStart := scanCachePanicCount.Load()
	scanCacheRearmStart := scanCacheRearmCount.Load()
	segStampStart, segFreshStart, segErrStart := segmentStampCount.Load(), segmentStampFreshSkip.Load(), segmentStampErrCount.Load()
	scanCacheRearmErrStart := scanCacheRearmErrCount.Load()
	skipUnchangedStart := skipUnchangedCount.Load()
	skipTooFreshStart := skipTooFreshCount.Load()
	readCacheMissStart := readCacheMissCount.Load()
	readChangedStart := readChangedCount.Load()
	readDirtyStart := readDirtyCount.Load()
	readStatErrStart := readStatErrCount.Load()
	readCacheOffStart := readCacheOffCount.Load()
	replacedProbeNoAudioStart := replacedProbeNoAudioCount.Load()
	sameBookReplacedStart := sameBookReplacedCount.Load()
	sameBookHashCheckStart := sameBookHashCheckCount.Load()
	sameBookRefreshErrStart := sameBookRefreshErrCount.Load()
	sameBookHashFailStart := sameBookHashFailCount.Load()
	lockVanishedStart := scanLockVanishedCount.Load()
	lockRequeuedStart := scanLockRequeuedCount.Load()
	lockGaveUpStart := scanLockGaveUpCount.Load()
	lockUnreadableStart := scanLockUnreadableCount.Load()
	lockKeptStart := scanLockKeptFields.Load()
	identityProposalStart := scanIdentityProposalsRecorded.Load()
	lockGroupCappedStart := scanLockGroupCapped.Load()
	lockGroupErrStart := scanLockGroupErrs.Load()

	// Computed ONCE for the run, not per file: a cutoff that drifts while the
	// scan walks 40k files would make the gate's verdict depend on where in the
	// run a file happened to land.
	freshCutoff, minRescanAgeHours := rescanGateNow(time.Now())
	if minRescanAgeHours > 0 {
		scanLog.Info("rescan-age gate active: a changed file is re-read only once its mtime is older than %dh",
			minRescanAgeHours)
	} else {
		scanLog.Info("rescan-age gate disabled (min_rescan_age_hours=%d): every changed file is re-read",
			minRescanAgeHours)
	}

	// progressCh serializes progress updates so callbacks and progress output
	// are handled in a single goroutine. Workers send an event when they take a
	// book and another when they let it go; the goroutine keeps the books in
	// flight in the order they were taken, so each report can name the one that
	// has been running longest. The buffer holds every event of every round, so
	// a worker never blocks on a slow progressFn.
	progressCh := make(chan bookEvent, 2*(scanLockRounds+1)*len(books))
	var progressWG sync.WaitGroup
	progressWG.Go(func() {
		processed := 0
		var inFlight []bookEvent // oldest first
		report := func(done string) {
			if progressFn == nil {
				return
			}
			p := BookProgress{Processed: processed, Total: total, Done: done}
			if len(inFlight) > 0 {
				p.InProgress, p.InProgressSince = inFlight[0].path, inFlight[0].since
			}
			progressFn(p)
		}
		for ev := range progressCh {
			if ev.start {
				inFlight = append(inFlight, ev)
				// Behind an older book the name to show does not change.
				if len(inFlight) == 1 {
					report("")
				}
				continue
			}
			at := slices.IndexFunc(inFlight, func(f bookEvent) bool { return f.idx == ev.idx })
			if at >= 0 {
				inFlight = slices.Delete(inFlight, at, at+1)
			}
			if !ev.done {
				if at == 0 {
					report("")
				}
				continue
			}
			processed++
			processedSoFar.Store(int64(processed))
			report(ev.path)
			if processed%100 == 0 || processed == total {
				scanLog.Info("scan progress: %d/%d books processed", processed, total)
			}
		}
		scanLog.Info("scan complete: %d books processed", total)
	})

	// The AI fallback parser is the installed AI layer (SetAIParser), built by
	// newAIParser in ai_parse_async.go -- shared with the queued
	// library.ai-parse operation so the two paths cannot drift apart.
	aiParser, aiEnabled := newAIParser(scanLog)

	// Track books needing AI parsing for batch processing
	var aiCandidates []int
	var aiCandidatesMu sync.Mutex

	// Worker pool for parallel processing
	var wg sync.WaitGroup
	semaphore := make(chan struct{}, workers)
	errChan := make(chan error, len(books))
	var ctxErr error

	// PER-BOOK SCAN LOCK (scan_book_lock.go). Round 0 only tries each book's
	// lock; a book an apply is writing is requeued here and the worker moves
	// on. Rounds 1..scanLockRounds wait, each under ONE deadline shared by all
	// of its books (scanLockWait from the round's start). The list is only
	// touched under deferredMu.
	var deferredMu sync.Mutex
	var deferred []int
	// requeueOrGiveUp sends idx to the next round, or -- past the last one --
	// records it as busy for the next scan. It reports whether the book was
	// requeued (the caller then must not report progress for it).
	//
	// gaveUp is the counter a give-up is summarized under: scanLockGaveUpCount
	// for an apply that outlasted the waits, scanLockUnreadableCount for a
	// version group that could not be read.
	requeueOrGiveUp := func(idx, round int, why string, gaveUp *atomic.Int64) bool {
		if round < scanLockRounds {
			deferredMu.Lock()
			deferred = append(deferred, idx)
			deferredMu.Unlock()
			scanLockRequeuedCount.Add(1)
			return true
		}
		gaveUp.Add(1)
		failures.Record(scanLog, FileFailure{Path: books[idx].FilePath, Stage: FileFailureStageBusy,
			Reason: why + "; the next scan picks it up"})
		return false
	}

	// waitCtx is the round's shared deadline (unused in round 0). The CALLER
	// takes the semaphore slot before starting the goroutine, so at most
	// `workers` goroutines exist at once in every round; processBook releases
	// the slot.
	//
	// readBook reads and saves the book once. It reports again when it held
	// files of the group back beside the owner's own: books[idx] is then those
	// own files alone, still unread.
	readBook := func(idx, round int, waitCtx context.Context, requeued *bool) (again bool) {
		// Check context cancellation at start of each worker
		if ctx.Err() != nil {
			return
		}

		// Incremental skip check: if mtime+size unchanged and no rescan flag, skip.
		// Every branch records why, so the completion summary can report the
		// skip rate and which re-read reason dominated.
		{
			cache := scanCacheFor(ctx)
			// Decide over EVERY file this book owns, not just its
			// representative one. Until 2026-08-24 this consulted
			// books[idx].FilePath alone, so a 6-file book whose segment 5
			// changed was skipped whole because segment 1 had not: the
			// changed audio never reached the row, and the duration and
			// chapter aggregates kept describing the previous contents.
			//
			// The file list comes from the walk, so it is correct even
			// before the per-file scan cache lands. Note what it does NOT
			// change on its own: a multi-file book's segments have no
			// cache entry today (the cache is keyed per BOOK), so they
			// report cacheMiss and the book is re-read exactly as it is
			// now. That is the grain mismatch, and closing it is the
			// per-file cache's job, not this rollup's.
			skip, reason := classifySkipBook(scanFileSetFor(&books[idx]), cache, freshCutoff, os.Stat)
			recordSkipDecision(reason)
			if skip {
				outcomeRunFrom(ctx).skippedUnchanged()
				return // progress deferred func will still fire
			}
		}

		// Lock the book's rows BEFORE the tag read (scan_book_lock.go). The
		// skip check above stays outside: a skipped book reads and writes
		// nothing, so it needs no lock. From here to the end of this
		// function an apply or write-back of this book waits for us.
		hold, lockOutcome, readErr := acquireScanBookLock(ctx, waitCtx, &books[idx], round, true)
		switch lockOutcome {
		case scanLockBusy:
			*requeued = requeueOrGiveUp(idx, round, "an apply or write-back was writing this book", &scanLockGaveUpCount)
			return
		case scanLockGaveUp:
			requeueOrGiveUp(idx, scanLockRounds, "an apply or write-back held this book longer than the scan waits", &scanLockGaveUpCount)
			return
		case scanLockUnreadable:
			// Not an apply: the store could not say which rows this book's
			// version group spans, so the book is not locked or read.
			*requeued = requeueOrGiveUp(idx, round,
				fmt.Sprintf("this book's version group could not be read (%v)", readErr), &scanLockUnreadableCount)
			return
		case scanLockVanished:
			// Moved or deleted since the walk listed it (typically an apply's
			// rename). Creating a row here would mint a ghost for a path that
			// no longer exists; the new path is its own walk entry.
			scanLockVanishedCount.Add(1)
			scanLog.Info("skipping %s: its files are gone since the scan listed them (renamed or removed mid-scan)", books[idx].FilePath)
			return
		case scanLockCanceled:
			return
		}
		defer hold.Release()
		ctx := scanlock.WithHold(ctx, hold.scan)
		// widened handles a save that found a row it does not hold: restart
		// the book with that row locked (never add a key while holding).
		widened := func(err error) bool {
			w, ok := asWiden(err)
			if !ok {
				return false
			}
			books[idx].scanLockExtra = append(books[idx].scanLockExtra, w.ids...)
			*requeued = requeueOrGiveUp(idx, round, "the book's rows kept changing while the scan tried to lock them", &scanLockGaveUpCount)
			return true
		}
		// skipped is handleOwnershipSkip for this book.
		skipped := func(se *ownershipSkip) bool {
			if !handleOwnershipSkip(ctx, skipOf(se, &books[idx]), skips, failures, books[idx].SegmentHashes, scanLog) {
				return false
			}
			if own := se.ownFilesBook(&books[idx]); own != nil {
				books[idx], again = *own, true
			}
			return true
		}

		// Extract metadata from the file. For multi-file books where the filename
		// is a generic part number (e.g. "01 Part 1 of 67.mp3"), use folder path
		// hierarchy combined with first-file tags for richer metadata.
		fallbackUsed := false
		// The tags named no series: only their guess, the book's own name.
		seriesGuessDropped := false
		// Set when this book is handed to the AI filename-parsing phase.
		// It defers this book's scan-cache stamp; see the stamp site below.
		nominatedForAI := false
		filePath := books[idx].FilePath

		// Counted and logged like unreadableNew below: no book, no error and no
		// scan-cache entry, so the next scan looks again.
		if gap := newBookMissingAudio(&books[idx], exts); gap != nil {
			files := books[idx].SegmentFiles
			if len(files) == 0 {
				files = []string{filePath}
			}
			deferrals.noteMissingAudio(files, gap)
			return
		}

		// Suspicious-file guard: books below MinBookSizeBytes skip heavy processing.
		//
		// A segment-list book is judged by the size of all its segments, not
		// its first file: FilePath is only segment #1, and a book of short
		// chapters (each under the threshold) took this path as a "suspicious
		// single file", was saved and stamped as that one file, and its other
		// segments were never stamped, so every scan queued the folder again
		// (prod 2026-12-21, SCAN-STAMP-DELETED).
		if threshold := config.AppConfig.MinBookSizeBytes; threshold > 0 {
			if fi, statErr := os.Stat(filePath); statErr == nil && !fi.IsDir() && bookSizeOf(books[idx], fi) < threshold {
				extractInfoFromPath(&books[idx])
				books[idx].LibraryState = LibraryStateSuspicious
				if skip, saveErr := saveCountedBook(ctx, &books[idx]); saveErr != nil {
					if widened(saveErr) {
						return
					}
					if skipped(skip) {
						return // another book's file: nothing of this book to stamp
					}
					scanLog.Warn("failed to save suspicious book %s: %v", filePath, saveErr)
				}
				failures.notice("suspicious file size", filePath)
				scanLog.Debug("suspicious file (%d bytes, threshold %d): %s", fi.Size(), threshold, filePath)
				writeBackScanCacheForRun(filePath, fi, scanLog, failures)
				if len(books[idx].SegmentFiles) > 1 {
					writeBackSegmentScanCache(filePath, books[idx].SegmentFiles, scanLog)
				}
				return
			}
		}

		// Handle directory-based books (multi-file books grouped by album tag)
		if info, statErr := os.Stat(filePath); statErr == nil && info.IsDir() {
			dirPath := filePath
			// The book's files are the ones the grouping claimed, not whatever
			// the folder holds now: a file the partial-download guard held out
			// is neither this book's first file (it would be hashed and tag-read
			// while still downloading) nor part of its count.
			var firstFile string
			var fileCount int
			if held := books[idx].directoryFiles; len(held) > 0 {
				// slices.Min is the byte-order first path, which is what
				// FindFirstAudioFile (sort.Strings) picks from the same folder.
				firstFile, fileCount = slices.Min(held), len(held)
			} else {
				firstFile = metadata.FindFirstAudioFile(dirPath, exts)
				fileCount = countAudioFilesInDir(dirPath, exts)
			}
			if firstFile == "" {
				return // No audio files found in directory
			}
			bm, bmErr := metadata.AssembleBookMetadataWith(dirPath, firstFile, fileCount, 0, FolderNameEvidence())
			if bmErr == nil {
				books[idx].folderParse = folderParsedFrom(bm)
				if bm.Title != "" {
					books[idx].Title = bm.Title
				}
				if bm.PrimaryAuthor() != "" {
					books[idx].Author = bm.PrimaryAuthor()
				}
				if bm.Narrator != "" {
					books[idx].Narrator = bm.Narrator
				}
				if bm.Language != "" {
					books[idx].Language = bm.Language
				}
				if bm.Publisher != "" {
					books[idx].Publisher = bm.Publisher
				}
				books[idx].Description = bm.Description
				if bm.SeriesName != "" {
					books[idx].Series = bm.SeriesName
				}
				if bm.SeriesPosition > 0 {
					books[idx].Position = bm.SeriesPosition
				}
				books[idx].albumTag, books[idx].positionTagged = bm.Album, bm.PositionTagged
			}
			// Compute hash from first file for dedup
			if h, herr := ComputeFileHash(firstFile); herr == nil {
				books[idx].FileHash = h
			}
			// Fallback to filepath extraction if title/author still unknown
			if books[idx].Title == "" || books[idx].Author == "" {
				extractInfoFromPath(&books[idx])
			}
			dropTitlePrefix(&books[idx], "")
			seriesFromTitle(&books[idx])
			// Save the book and create segments
			if skip, err := saveCountedBook(ctx, &books[idx]); err != nil {
				if widened(err) {
					return
				}
				if skipped(skip) {
					return // not this book's files: no rows, chapters or stamp
				}
				failures.Record(scanLog, FileFailure{Path: books[idx].FilePath, Stage: FileFailureStageSave, Reason: err.Error()})
				errChan <- fmt.Errorf("failed to save book %s: %w", books[idx].FilePath, err)
			} else {
				// dirPath is a directory, so the normalization branch
				// (guarded by !info.IsDir()) does not fire and the row does
				// not move -- discarding the result is correct here, not an
				// oversight. Deliberately "does not" rather than "cannot":
				// the guard is evaluated against a fresh stat, so if this
				// call is ever changed to pass a FILE the discard becomes a
				// silent bug. TestProcessBooksParallelDirectoryBookKeepsItsPath
				// pins the current behaviour.
				// The claimed files, as the row minting's positional fallback
				// wants them: natural order, the order its own directory
				// listing would have sorted them into.
				claimed := slices.Clone(books[idx].directoryFiles)
				slices.SortFunc(claimed, util.CompareNatural)
				_ = createBookFilesForBookLimited(dirPath, claimed, scanLog, normalizeToDirectory, nil, maxDirectoryBookFiles, runCounts)
				// Chapters must be persisted AFTER the book files exist —
				// the multi-file synthesis path reads BookFile durations to
				// build the cumulative timeline. Never fatal to the scan.
				if err := PersistChaptersForBook(ctx, dirPath, scanLog); err != nil {
					scanLog.Warn("chapter persistence failed for %s: %v", dirPath, err)
				}
				// Stamp the book and every file it claimed. This branch had no
				// write-back at all, so a directory book (a two-file folder,
				// or any folder grouped by a shared album tag without a
				// sequential naming pattern) never got a per-file stamp and
				// every scan queued its folder again. writeBackScanCache
				// stamps the row and clears NeedsRescan; the segment stamp
				// re-arms it from the files' own mtimes when one is still
				// fresh.
				writeBackScanCacheForRun(dirPath, nil, scanLog, failures)
				if len(claimed) == 0 {
					claimed = listAudioFilesInDir(dirPath, exts)
				}
				writeBackSegmentScanCache(dirPath, claimed, scanLog)
			}
			return // Done with this directory-based book
		}

		// CONS-17 (Path B): a sequential multi-file group (SegmentFiles>1,
		// detected at the grouping stage) carries a single chapter file as
		// FilePath (segs[0], or for an album group the first file in arrival
		// order). Without this, it would fall to the per-file ProcessFile
		// path below and take its title from one chapter's tags — chapter
		// titles ("Chapter 1", "Part 1") then leak into and collide across
		// Book.Title. Route it through AssembleBookMetadataWith (folder preference)
		// exactly like generically-named part files; the segments are still
		// created from SegmentFiles at the saveBook step. This mirrors the
		// album-grouped multi-file path, which already routes via the folder.
		if metadata.IsGenericPartFilename(filePath) || len(books[idx].SegmentFiles) > 1 {
			dirPath := filepath.Dir(filePath)
			firstFile, fileCount := metadata.FindFirstAudioFile(dirPath, exts), countAudioFilesInDir(dirPath, exts)
			if books[idx].besideHeld {
				firstFile, fileCount = filePath, max(1, len(books[idx].SegmentFiles))
				if len(books[idx].SegmentFiles) > 1 {
					firstFile = slices.Min(books[idx].SegmentFiles)
				}
			}
			if firstFile == "" {
				firstFile = filePath
			}
			var bm *metadata.AssembledMetadata
			var bmErr error
			switch {
			case books[idx].discWork != "":
				bm, bmErr = discFoldersMetadata(&books[idx])
			case books[idx].sharesDirectory, fromAnotherBook(&books[idx], firstFile):
				bm = sharedDirectoryMetadata(&books[idx])
			default:
				bm, bmErr = metadata.AssembleBookMetadataWith(dirPath, firstFile, fileCount, 0, FolderNameEvidence())
			}
			if bmErr == nil && books[idx].timeRange {
				nameFromTimeRange(&books[idx], bm)
			}
			if bmErr != nil {
				scanLog.Warn("AssembleBookMetadataWith failed for %s: %v", dirPath, bmErr)
				fallbackUsed = true
			} else {
				books[idx].folderParse = folderParsedFrom(bm)
				if books[idx].timeRange && bm.TitleSource == metadata.TitleSourceFilename {
					// Read off a file name: as weak as the folder's, so an
					// existing row keeps its own in the same way.
					books[idx].folderParse.Title = bm.Title
					books[idx].folderParse.Author = bm.PrimaryAuthor()
				}
				if bm.Title != "" {
					books[idx].Title = bm.Title
				}
				if bm.PrimaryAuthor() != "" {
					books[idx].Author = bm.PrimaryAuthor()
				}
				if bm.Narrator != "" {
					books[idx].Narrator = bm.Narrator
				}
				if bm.Language != "" {
					books[idx].Language = bm.Language
				}
				if bm.Publisher != "" {
					books[idx].Publisher = bm.Publisher
				}
				books[idx].Description = bm.Description
				if bm.SeriesName != "" {
					books[idx].Series = bm.SeriesName
				}
				if bm.SeriesPosition > 0 {
					books[idx].Position = bm.SeriesPosition
				}
				books[idx].albumTag, books[idx].positionTagged = bm.Album, bm.PositionTagged
				fallbackUsed = bm.Title == "" || bm.PrimaryAuthor() == ""
			}
		} else {
			// Single-pass extraction: open file once for tags + mediainfo + hash.
			// Bounded: ProcessFile's chain is uncancellable syscalls, and a
			// malformed container stalled prod's scan on the same file for 3
			// days. A timeout arrives here as an ordinary pfErr and takes the
			// existing fallback + fail-count path below.
			meta, mi, fileHash, pfErr := ProcessFileWithTimeout(ctx, filePath)
			// mi is nil exactly when the tag read failed (ProcessFile builds it
			// from the tags), so nothing about the audio is known. Whether the
			// audio itself reads is decided here; the refusal itself is below,
			// after the failure bookkeeping.
			// A read that stalled (timed out) or was cancelled is not probed again
			// (the second probe would stall the same way, or run after the scan
			// was stopped), but a NEW file whose read stalled is still deferred,
			// exactly as one whose audio is known unreadable is: a stalled read
			// of a file with no book is the sparse, still-being-written file
			// this refusal exists for.
			var unreadableNew bool
			if mi == nil {
				if processFileStalled(ctx, pfErr) {
					unreadableNew = newFileHasNoBook(filePath)
				} else {
					unreadableNew = newFileAudioUnreadable(filePath, scanLog)
				}
			}
			if pfErr != nil {
				failures.Record(scanLog, FileFailure{Path: filePath, Stage: FileFailureStageRead, Reason: pfErr.Error()})
				fallbackUsed = true
				// A failure that is not counted disables the auto-quarantine
				// escalation path (H5), so errors and panics are both logged.
				incrScanFailCount(filePath, scanLog)
			} else {
				// Reset fail counter on successful parse so transient failures
				// don't accumulate toward the auto-quarantine threshold.
				resetScanFailCount(filePath, scanLog)
				if meta != nil {
					fallbackUsed = meta.UsedFilenameFallback
					if fallbackUsed {
						failures.notice("filename fallback", filePath)
					}
					if meta.NeedsLibrary(filePath) { // loading the evidence reads the library
						meta.CheckWithLibrary(FolderNameEvidence(), filePath)
					}
					if t := singleFileTitle(meta, filePath, exts); t != "" {
						books[idx].Title = t
					}
					if meta.Artist != "" {
						books[idx].Author = meta.Artist
					}
					if meta.Narrator != "" {
						books[idx].Narrator = meta.Narrator
					}
					if meta.Language != "" {
						books[idx].Language = meta.Language
					}
					if meta.Publisher != "" {
						books[idx].Publisher = meta.Publisher
					}
					books[idx].Description = meta.BookDescription()
					seriesGuessDropped = singleFileSeries(&books[idx], meta, filePath, exts)
					// Propagate custom organizer tags for re-linking
					if meta.BookOrganizerID != "" {
						books[idx].BookOrganizerID = meta.BookOrganizerID
					}
					if meta.ASIN != "" {
						books[idx].ASIN = meta.ASIN
					}
					books[idx].FileTagASIN = meta.FileTagASIN
					if meta.OpenLibraryID != "" {
						books[idx].OpenLibraryID = meta.OpenLibraryID
					}
					if meta.HardcoverID != "" {
						books[idx].HardcoverID = meta.HardcoverID
					}
					if meta.GoogleBooksID != "" {
						books[idx].GoogleBooksID = meta.GoogleBooksID
					}
				}
				if mi != nil {
					books[idx].fileMediaInfo = mi
					if mi.Format != "" {
						books[idx].Format = "." + strings.TrimPrefix(strings.ToLower(mi.Format), ".")
					}
					// Only a duration read from the audio stream is the book's
					// duration. An ESTIMATE (fileSize / bitrate, which a
					// half-downloaded preallocated file also gives) is left out:
					// writing it made a partial file look like a measured book,
					// and the readable-audio gate decides from the file rows, not
					// from this field. The estimate still reaches the book_file
					// row through fileMediaInfo, where EnsureDuration records it
					// as a failed probe, not as a duration.
					if sec, ok := scannedBookDuration(mi); ok {
						books[idx].Duration = sec
					}
				}
				books[idx].FileHash = fileHash
			}
			// No book is created for a new file whose tags and audio both fail
			// to read: the likeliest cause is a file still being written. It is
			// counted and logged, not an error (nothing goes to errChan), and no
			// scan-cache entry is written, so the next scan reads it again.
			if unreadableNew {
				deferrals.noteUnreadable(filePath)
				return
			}
		}

		// Mark books needing AI parsing for batch processing later. The save
		// below withdraws every one that is not new.
		if aiEnabled && (fallbackUsed || books[idx].Title == "" || books[idx].Author == "" || (books[idx].Series == "" && !seriesGuessDropped)) {
			nominatedForAI = true
			aiCandidatesMu.Lock()
			aiCandidates = append(aiCandidates, idx)
			aiCandidatesMu.Unlock()
		}

		// Fallback to filepath extraction if title/author still unknown
		if books[idx].Title == "" || books[idx].Author == "" {
			fillInfoFromPath(&books[idx])
		}

		titleFile := filePath
		if len(books[idx].SegmentFiles) > 1 {
			titleFile = ""
		}
		dropTitlePrefix(&books[idx], titleFile)

		// Identify series and position based on title and filepath
		seriesFromTitle(&books[idx])
		if seriesGuessDropped {
			holdGuessedSeries(&books[idx])
		}

		// Check cancellation before saving
		if ctx.Err() != nil {
			return
		}

		// Save to database (database operations are thread-safe)
		if skip, err := saveCountedBook(ctx, &books[idx]); err != nil {
			if _, isWiden := asWiden(err); isWiden && nominatedForAI {
				// The restart re-decides the nomination.
				aiCandidatesMu.Lock()
				aiCandidates = slices.DeleteFunc(aiCandidates, func(i int) bool { return i == idx })
				aiCandidatesMu.Unlock()
			}
			if widened(err) {
				return
			}
			if skipped(skip) {
				// Not this book's files. Nothing below may run: every step
				// resolves the book BY PATH and would land on the owner --
				// clearing its NeedsRescan, rewriting its chapters -- and a
				// nomination made above would queue an AI parse for the
				// owner on every scan. Withdraw it.
				if nominatedForAI {
					aiCandidatesMu.Lock()
					aiCandidates = slices.DeleteFunc(aiCandidates, func(i int) bool { return i == idx })
					aiCandidatesMu.Unlock()
				}
				return
			}
			failures.Record(scanLog, FileFailure{Path: books[idx].FilePath, Stage: FileFailureStageSave, Reason: err.Error()})
			errChan <- fmt.Errorf("failed to save book %s: %w", books[idx].FilePath, err)
		} else {
			// Only a book this scan created is asked about. A stored book keeps
			// what it has: its blanks may be somebody's cleanup, and a guess from
			// a file name does not belong in it unasked. Until 2026-12-27 a lookup
			// by the book's first file decided this, which misses a stored book of
			// several files (its path is its folder), so scans sent those to the
			// LLM and saved them a second time with the answer.
			if nominatedForAI && books[idx].createdRowID == "" {
				nominatedForAI = false
				aiCandidatesMu.Lock()
				aiCandidates = slices.DeleteFunc(aiCandidates, func(i int) bool { return i == idx })
				aiCandidatesMu.Unlock()
			}
			// Create segments for multi-file books grouped by album.
			// Pass SegmentHashes (populated by saveBookToDatabase dedup loop)
			// to avoid re-hashing each segment file (PERF-2b).
			if len(books[idx].SegmentFiles) > 1 {
				// Keep the in-memory book in step with the row. This call
				// can move the stored FilePath to the containing directory,
				// and BOTH consumers below look the book up BY PATH:
				// PersistChaptersForBook returns silently on a miss (so
				// chapters were never persisted at all) and writeBackScanCache
				// counts a miss as "no book row" (so the book never acquired a
				// scan-cache entry). Measured on prod 2026-08-24. Note this
				// does NOT yet make the next scan SKIP the book -- see the
				// SCOPE paragraph on createBookFilesForBookWithAudio for the two
				// grain mismatches that still defeat that.
				pathMode := normalizeToDirectory
				if books[idx].sharesDirectory {
					pathMode = keepFilePath
				}
				fileLimit := maxDirectoryBookFiles
				if books[idx].chapterSequence {
					fileLimit = noBookFileLimit
				}
				if moved := createBookFilesForBookLimited(books[idx].FilePath, books[idx].SegmentFiles, scanLog, pathMode, books[idx].SegmentHashes, fileLimit, runCounts); moved != "" {
					books[idx].FilePath = moved
				}
			} else {
				// GENUINELY SINGLE-FILE BOOKS. This branch did not exist, so
				// createBookFilesForBookWithAudio was never called for them and they
				// got no book_file row at all -- the gap
				// ensureSingleFileBookFile backfills from the organize hook.
				//
				// It became load-bearing when the scan cache moved to
				// book_file rows: GetScanCacheMap now iterates book_file:*
				// and UpdateBookFileScanCache resolves a row BY PATH, so a
				// book with no file row has no cache entry to read and no
				// row to stamp. Every single-file book would be re-read and
				// re-hashed on every scan, forever -- the same defect the
				// per-file cache was built to fix, arriving through the
				// other door.
				//
				// keepFilePath, NOT normalizeToDirectory: a single-file
				// book's row belongs at its file. Normalizing it to the
				// parent directory is wrong on its own terms (two books can
				// share a directory) and would also undo the thing that
				// makes these books work today.
				createSingleFileBookFile(&books[idx], scanLog)
			}
			// Persist chapters. Deliberately OUTSIDE the SegmentFiles>1 block
			// so it also runs for genuinely-single-file books, whose embedded
			// m4b chapter marks are the primary source. Never fatal to the scan.
			if err := PersistChaptersForBook(ctx, books[idx].FilePath, scanLog); err != nil {
				scanLog.Warn("chapter persistence failed for %s: %v", books[idx].FilePath, err)
			}
			// Update scan cache so next incremental scan skips this file.
			//
			// EXCEPT for books handed to the AI filename-parsing phase. The
			// stamp means "this file is fully processed, skip it next time",
			// and for an AI candidate that is a promise, not a fact: the
			// parse now happens in a queued operation that can be dropped on
			// restart, aborted by a permanent LLM failure, or stopped by the
			// batch failure threshold. Stamping here would make the next scan
			// skip the file at classifySkipFile -- which returns BEFORE the
			// nomination check above. (Since only new books are nominated, a
			// later scan does not nominate it again either.)
			//
			// So the AI phase owns the stamp for its own candidates and
			// writes it once a parse has been ATTEMPTED for the book (see
			// runAIBatchPhase), whatever the parse returned. Attempted, not
			// succeeded: a filename the LLM legitimately cannot parse must
			// still stop being re-read, or it churns every scan forever.
			// Anything that stops the phase short leaves the stamp unwritten,
			// and the next scan re-reads the file.
			if !nominatedForAI {
				writeBackScanCacheForRun(books[idx].FilePath, nil, scanLog, failures)
				if len(books[idx].SegmentFiles) > 1 {
					writeBackSegmentScanCache(books[idx].FilePath, books[idx].SegmentFiles, scanLog)
				}
			}
		}
		return
	}
	processBook := func(idx, round int, waitCtx context.Context) {
		requeued := false
		progressCh <- bookEvent{idx: idx, path: books[idx].FilePath, since: time.Now(), start: true}
		defer func() {
			<-semaphore // Release
			progressCh <- bookEvent{idx: idx, path: books[idx].FilePath, done: !requeued}
		}()
		for readBook(idx, round, waitCtx, &requeued) {
			// Each turn has fewer files than the one before.
		}
	}

	for idx := range books {
		// Check context cancellation before starting new work
		if ctx.Err() != nil {
			ctxErr = ctx.Err()
			break
		}
		// Start no further book while the backup (or the operator pause) holds
		// the run. The books already started finish, and hold nothing afterwards.
		if err := tasks.AwaitUnpaused(ctx); err != nil {
			ctxErr = err
			break
		}
		semaphore <- struct{}{} // Acquire; processBook releases
		wg.Go(func() { processBook(idx, 0, ctx) })
	}
	wg.Wait()
	// Books an apply was writing when their turn came, and books whose save
	// found a row they did not hold. Each round waits for the locks under ONE
	// deadline shared by all of its books: the pool runs them a few at a
	// time, so a per-book clock would stretch the wait to scanLockWait x
	// (books / workers). A book still busy when it reaches a worker after the
	// deadline is recorded busy at once.
	for round := 1; round <= scanLockRounds && ctx.Err() == nil; round++ {
		deferredMu.Lock()
		list := deferred
		deferred = nil
		deferredMu.Unlock()
		if len(list) == 0 {
			break
		}
		scanLog.Info("scan: %d book(s) were in use by another worker of this scan, an apply or a write-back; processing them now (round %d)", len(list), round)
		roundCtx, cancelRound := context.WithTimeout(ctx, scanLockWait)
		for _, idx := range list {
			semaphore <- struct{}{} // Acquire; processBook releases
			wg.Go(func() { processBook(idx, round, roundCtx) })
		}
		wg.Wait()
		cancelRound()
	}
	// Only a canceled scan leaves books here; count them as processed so the
	// progress total still closes.
	for _, idx := range deferred {
		progressCh <- bookEvent{idx: idx, path: books[idx].FilePath, done: true}
	}
	close(progressCh)
	progressWG.Wait()
	close(errChan)

	// Collect any errors
	var errs []error
	for err := range errChan {
		errs = append(errs, err)
	}

	if len(errs) > 0 {
		scanLog.Warn("%d books failed to save", len(errs))
	}
	if d := scanLockRequeuedCount.Load() - lockRequeuedStart; d > 0 {
		scanLog.Info("scan summary: %d book(s) were deferred: another worker of this scan, an apply or a write-back was using them, or their version group could not be read", d)
	}
	if d := scanLockGaveUpCount.Load() - lockGaveUpStart; d > 0 {
		scanLog.Warn("scan summary: %d book(s) left for the next scan: an apply held them longer than the scan waits (listed with the file failures)", d)
	}
	if d := scanLockUnreadableCount.Load() - lockUnreadableStart; d > 0 {
		scanLog.Warn("scan summary: %d book(s) left for the next scan: their version group could not be read (listed with the file failures)", d)
	}
	if d := scanLockVanishedCount.Load() - lockVanishedStart; d > 0 {
		scanLog.Info("scan summary: %d book(s) skipped because their files were renamed or removed after the scan listed them", d)
	}
	if d := scanLockKeptFields.Load() - lockKeptStart; d > 0 {
		scanLog.Info("scan summary: %d field(s) kept because another writer changed them while the scan read the file", d)
	}
	if d := scanIdentityProposalsRecorded.Load() - identityProposalStart; d > 0 {
		scanLog.Info("scan summary: %d existing book(s) kept their title/author/series although the file reads "+
			"differently; recorded as proposals for maintenance.scan-proposed-identity", d)
	}
	if d := scanLockGroupCapped.Load() - lockGroupCappedStart; d > 0 {
		scanLog.Warn("scan summary: %d version group(s) had more than %d members and were not locked whole", d, scanLockMaxGroup)
	}
	if d := scanLockGroupErrs.Load() - lockGroupErrStart; d > 0 {
		scanLog.Warn("scan summary: %d version-group lookup(s) failed while locking a book; those books were treated as busy (retried, or left for the next scan)", d)
	}
	if ownFailures {
		failures.ReportSummary(scanLog)
	}
	if ownSkips {
		skips.ReportSummary(scanLog)
	}
	if ownDeferrals {
		deferrals.reportSummary(scanLog)
	}

	runCounts.chapterFailures.reportSummary(scanLog)

	// Per-run store-failure summary (H5): once per run, not per file.
	if d := dupLookupErrCount.Load() - dupLookupErrStart; d > 0 {
		scanLog.Warn("scan summary: %d duplicate-detection hash lookups failed (store errors)", d)
	}
	if d := dupLookupSkipCount.Load() - dupLookupSkipStart; d > 0 {
		scanLog.Warn("scan summary: %d files skipped because duplicate status was undeterminable (store errors during hash lookup)", d)
	}
	if d := runCounts.ownershipLookupErr.Load(); d > 0 {
		scanLog.Warn("scan summary: %d scanned books not imported because file ownership was undeterminable (store errors during the book_file ownership lookup)", d)
	}
	if d := runCounts.ceilingRefused.Load(); d > 0 {
		scanLog.Warn("scan summary: %d book(s) got NO book_file rows because they claimed more than %d files from one flat directory "+
			"(their files are not imported; see the per-book warnings above)", d, maxDirectoryBookFiles)
	}
	if d := runCounts.stateHeldForTrash.Load(); d > 0 {
		scanLog.Info("scan summary: %d trashed book(s) kept their library state although the scan derived a different one (a scan never relabels a book in the trash)", d)
	}
	if d := runCounts.stagedAppended.Load(); d > 0 {
		scanLog.Info("scan summary: %d newly arrived file(s) appended to already-imported books", d)
	}
	if d := runCounts.appendFailed.Load(); d > 0 {
		scanLog.Warn("scan summary: %d append(s) of newly arrived files to an already-imported book failed; the files stay unimported until a later scan succeeds (listed with the file failures)", d)
	}
	if d := scanCacheUpdateErrCount.Load() - scanCacheErrStart; d > 0 {
		scanLog.Warn("scan summary: %d scan-cache updates failed (affected files will be re-hashed next scan)", d)
	}
	if d := scanFailCountErrCount.Load() - scanFailCountErrStart; d > 0 {
		scanLog.Warn("scan summary: %d scan-fail-count increments failed", d)
	}
	if d := scanFailIncrPanicCount.Load() - scanFailIncrPanicStart; d > 0 {
		scanLog.Warn("scan summary: %d scan-fail-count increments panicked and were recovered (store closed or incomplete); auto-quarantine did not see those failures", d)
	}
	if d := scanFailResetErrCount.Load() - scanFailResetErrStart; d > 0 {
		scanLog.Warn("scan summary: %d scan-fail-count resets failed (those files keep earlier failures counting toward auto-quarantine)", d)
	}
	if d := scanFailResetPanicCount.Load() - scanFailResetPanicStart; d > 0 {
		scanLog.Warn("scan summary: %d scan-fail-count resets panicked and were recovered (store closed or incomplete)", d)
	}
	if d := scanCacheStatErrCount.Load() - scanCacheStatErrStart; d > 0 {
		scanLog.Warn("scan summary: %d scan-cache write-backs skipped because os.Stat failed", d)
	}
	if d := scanCacheLookupErrCount.Load() - scanCacheLookupErrStart; d > 0 {
		scanLog.Warn("scan summary: %d scan-cache write-backs skipped because the book lookup failed (store errors)", d)
	}
	if d := scanCachePanicCount.Load() - scanCachePanicStart; d > 0 {
		scanLog.Warn("scan summary: %d scan-cache write-backs recovered from a panic", d)
	}
	if d := scanCacheRearmErrCount.Load() - scanCacheRearmErrStart; d > 0 {
		scanLog.Warn("scan summary: %d NeedsRescan re-arms failed (those files may be deferred by the rescan-age gate "+
			"on half-written metadata)", d)
	}
	if d := scanCacheRearmCount.Load() - scanCacheRearmStart; d > 0 {
		scanLog.Info("scan summary: %d files re-armed for rescan because they are still inside the rescan-age window", d)
	}
	if d, f, e := segmentStampCount.Load()-segStampStart, segmentStampFreshSkip.Load()-segFreshStart, segmentStampErrCount.Load()-segErrStart; d+f+e > 0 {
		scanLog.Info("scan summary: multi-file segments stamped in the scan cache: %d (left unstamped: %d still inside the rescan-age window, %d failed)", d, f, e)
	}
	if d := replacedProbeNoAudioCount.Load() - replacedProbeNoAudioStart; d > 0 {
		scanLog.Warn("scan summary: %d replaced files gave no real duration when probed (is ffprobe installed?); "+
			"their fingerprints and transcripts were dropped and the backfills will rebuild them", d)
	}
	if d := sameBookReplacedCount.Load() - sameBookReplacedStart; d > 0 {
		scanLog.Info("scan summary: %d book files were replaced in place (%d stat-flagged files hashed); "+
			"their byte-derived fields were refreshed", d, sameBookHashCheckCount.Load()-sameBookHashCheckStart)
	}
	if d := sameBookRefreshErrCount.Load() - sameBookRefreshErrStart; d > 0 {
		scanLog.Warn("scan summary: %d same-book replacement refreshes failed (those rows still describe the old bytes)", d)
	}
	if d := sameBookHashFailCount.Load() - sameBookHashFailStart; d > 0 {
		scanLog.Warn("scan summary: %d stat-flagged book files could not be hashed for the replacement check", d)
	}

	// Skip-rate summary. Logged UNCONDITIONALLY, unlike the error counters
	// above: those are silent when nothing went wrong, but the pathology this
	// instrument exists to catch is a scan that skipped NOTHING, and a `d > 0`
	// guard would print nothing in exactly that case -- the same silence the
	// counters were added to remove. A zero here is a finding, not a non-event.
	unchanged := skipUnchangedCount.Load() - skipUnchangedStart
	tooFresh := skipTooFreshCount.Load() - skipTooFreshStart
	skipped := unchanged + tooFresh
	reRead := struct{ cacheMiss, changed, dirty, statErr, cacheOff int64 }{
		cacheMiss: readCacheMissCount.Load() - readCacheMissStart,
		changed:   readChangedCount.Load() - readChangedStart,
		dirty:     readDirtyCount.Load() - readDirtyStart,
		statErr:   readStatErrCount.Load() - readStatErrStart,
		cacheOff:  readCacheOffCount.Load() - readCacheOffStart,
	}
	reReadTotal := reRead.cacheMiss + reRead.changed + reRead.dirty + reRead.statErr + reRead.cacheOff
	if decided := skipped + reReadTotal; decided > 0 {
		// tooFresh is broken out of the skip total rather than folded into it:
		// it is the only skip reason that represents deferred work rather than
		// work correctly avoided, so a run where it dominates means something
		// is churning the library, not that the cache is doing its job.
		scanLog.Info("scan summary: %d/%d files skipped (%.1f%%) = %d unchanged, %d too-fresh; "+
			"re-read %d = %d cache-miss, %d changed, %d forced-rescan, %d stat-error, %d cache-disabled",
			skipped, decided, float64(skipped)*100/float64(decided), unchanged, tooFresh, reReadTotal,
			reRead.cacheMiss, reRead.changed, reRead.dirty, reRead.statErr, reRead.cacheOff)
	}

	// Hand the AI candidates to the background queue if one is wired, and only
	// parse them inline when it is not.
	//
	// Deliberately ABOVE the ctxErr return below. Enqueuing is a short database
	// write on a detached context, so it is safe on a cancelled scan -- and a
	// cancelled scan is exactly when this matters: ctxErr is set whenever
	// cancellation lands while the dispatch loop is still running, which is the
	// common shape, and returning first would silently drop every candidate the
	// scan had nominated so far. It stays below wg.Wait(), because it reads
	// books and aiCandidates, which the workers write.
	//
	// Inline is the fallback, not the preference: this phase is a sequence of LLM
	// round trips with a 2s delay between batches, and it runs while the scan
	// still holds the "library.scan" ConcurrencyKey. On a library-sized scan that
	// is the difference between a scan bounded by disk speed and one bounded by
	// the LLM. Enqueuing lets the scan finish and the parsing drain behind it.
	//
	// An enqueue failure falls back to inline rather than dropping the work. That
	// restores the old blocking behaviour, which is bad but visible; silently
	// skipping the AI phase would leave books permanently unparsed with nothing
	// in the log tying it to the queue.
	if aiEnabled && len(aiCandidates) > 0 {
		// warnAI fans a failed inline AI-parse phase out to every
		// onAIPhaseWarning callback the caller supplied (see the doc comment
		// on ProcessBooksParallel and on AIPhaseSummary.ReportTo). Built once
		// here so both branches below share it.
		warnAI := func(msg string) {
			for _, fn := range onAIPhaseWarning {
				if fn != nil {
					fn(msg)
				}
			}
		}
		queued, err := enqueueAIParse(ctx, books, aiCandidates, scanLog)
		switch {
		case err == nil:
			// Queued. The operation saves its own results and stamps the scan
			// cache for each book it attempts.
		case errors.Is(err, ErrAIParseEnqueueUnavailable):
			runInlineAIParse(ctx, aiParser, books, aiCandidates, scanLog).ReportTo(warnAI)
		default:
			// Only the candidates that were NOT accepted. The chunks already
			// queued cannot be recalled, and parsing them inline as well would
			// pay for every one of those books twice at the LLM.
			remaining := aiCandidates[min(queued, len(aiCandidates)):]
			scanLog.Warn("failed to queue AI parsing after %d of %d candidate(s) (%v); parsing the remaining %d inline",
				queued, len(aiCandidates), err, len(remaining))
			if len(remaining) > 0 {
				runInlineAIParse(ctx, aiParser, books, remaining, scanLog).ReportTo(warnAI)
			}
		}
	}

	if ctxErr != nil {
		return ctxErr
	}

	// After processing all books, try to match series using external APIs for uncertain cases
	if err := identifySeriesUsingExternalAPIs(books); err != nil {
		scanLog.Warn("Error identifying series using external APIs: %v", err)
	}

	return nil
}

// extractInfoFromPath tries to extract author and title information from the file path
func extractInfoFromPath(book *Book) {
	// The organizer files a book with no resolvable author under a placeholder
	// directory, and its naming scheme puts the author in the filename too --
	// so an organized authorless book is literally named
	// "<title> - Unknown Author.mp3". Parsing that back out launders the
	// system's own "I don't know" into an author indistinguishable from one a
	// human supplied, and the resulting non-nil AuthorID then closes the AI
	// nomination gate below, so the book can never be re-parsed. Measured on
	// production 2026-08-25: 3,407 books sat behind that closed gate.
	//
	// Cleared on a defer rather than at each assignment because this function
	// returns from several branches; a guard per branch is one a future branch
	// can miss. The title half of the parse is still wanted, so only the author
	// is dropped.
	// Compared with IsPlaceholderDecorated: the author half of a filename
	// parse routinely carries a marker ("Mort - Unknown Author (Unabridged)"),
	// and personname's credit predicate accepts that form by design, so an
	// exact check would let the placeholder through and close the AI
	// nomination gate.
	defer func() {
		if authorname.IsPlaceholderDecorated(book.Author) {
			book.Author = ""
		}
	}()

	path := book.FilePath

	// Remove the extension
	baseName := filepath.Base(path)
	baseName = strings.TrimSuffix(baseName, filepath.Ext(baseName))

	// "Dune - Frank Herbert - read by Scott Brick": the credit names the
	// narrator and is no part of the title or the author.
	if rest, narrator, ok := metadata.SplitNarratorCredit(baseName); ok {
		if book.Narrator == "" {
			book.Narrator = narrator
		}
		baseName = rest
		if rest == "" {
			baseName = filepath.Base(filepath.Dir(path))
		}
	}

	// Remove leading track/chapter numbers -- only when something follows.
	// A name that is nothing BUT a number stays whole, so a title like "1984"
	// survives to metadata.IsChapterOnlyTitle, which knows a year-like number
	// is a title; a bare "98" is still recognised there as chapter-only.
	// "183 of 301" is a position out of a count, not "183" + a title: kept
	// whole (metadata.LeadingNumberIsCount), it was re-titled "of 301".
	parts := strings.Split(baseName, " ")
	if len(parts) > 1 && !metadata.LeadingNumberIsCount(parts) {
		if _, err := strconv.Atoi(parts[0]); err == nil {
			baseName = strings.Join(parts[1:], " ")
		}
	}
	// "02 - Eldest" leaves "- Eldest" once the number is gone: drop the
	// separator the number was attached to.
	baseName = strings.TrimLeft(strings.TrimSpace(baseName), "-_. ")

	// Remove chapter info from end
	re := regexp.MustCompile(`(?i)[-_]\d+\s+Chapter\s+\d+$`)
	baseName = re.ReplaceAllString(baseName, "")

	// Try underscore separator first
	if strings.Contains(baseName, "_") && !strings.Contains(baseName, " - ") {
		parts := strings.SplitN(baseName, "_", 2)
		if len(parts) == 2 {
			left := strings.TrimSpace(parts[0])
			right := strings.TrimSpace(parts[1])
			// Same shared decision as the " - " path below. This branch used
			// the strict predicate on BOTH sides until 2026-09-01 and so carried
			// the decoration inversion after the " - " path was fixed for it:
			// "Good Omens_Neil Gaiman (Unabridged)" stored Author = "Good Omens".
			// Two copies of one decision, and only one of them got the fix --
			// which is the argument for there being one copy.
			if title, author, ok := personname.ChooseAuthorSide(left, right, personname.RefuseOnTie); ok && book.Author == "" {
				book.Author = author
				book.Title = title
				return
			}
		}
	}

	// Try to parse "Title - Author" or "Author - Title" patterns from filename
	if strings.Contains(baseName, " - ") {
		// ParseDashFilename, not a bare (title, author) parse: when no author is
		// found the parser also says whether the left side may be a SERIES.
		// Splitting every authorless pair into series=left, title=right filed
		// refused real credits as series ("An Na - A Step from Heaven" ->
		// series "An Na") and, when an author WAS found but the book already
		// had one, filed that author as the series.
		p := authorname.ParseDashFilename(baseName, path)
		// A tag already named the author: orient the split by it. The side
		// crediting every tagged name (authorname.CreditIncludes) is the
		// author and the other the title; a parsed
		// author that DISAGREES with the tag was a guess and is refused, so
		// the pair reads as series - title. Without this, "Andy Weir - Project
		// Hail Mary" (tag Andy Weir) could not be told from "The Hunger Games
		// - Catching Fire" (tag Suzanne Collins, parsed author "Catching
		// Fire"), and one of them always got the author as its title.
		if book.Author != "" {
			if dp := strings.SplitN(baseName, " - ", 2); len(dp) == 2 && !strings.Contains(dp[1], " - ") {
				l, r := strings.TrimSpace(dp[0]), strings.TrimSpace(dp[1])
				switch {
				case authorname.CreditIncludes(l, book.Author):
					p = authorname.DashParse{Parsed: true, Author: l, Title: r}
				case authorname.CreditIncludes(r, book.Author):
					p = authorname.DashParse{Parsed: true, Author: r, Title: l}
				case p.Author != "":
					p = authorname.DashParse{Parsed: true, Series: l, Title: r}
				}
			}
		}
		switch {
		case p.Author != "":
			if book.Author == "" {
				book.Author = p.Author
			}
			book.Title = p.Title
		case p.Parsed:
			if p.Series != "" && book.Series == "" {
				// The chapter-position check still applies: "Eldest - 02".
				book.Series = metadata.SeriesFromTitlePrefix([]string{p.Series, p.Title})
			}
			book.Title = p.Title
		default:
			// Not a two-part name: the last segment is the title, and the
			// first is the series unless either end is only a chapter position
			// ("02 - Eldest" filed one book per chapter under a series named
			// "02"). See metadata.SeriesFromTitlePrefix.
			parts := strings.Split(baseName, " - ")
			if len(parts) > 1 {
				if series := metadata.SeriesFromTitlePrefix(parts); series != "" && book.Series == "" {
					book.Series = series
				}
				book.Title = strings.TrimSpace(parts[len(parts)-1])
			} else {
				book.Title = baseName
			}
		}
	} else {
		book.Title = baseName
	}

	// NOTE: the placeholder is deliberately NOT cleared here, before this
	// fallback -- only on the defer at the top, after this has run.
	//
	// Clearing it first looks like an improvement (a book at
	// ".../Terry Pratchett/Mort - Unknown Author.mp3" would recover its author
	// from the directory) and is actively harmful under the organizer's own
	// layout, which is <root>/<author>/<title>/<file>. The IMMEDIATE parent is
	// then the TITLE, so opening this fallback yields
	// Author = "Pratchett 036" -- the book's own title as its author. That is
	// strictly worse than the placeholder: it still closes the AI nomination
	// gate, and unlike the placeholder nothing downstream can recognise it as
	// junk. Measured 2026-08-25; the guard test below pins it.
	//
	// The directory fallback becomes safe once
	// todo.d/20260825-directory-fallback-reads-title-as-author.md is fixed.
	// A file named only by its chapter number ("Eldest/98.mp3") has no title
	// in its name. Take the folder's name as the title and read the author
	// from the folder above it; otherwise this produced title "98", author
	// "Eldest". See metadata.ChapterTitleFromDirectory.
	// aboveTitle is set when the probe's parent sits ABOVE a title folder;
	// that folder may be a series named like the title, which
	// ExtractAuthorAboveTitle refuses.
	authorProbe, aboveTitle := path, ""
	if dirTitle, titleDir, ok := metadata.ChapterTitleFromDirectory(path, book.Title); ok {
		book.Title = dirTitle
		authorProbe, aboveTitle = titleDir, dirTitle
	} else if metadata.ParentIsTitleFolder(path, book.Title) {
		// "<author>/<title>/<title>.ext": the parent is the TITLE, so the
		// author is read from the folder above it.
		authorProbe, aboveTitle = filepath.Dir(path), book.Title
	}

	if book.Author == "" {
		book.Author = authorname.ExtractAuthorAboveTitle(authorProbe, aboveTitle)
		// The folder above a book is its author's or its series'.
		if book.Author != "" && FolderNameEvidence().IsSeriesName(book.Author) {
			book.Author = ""
		}
	}

	if book.Position <= 0 {
		if p := metadata.DetectVolumeNumber(book.Title); p > 0 {
			book.Position, book.positionFromTitle = p, true
		}
	}
}

// recoverNormalizedBookPath answers "is this segment file's book already
// filed under its parent directory?" and returns that directory if so.
//
// It exists because FilePath normalization is one-way and invisible: the scan
// walk always re-emits a multi-file book with one of its segment files as
// FilePath (segs[0], or for an album group the first file in arrival order; it
// makes no store calls, so it cannot know the row moved), while the row itself
// stays at the directory. Every scan after the first therefore looks the book up at a path
// that no longer has a row.
//
// The ownership check is the load-bearing part. Finding *a* book at the parent
// directory is not enough -- a directory can hold a different book than the one
// this segment belongs to, and writing chapters or a scan-cache entry to the
// wrong book is worse than writing none. The row must demonstrably own THIS
// file, i.e. carry a BookFile whose path is exactly the one we were asked about.
func recoverNormalizedBookPath(bookFilePath string) string {
	info, statErr := os.Stat(bookFilePath)
	if statErr != nil || info.IsDir() {
		// Only a FILE path can have been normalized away from.
		return ""
	}

	dirPath := filepath.Dir(bookFilePath)
	dirBook, derr := getStore().GetBookByFilePath(dirPath)
	if derr != nil || dirBook == nil {
		return ""
	}

	files, ferr := getStore().GetBookFiles(dirBook.ID)
	if ferr != nil {
		return ""
	}
	for _, bf := range files {
		if bf.FilePath == bookFilePath {
			return dirPath
		}
	}
	return ""
}

// createSingleFileBookFile gives a genuinely single-file book its one
// book_file row, without moving the book row to its parent directory.
//
// Two things it deliberately does, both of which look like they could be
// dropped and cannot:
//
//  1. It passes the file EXPLICITLY rather than letting createBookFilesForBookWithAudio
//     scan the directory. With a nil segment list that function reads the whole
//     containing folder and turns every audio file in it into a row for THIS
//     book -- fine when the folder is the book, catastrophic when two
//     single-file books share one folder, which is the ordinary case for an
//     unorganized library.
//
//  2. It stats first and does nothing for a directory. A book whose FilePath is
//     a directory but which has no book_file rows is a different defect, and
//     papering over it with a single row pointing at the folder would make the
//     scan cache stamp a directory inode's mtime and size -- the exact VALUE
//     grain mismatch the per-file cache exists to remove.
//
// Failure is never fatal to the scan: the book is already saved, and a missing
// book_file row costs an incremental skip, not data.
func createSingleFileBookFile(book *Book, scanLog logger.Logger) {
	if book == nil || book.FilePath == "" {
		return
	}
	info, err := os.Stat(book.FilePath)
	if err != nil || info.IsDir() {
		return
	}
	// SegmentFiles is empty for a genuinely single-file book, so fall back to
	// the book's own path. A len==1 SegmentFiles whose element differs from
	// FilePath would file the row somewhere the book-grain stamp mirror cannot
	// match (it requires files[0].FilePath == book.FilePath).
	//
	// FilePath == SegmentFiles[0] is guaranteed ONLY for single-file groups,
	// and those are the only books that reach this function: the scan worker
	// sends every book with len(SegmentFiles) > 1 to createBookFilesForBookWithAudio
	// instead. It does NOT hold for multi-file books in general. The album-group
	// site in groupFilesIntoBooks deliberately keeps FilePath on the first file
	// in arrival (alphabetical) order while SegmentFiles is the natural-sorted
	// clone -- see the comment there -- so for those books SegmentFiles[0] is a
	// different file. Nothing may use SegmentFiles[0] as a book's lookup key;
	// FilePath is the key. If a site ever produces a one-element SegmentFiles
	// whose element differs from FilePath, this needs to pass book.FilePath.
	segs := book.SegmentFiles
	if len(segs) == 0 {
		segs = []string{book.FilePath}
	}
	// The media info ProcessFile read from book.FilePath is this row's audio:
	// hand it over so the row is written with the duration and codec already
	// in hand rather than Duration 0 (the 2026-09-23 "Monster Makers" row).
	var knownInfo map[string]*mediainfo.MediaInfo
	if book.fileMediaInfo != nil {
		knownInfo = map[string]*mediainfo.MediaInfo{book.FilePath: book.fileMediaInfo}
	}
	createBookFilesForBookWithAudio(book.FilePath, segs, scanLog, keepFilePath, book.SegmentHashes, knownInfo, maxDirectoryBookFiles, nil)
}

// withoutRetiredClaims returns files minus the ones a retired book_file row
// claims by path, when bookID is a retired shell (some retired version was
// retired out of it). For any other book it returns files unchanged: a book
// that is not a shell cannot hold rows on a retired version's file, and its
// retired-claim check already ran in checkFileOwnership. A claim is never a
// reason to mint a second row on one file, so those files are skipped and
// logged; the retired rows keep them.
func withoutRetiredClaims(bookID string, files []string, scanLog logger.Logger) ([]string, error) {
	store := getStore()
	shell, err := isRetiredShell(store, bookID)
	if err != nil || !shell {
		return files, err
	}
	kept := make([]string, 0, len(files))
	for _, f := range files {
		rows, err := database.BookFileRowsAtPath(store, f)
		if err != nil {
			return nil, fmt.Errorf("book_file lookup for %s: %w", f, err)
		}
		claimed := slices.ContainsFunc(rows, func(r database.BookFile) bool { return r.Retired })
		if claimed {
			scanLog.Warn("not giving retired shell %s a row on %s: a retired version holds that file",
				logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(f))
			continue
		}
		kept = append(kept, f)
	}
	return kept, nil
}

// otherBookInFolder returns the ID of another existing book, in the trash or not,
// that has a row on one of files, or "" when none has. A book without rows whose
// path is a folder must not be expanded over such files as if they were its own:
// the upsert leaves their rows with the book that owns them but takes the caller's
// track and disc numbers, which would be positions counted over the whole folder,
// and the files nobody has a row for are as likely that book's as this one's.
func otherBookInFolder(store scannerStore, bookID string, files []string) (string, error) {
	gone := map[string]bool{}
	for _, f := range files {
		rows, err := database.BookFileRowsAtPath(store, f)
		if err != nil {
			return "", fmt.Errorf("book_file lookup for %s: %w", f, err)
		}
		for _, r := range rows {
			if r.Retired || r.BookID == bookID || gone[r.BookID] {
				continue
			}
			b, err := store.GetBookByID(r.BookID)
			if err != nil {
				return "", fmt.Errorf("owner lookup %s for %s: %w", r.BookID, f, err)
			}
			if b != nil {
				return b.ID, nil
			}
			gone[r.BookID] = true // a dangling row claims nothing
		}
	}
	return "", nil
}

// normalizeToDirectory / keepFilePath name createBookFilesForBookWithAudio's
// normalizeBookPath argument at the call sites, because a bare true/false there
// says nothing about which of the two very different behaviours is wanted.
const (
	normalizeToDirectory = true
	keepFilePath         = false
)

// applyTagPositionsIfTrusted decides, once for the whole book, whether the
// track/disc numbers its tags state may replace the positional ones, and applies
// them to every row when they may.
//
// bfs must be EVERY file of ONE book and placements[i] the position file i's tag
// states (zero when the tag read failed). createBookFilesForBookWithAudio is the only
// place book_file rows are created for a scanned book and it builds all of them
// in one call before one BatchUpsertBookFiles, so the whole book is always in
// view here; both of its scan call sites already run inside the per-book worker
// pool, so this adds no serial pass over the library.
//
// The guard is metadata.JudgeTagPositions, the same one maintenance.tag-backfill
// uses: tag numbers are taken only when every file has a tag track, the
// (disc, track) pairs are distinct, and either every file or no file carries a
// disc tag. On refusal the rows keep the positional TrackNumber they were built
// with (i+1 in segment-list order) and get no tag DiscNumber, TrackCount or
// DiscCount — nothing half-applied, so a book is never part tag-numbered and
// part positional. RawTags and Title are unaffected either way.
func applyTagPositionsIfTrusted(bfs []*database.BookFile, placements []metadata.TagPlacement, bookFilePath string, scanLog logger.Logger) {
	if len(bfs) == 0 {
		return
	}
	// Key by the row's fresh ULID, not its path: JudgeTagPositions needs
	// distinct keys, and a segment list can repeat a path (album groups are
	// concatenated without dedup). With path keys two rows of one path would
	// share one entry of the accepted map, so each would be moved to whichever
	// placement was stored last rather than its own. The basename is only there
	// to make the reason readable.
	keys := make([]string, len(bfs))
	for i, bf := range bfs {
		keys[i] = bf.ID + ":" + filepath.Base(bf.FilePath)
	}
	verdict, why, accepted := metadata.JudgeTagPositions(keys, placements)
	if verdict == metadata.TagTakePositions {
		for i, bf := range bfs {
			metadata.ApplyTagPlacement(bf, accepted[keys[i]])
		}
		return
	}
	// A single-file book is refused only when its tag has no track number,
	// which is the ordinary untagged single-file shape and changes nothing
	// (it stays track 1); keep that out of the Info log.
	logf := scanLog.Info
	if len(bfs) == 1 {
		logf = scanLog.Debug
	}
	logf("tag track/disc numbers not used for book %s (%d files, %s: %s); keeping positional track order",
		logger.SanitizeLogValue(bookFilePath), len(bfs), verdict, logger.SanitizeLogValue(why))
}

// Bounds on the directory-book shape. See groupFilesIntoBooks for the rule they
// enforce and the prod measurement they are drawn from (2026-09-19 census of
// 76,267 books / 550,847 book_file rows).
const (
	// directoryBookFastSampleFiles is the historical sample: the first three
	// files of a directory. In a SMALL directory they must be tagged and agree,
	// and the other files must not be another book (smallFolderHoldsAnotherBook).
	directoryBookFastSampleFiles = 3

	// directoryBookFastSampleMaxDirFiles is how big a directory may be before
	// the three-file sample stops counting as evidence about the rest. Chosen
	// to sit comfortably above a normal chapterized audiobook (a few dozen
	// chapter files at most) and far below the shelves that produced the
	// defect.
	directoryBookFastSampleMaxDirFiles = 24

	// maxDirectoryBookFiles is the hard ceiling on how many files one book may
	// claim out of a single flat directory, regardless of how unanimous the
	// evidence is. 250 sits just above the 205 books (0.27% of the library)
	// measured holding more than 200 book_file rows — i.e. above every book in
	// the healthy body of the distribution and below nothing legitimate we can
	// find. It is deliberately a refusal, not a truncation: a book silently
	// owning the first 250 of 1,494 files is a worse record than no book at
	// all, because nothing downstream can tell it is partial.
	maxDirectoryBookFiles = 250
)

// noBookFileLimit lifts createBookFilesForBookWithAudio's maxDirectoryBookFiles
// backstop, for a book already proven to be one chapter sequence.
const noBookFileLimit = -1

// createBookFilesForBookLimited is createBookFilesForBookWithAudio without
// known media info: it takes an explicit file ceiling (noBookFileLimit for
// none) and the run's counters, which count a ceiling refusal for the run
// summary (nil: not counted).
func createBookFilesForBookLimited(bookFilePath string, segmentFiles []string, scanLog logger.Logger, normalizeBookPath bool, knownHashes map[string]string, maxFiles int, rc *scanRunCounters) string {
	return createBookFilesForBookWithAudio(bookFilePath, segmentFiles, scanLog, normalizeBookPath, knownHashes, nil, maxFiles, rc)
}

// createBookFilesForBookWithAudio creates the book_file rows of one book.
// If segmentFiles is nil, it scans dirPath for all audio files.
// If segmentFiles is provided, only those specific files become BookFile records.
// After creating book files, if book.FilePath points to a file (not a directory),
// it normalizes it to the parent directory.
// knownHashes (filePath→hash) lets callers pass hashes already computed during
// the dedup check (PERF-2b) to avoid a second os.Open.
// The returned string is the path the book row LIVES AT once this function is
// done, or "" if it did not move it.
//
// Returning it is not a convenience. The normalization block below can rewrite
// the stored FilePath to the containing directory, and until 2026-08-24 nothing
// told the caller. The caller went on using the path it passed IN, which no
// longer matched any row, and TWO consumers then failed silently on the miss:
//
//   - writeBackScanCache found no row, so the book never acquired a scan-cache
//     entry at all and every scan counted it in scanCacheNoRowCount;
//   - PersistChaptersForBook found no row and returned quietly (its comment
//     classifies "a stale path" as a benign data condition), so the book's
//     chapters were never persisted at all.
//
// Measured on prod 2026-08-24: books stored under a normalized directory path
// had last_scan_mtime = nil, while a single-file book -- which never reaches
// this function, so is never normalized -- had a real timestamp. Handing the
// caller the new path lets it keep its in-memory Book in step with the row,
// which fixes both consumers with one change.
//
// SCOPE -- do not read more into this than it does. Populating the scan-cache
// entry does NOT yet make the next scan SKIP the book, and an earlier version
// of this comment wrongly said it did. Two independent things still defeat the
// skip, both measured 2026-08-24:
//
//  1. KEY GRAIN. GetScanCacheMap keys the cache by book.FilePath -- now the
//     directory -- but the walk emits, and classifySkipFile looks up, the
//     SEGMENT file path. The lookup misses on every scan.
//  2. VALUE GRAIN. This path hands writeBackScanCache a DIRECTORY to stat, so
//     the stored size is the directory inode's (128 bytes in the measurement),
//     never the segment's. Aligning the keys alone would still fail the size
//     comparison.
//
// The scan cache is keyed per-BOOK while the skip decision is made per-FILE;
// closing that needs per-file cache keying, which is tracked separately. What
// this function's return value fixes is chapter persistence and the no-row
// counter -- both real, neither a skip.
//
// knownInfo is filePath → media info this scan ALREADY read for that file. A
// row whose file is in knownInfo takes its duration and codec from there (see
// bookfileaudio.EnsureDuration) instead of being probed again or written with
// Duration 0. Only single-file books have such a value today: ProcessFile reads
// the one file; a multi-file book's segments are not read until chapter
// synthesis, which runs after the rows exist.
func createBookFilesForBookWithAudio(bookFilePath string, segmentFiles []string, scanLog logger.Logger, normalizeBookPath bool, knownHashes map[string]string, knownInfo map[string]*mediainfo.MediaInfo, maxFiles int, rc *scanRunCounters) string {
	return createBookFiles(bookFilePath, segmentFiles, scanLog, normalizeBookPath, knownHashes, knownInfo, maxFiles, rc, false)
}

// createBookFiles is createBookFilesForBookWithAudio. chosen says a person named
// segmentFiles as this book's files, so the ones without a row go to it even when
// another book has a row on a file of the folder; a scan has no such say.
func createBookFiles(bookFilePath string, segmentFiles []string, scanLog logger.Logger, normalizeBookPath bool, knownHashes map[string]string, knownInfo map[string]*mediainfo.MediaInfo, maxFiles int, rc *scanRunCounters, chosen bool) string {
	if getStore() == nil {
		return ""
	}

	dbBook, err := getStore().GetBookByFilePath(bookFilePath)
	if err != nil {
		// A store error is NOT "the row is still where you left it" -- we do not
		// know where it is. Returning "" is the only safe answer (the caller
		// must not be sent to a path we cannot confirm), but it was previously
		// returned with no log and no counter, so the two consumers below went
		// silently unserviced. Say so.
		warnSampled(&bookFileLookupErrCount, scanLog,
			"createBookFilesForBookWithAudio: book lookup failed for %s: %v "+
				"(chapters and scan-cache write-back skipped for this book)", bookFilePath, err)
		return ""
	}
	if dbBook == nil {
		// No row at this path. Before giving up, check whether THIS book was
		// normalized by an earlier scan and now lives at its parent directory.
		//
		// Without this, a book normalized on its first scan can never recover:
		// every later scan re-emits a segment file as FilePath, finds no row there, and
		// returns "" -- so the caller keeps the dead path and BOTH consumers
		// miss again, forever. The 2026-08-24 fix closed the path that CREATES
		// the desync; this is the path that REPAIRS the rows it already made.
		if recovered := recoverNormalizedBookPath(bookFilePath); recovered != "" {
			bookFilePathRecoveredCount.Add(1)
			// The rows exist, as in the rescan branch below: the same check
			// for files replaced in place.
			if row, rerr := getStore().GetBookByFilePath(recovered); rerr == nil && row != nil {
				if files, ferr := getStore().GetBookFiles(row.ID); ferr == nil {
					refreshReplacedSameBookFiles(files, knownHashes, scanLog)
				}
			}
			return recovered
		}
		return ""
	}

	// normalizedPath stays "" unless the normalization block below actually
	// moves the row. "" means "the row is still where you left it".
	var normalizedPath string

	// Check if book files already exist
	existing, _ := getStore().GetBookFiles(dbBook.ID)
	if len(existing) > 0 {
		// Rescan: the rows exist. Re-check them for files replaced in place
		// (different bytes at a stored path) and refresh those through the
		// scanner upsert; unchanged files cost one stat. The rows are not
		// rebuilt: tag positions were judged at import, and with a nil
		// segment list the directory glob below could attach other files.
		refreshReplacedSameBookFiles(existing, knownHashes, scanLog)
		return ""
	}

	if frozen, ferr := frozenITunesFolderBook(context.Background(), bookFilePath); frozen || ferr != nil {
		scanLog.Warn("not giving book %s file rows from the iTunes folder %s: other books may share it (check error: %v)",
			logger.SanitizeLogValue(dbBook.ID), logger.SanitizeLogValue(bookFilePath), ferr)
		return ""
	}

	// If no specific files provided, scan the directory
	scanDir := bookFilePath
	info, statErr := os.Stat(bookFilePath)
	if statErr == nil && !info.IsDir() {
		scanDir = filepath.Dir(bookFilePath)
	}

	if len(segmentFiles) == 0 {
		entries, rerr := os.ReadDir(scanDir)
		if rerr != nil {
			return ""
		}
		audioExts := make(map[string]bool)
		for _, ext := range config.AppConfig.SupportedExtensions {
			audioExts[ext] = true
		}
		for _, entry := range entries {
			if entry.IsDir() {
				continue
			}
			ext := strings.ToLower(filepath.Ext(entry.Name()))
			if path := filepath.Join(scanDir, entry.Name()); audioExts[ext] && !audioext.IsScratch(path) && !takenOffItsBook(getStore(), path, entry, scanLog) {
				segmentFiles = append(segmentFiles, path)
			}
		}
		// os.ReadDir is alphabetical ("Chapter 10" before "Chapter 2"). This
		// list IS the positional order a book falls back to when its tag
		// numbers are refused, so put it in natural order.
		slices.SortFunc(segmentFiles, util.CompareNatural)
	}

	// A retired shell with no rows of its own must not be given a live row on a
	// file a retired row holds: every scan route that reaches a shell (its own
	// path, its organizer ID, a re-sorted segment list) ends here, so this is
	// the backstop behind checkFileOwnership and lookupScanExisting.
	scannedCount := len(segmentFiles)
	segmentFiles, claimErr := withoutRetiredClaims(dbBook.ID, segmentFiles, scanLog)
	if claimErr != nil {
		warnSampled(&bookFileLookupErrCount, scanLog,
			"createBookFilesForBookWithAudio: retired-claim check failed for book %s: %v "+
				"(no book_file rows created; the next scan retries)", logger.SanitizeLogValue(dbBook.ID), claimErr)
		return normalizedPath
	}
	if scannedCount > 0 && len(segmentFiles) == 0 {
		return normalizedPath // every file is a retired version's: nothing to mint
	}

	// The hard bound's backstop, on the SHAPE rather than on one branch.
	//
	// It sits here, after the directory expansion and OUTSIDE the
	// `len(segmentFiles) == 0` block, because this is the single place where a
	// book's rows are minted and every route arrives at it: the nil-segment
	// directory expansion above, an album group's explicit list, and
	// DetectMultiFileGroup's. Until 2026-09-20 it was inside that block, so an
	// explicit 1,494-entry list walked straight past it and created the very
	// rows the grouping refusal exists to prevent.
	//
	// What it does NOT do, despite an earlier comment here claiming it: cover
	// the 205 already-oversized books. The `len(existing) > 0` branch above
	// returns before this point, so a rescan of a book that already HAS its
	// rows never reaches here. What it does cover is the window that made those
	// books -- a directory-shaped row minted by one pass and expanded by a
	// later one, which is the 10-day gap measured between the Gene Wolfe book's
	// created_at and its book_files'.
	//
	// Refuse rather than truncate: create no rows at all and say so loudly. The
	// files are left unimported by this pass, which is the visible failure; a
	// book silently owning an arbitrary 250 of them is the invisible one.
	//
	// A book proven to be one chapter sequence (Book.chapterSequence) is
	// passed maxFiles = noBookFileLimit: the ceiling is a stand-in for that
	// proof, not a limit on how long a book may be.
	if maxFiles >= 0 && len(segmentFiles) > maxFiles {
		if rc != nil {
			rc.ceilingRefused.Add(1)
		}
		scanLog.Warn("refusing to give book %s %d book_file rows from %s (limit %d): "+
			"a single flat directory holding this many audio files is an author shelf, not one book; "+
			"no book_file rows were created for it",
			logger.SanitizeLogValue(dbBook.ID), len(segmentFiles),
			logger.SanitizeLogValue(scanDir), maxDirectoryBookFiles)
		return normalizedPath
	}

	// shared: the folder holds files of another book. Those rows are re-read below
	// but keep their positions, and this book gets no rows of its own.
	shared := false
	if statErr == nil && info.IsDir() && !chosen {
		owner, oerr := otherBookInFolder(getStore(), dbBook.ID, segmentFiles)
		if owner != "" || oerr != nil {
			scanLog.Warn("not giving book %s file rows from %s: book %s has rows on files there (check error: %v)",
				logger.SanitizeLogValue(dbBook.ID), logger.SanitizeLogValue(scanDir), logger.SanitizeLogValue(owner), oerr)
		}
		if oerr != nil {
			return normalizedPath
		}
		shared = owner != ""
	}
	var storedRows []*database.BookFile // of a shared folder, parallel to bfs

	bfs := make([]*database.BookFile, 0, len(segmentFiles))
	// tagPlacements[i] is the position the tag of bfs[i] states. It is appended
	// in the same statement group as bfs, never indexed by the loop counter, so
	// a future `continue` in the loop cannot shift one slice against the other.
	tagPlacements := make([]metadata.TagPlacement, 0, len(segmentFiles))
	// present[i] is whether the os.Stat of bfs[i] succeeded. It is what lets the
	// upsert clear a stored Missing=true: the scanner is the one writer that has
	// just looked at the disk. Appended alongside bfs for the same reason as
	// tagPlacements.
	present := make([]bool, 0, len(segmentFiles))
	for i, filePath := range segmentFiles {
		var stored *database.BookFile
		if shared {
			if stored = storedBookFileAt(filePath, scanLog); stored == nil {
				continue
			}
			storedRows = append(storedRows, stored)
		}
		trackNum := i + 1
		ext := strings.ToLower(filepath.Ext(filePath))
		var sizeBytes int64
		fi, statErr := os.Stat(filePath)
		if statErr == nil {
			sizeBytes = fi.Size()
		}

		bf := &database.BookFile{
			ID:               ulid.Make().String(),
			BookID:           dbBook.ID,
			FilePath:         filePath,
			OriginalFilename: filepath.Base(filePath),
			Format:           strings.TrimPrefix(ext, "."),
			FileSize:         sizeBytes,
			TrackNumber:      trackNum,
		}

		// Read the file's tags so we capture EVERY tag losslessly (RawTags) and
		// remember the track/disc position the tag states. Whether that position
		// replaces the positional TrackNumber above is decided after the loop,
		// once for the whole book (see the JudgeTagPositions call below): a
		// per-file "tag wins when present" rule is what let a rip tagged
		// "track 1" on every chapter import with every file at track 1.
		// A failed read leaves a zero placement, which refuses the book.
		placement := readScannedFileTagsAndHash(bf, filePath, knownHashes[filePath], scanLog)

		// The upsert below merges with whatever row already owns this PATH.
		// This book has no rows of its own (its own rows are handled by
		// refreshReplacedSameBookFiles above), so a stored row here belongs
		// to another book. When its content hash
		// differs, the file was replaced (our own tag writes record the new
		// digest): probe its real duration and codec so the merge can tell a
		// re-tag from a different recording; see probeReplacedFileAudio.
		if stored == nil && statErr == nil {
			stored = storedBookFileAt(filePath, scanLog)
		}
		probedReplaced := false
		if stored != nil && hashKnownToDiffer(bf.FileHash, stored.FileHash) {
			probeReplacedFileAudio(bf, filePath, scanLog)
			probedReplaced = true
		}

		// A new row must not be written with Duration 0 when the file is
		// readable: ABS reports a book's duration as the sum of its rows, so a
		// 0 here shows the book as "0" in the app. Skipped when:
		//   - the replaced-file probe above already read this file;
		//   - the stored row at this path holds a duration AND both hashes are
		//     known and equal: the merge keeps that stored duration, so a probe
		//     is wasted work and a failed one would leave a failure record beside
		//     the kept value. An UNKNOWN hash on either side is not enough: the
		//     merge cannot tell a replaced file from the same one, so the probe
		//     must run and its value wins (otherwise a wrong stored duration
		//     becomes permanent once the hash is filled in);
		//   - the stored row is at the attempt ceiling (DurationUnreadable) and
		//     the hashes are not known to differ: it stays there until an
		//     explicit ResetDuration instead of being re-probed on every scan
		//     (the merge restores the stored stage). A ceiling reached through
		//     timeouts is re-probed: a slow disk is not a bad file;
		//   - the file could not be stat'ed (nothing to read).
		sameKnownBytes := stored != nil && stored.FileHash != "" && bf.FileHash != "" &&
			stored.FileHash == bf.FileHash
		sameStored := stored != nil && !hashKnownToDiffer(bf.FileHash, stored.FileHash)
		storedSettled := (sameKnownBytes && stored.DurationState() == database.DurationKnown) ||
			(sameStored && stored.DurationState() == database.DurationUnreadable &&
				!database.IsDurationTimeoutError(stored.Scan.DurationOK.LastError))
		if statErr == nil && !probedReplaced && !storedSettled {
			known := bookfileaudio.Known{
				Info:           knownInfo[filePath],
				SingleFileBook: len(segmentFiles) == 1,
			}
			if dbBook.Duration != nil {
				known.BookDurationSec = *dbBook.Duration
			}
			// Same bytes as a stored row at this path: carry its duration stage
			// so a failed probe counts toward the attempt ceiling.
			seedDurationStage(bf, stored)
			bookfileaudio.EnsureDuration(bf, known, scanLog)
		}

		bfs = append(bfs, bf)
		tagPlacements = append(tagPlacements, placement)
		present = append(present, statErr == nil)
	}

	if shared {
		for i, bf := range bfs {
			st := storedRows[i]
			bf.TrackNumber, bf.TrackCount, bf.DiscNumber, bf.DiscCount = st.TrackNumber, st.TrackCount, st.DiscNumber, st.DiscCount
		}
	} else {
		applyTagPositionsIfTrusted(bfs, tagPlacements, bookFilePath, scanLog)
		placeOnDiscFolders(bfs, tagPlacements, nil)
	}

	if len(bfs) > 0 {
		rows := make([]database.ScannedBookFile, len(bfs))
		for i, bf := range bfs {
			rows[i] = database.ScannedBookFile{File: bf, Present: present[i]}
		}
		if !shared {
			if oerr := takeOrphanRows(getStore(), dbBook.ID, segmentFiles, scanLog); oerr != nil {
				scanLog.Warn("no file rows created for book %s, the next scan retries: %v", logger.SanitizeLogValue(dbBook.ID), oerr)
				return normalizedPath
			}
		}
		if _, serr := upsertScannedRows(getStore(), rows); serr != nil {
			scanLog.Warn("failed to batch upsert book files for book %s: %v", dbBook.ID, serr)
		}
	}

	// Normalize book.FilePath to directory if it currently points to a file.
	//
	// ModifyBook writes ONLY FilePath onto the row as it stands under the book's
	// write stripe. dbBook was loaded at the top of this function and is stale by
	// now: BatchUpsertScannedBookFiles above recomputes the book's Duration and
	// FileSize and writes them, while dbBook still carries the pre-batch values
	// (nil on a first import). UpdateBook's preserve-on-nil guard covers
	// Description, VersionNotes, the five BookSig* fields, Author and Series — it
	// does NOT cover Duration or FileSize, so writing the snapshot back put a nil
	// over both and destroyed what the recompute had just stored.
	//
	// This branch fires when Book.FilePath points at a file rather than a
	// directory, i.e. single-file audiobooks — so without this every single-file
	// book the scanner imports had its totals computed and then erased inside this
	// one function.
	//
	// This site used to re-read by hand and, when that read failed, write the
	// stale snapshot anyway: a deliberate trade of a derived total for a correct
	// path. ModifyBook removes the trade. The re-read is atomic with the write, so
	// a failure now writes nothing at all rather than writing something wrong.
	if normalizeBookPath && statErr == nil && !info.IsDir() {
		dirPath := filepath.Dir(bookFilePath)
		written, updateErr := modifyBookRecorded(dbBook.ID, scanHistorySource, func(cur *database.Book) error {
			cur.FilePath = dirPath
			return nil
		})
		switch {
		case updateErr != nil:
			scanLog.Warn("failed to normalize FilePath for book %s: %v", dbBook.ID, updateErr)
		case written == nil:
			scanLog.Warn("book %s disappeared before FilePath normalization; not reporting a move", dbBook.ID)
		default:
			// ONLY on a successful write. If the write failed the row still
			// lives at the path the caller passed in, and reporting a move that
			// did not happen would send the caller's scan-cache write-back and
			// chapter persistence to a path with no row -- reintroducing the
			// exact bug this return value exists to close, in the error path.
			normalizedPath = dirPath
		}
	}

	if len(segmentFiles) > 0 {
		scanLog.Debug("Created %d book files for book %s", len(segmentFiles), dbBook.Title)
	}
	return normalizedPath
}

// createSegmentsForBook is deprecated and removed — use createBookFilesForBookWithAudio instead.

// parseCueFile reads a CUE sheet and returns the audio files it references.
// CUE files use FILE "name.mp3" BINARY/WAVE/MP3 to list tracks.
func parseCueFile(cuePath string) (title string, files []string) {
	data, err := os.ReadFile(cuePath)
	if err != nil {
		return "", nil
	}
	dir := filepath.Dir(cuePath)
	lines := strings.SplitSeq(string(data), "\n")
	for line := range lines {
		line = strings.TrimSpace(line)
		// Extract TITLE from top-level TITLE "..."
		if strings.HasPrefix(strings.ToUpper(line), "TITLE ") && title == "" {
			title = extractQuotedValue(line)
		}
		// Extract FILE references
		if strings.HasPrefix(strings.ToUpper(line), "FILE ") {
			fname := extractQuotedValue(line)
			if fname != "" {
				full := filepath.Join(dir, fname)
				if _, err := os.Stat(full); err == nil {
					files = append(files, full)
				}
			}
		}
	}
	return title, files
}

// parseM3UFile reads an M3U/M3U8 playlist and returns the audio files it references.
func parseM3UFile(m3uPath string) []string {
	data, err := os.ReadFile(m3uPath)
	if err != nil {
		return nil
	}
	dir := filepath.Dir(m3uPath)
	var files []string
	for line := range strings.SplitSeq(string(data), "\n") {
		line = strings.TrimSpace(line)
		if line == "" || strings.HasPrefix(line, "#") {
			continue
		}
		// Resolve relative paths
		full := line
		if !filepath.IsAbs(line) {
			full = filepath.Join(dir, line)
		}
		if _, err := os.Stat(full); err == nil {
			files = append(files, full)
		}
	}
	return files
}

// extractQuotedValue extracts the value between the first pair of double quotes.
func extractQuotedValue(line string) string {
	start := strings.Index(line, "\"")
	if start < 0 {
		return ""
	}
	end := strings.Index(line[start+1:], "\"")
	if end < 0 {
		return ""
	}
	return line[start+1 : start+1+end]
}

// findPlaylistGroupings scans a directory for CUE/M3U files and returns
// groups of audio files they reference. Each group maps to a single book.
// Returns: map of group name -> list of audio file paths
func findPlaylistGroupings(dirPath string, audioFiles []string) map[string][]string {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil
	}

	groups := make(map[string][]string)
	// Track which audio files are claimed by a playlist
	claimed := make(map[string]bool)

	for _, entry := range entries {
		if entry.IsDir() {
			continue
		}
		ext := strings.ToLower(filepath.Ext(entry.Name()))
		full := filepath.Join(dirPath, entry.Name())

		switch ext {
		case ".cue":
			title, files := parseCueFile(full)
			if len(files) == 0 {
				continue
			}
			if title == "" {
				title = strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
			}
			// Only include files that are in our audioFiles set
			var matched []string
			audioSet := make(map[string]bool)
			for _, af := range audioFiles {
				audioSet[af] = true
			}
			for _, f := range files {
				if audioSet[f] && !claimed[f] {
					matched = append(matched, f)
					claimed[f] = true
				}
			}
			if len(matched) > 0 {
				groups[title] = matched
			}

		case ".m3u", ".m3u8":
			files := parseM3UFile(full)
			if len(files) == 0 {
				continue
			}
			title := strings.TrimSuffix(entry.Name(), filepath.Ext(entry.Name()))
			audioSet := make(map[string]bool)
			for _, af := range audioFiles {
				audioSet[af] = true
			}
			var matched []string
			for _, f := range files {
				if audioSet[f] && !claimed[f] {
					matched = append(matched, f)
					claimed[f] = true
				}
			}
			if len(matched) > 0 {
				groups[title] = matched
			}
		}
	}

	return groups
}

// quickReadAlbum reads just the album tag from an audio file without full processing.
func quickReadAlbum(filePath string) string {
	f, err := os.Open(filePath)
	if err != nil {
		return ""
	}
	defer f.Close()
	m, err := tag.ReadFrom(f)
	if err != nil {
		return ""
	}
	return strings.TrimSpace(m.Album())
}

// quickReadMultiFileInfo reads album, album_artist, and track tags from an
// audio file in one open/parse pass, returning a MultiFileInfo for the
// multi-file detector. Best-effort: unreadable files yield an info with
// only Path populated.
func quickReadMultiFileInfo(filePath string) MultiFileInfo {
	info := MultiFileInfo{Path: filePath}
	f, err := os.Open(filePath)
	if err != nil {
		return info
	}
	defer f.Close()
	m, err := tag.ReadFrom(f)
	if err != nil {
		return info
	}
	info.Album = strings.TrimSpace(m.Album())
	info.AlbumArtist = strings.TrimSpace(m.AlbumArtist())
	tn, tt := m.Track()
	info.TrackNum = tn
	info.TotalTracks = tt
	return info
}

// groupFilesIntoBooks groups audio files from a single directory into logical books.
// When all files in a directory share the same non-empty album tag, they become a
// single directory-based Book (with segments created later). Otherwise, each file
// is treated as an individual Book (existing hash-based dedup handles linking).
// groupFilesIntoBooks groups a directory's audio files into logical books.
//
// onFileScanned, if supplied, is invoked once per file as the tag-reading pass
// walks them. It exists because this loop is the longest uninterrupted stretch
// of work in a scan: it opens and reads tags from every file in one directory.
// A library kept as a single flat folder of tens of thousands of files spends
// its entire scan inside this one call, so per-directory progress reporting
// cannot see it -- there is only ever one directory -- and the stuck-op
// watchdog kills the scan while it is working. Variadic so the existing
// callers and tests need no change.
//
// The rules (groupFilesByRules) decide from the files alone. A group they
// form over files that already belong to separate books is then handed back
// to those books (deferGroupsToOwnership): the save would refuse it, and a
// refused group is never read, stamped or cleared of its rescan flag.
func groupFilesIntoBooks(ctx context.Context, files []string, onFileScanned ...func()) []Book {
	books := groupFilesByRules(ctx, files, onFileScanned...)
	if books == nil || ctx.Err() != nil {
		return books
	}
	books = splitWholeBookGroups(ctx, books)
	if ctx.Err() != nil {
		return nil
	}
	books = splitWholeCopies(ctx, books)
	if ctx.Err() != nil {
		return nil
	}
	markSharedDirectory(books)
	books = deferGroupsToOwnership(ctx, books)
	markLoosePieces(books)
	return books
}

// markSharedDirectory marks every multi-file book of a folder that holds other
// books too, so its row keeps its first file as its path (see
// Book.sharesDirectory). Two copies of Bastion loose in the import folder
// were otherwise filed at the import folder itself: a book whose path is every
// other book's folder, titled after whichever file there sorts first.
func markSharedDirectory(books []Book) {
	if len(books) < 2 {
		return
	}
	for i := range books {
		if len(books[i].SegmentFiles) > 1 {
			books[i].sharesDirectory = true
		}
	}
}

// groupFilesByRules is groupFilesIntoBooks' grouping by the files alone:
// tags, names, playlists and durations, never who owns the files.
func groupFilesByRules(ctx context.Context, files []string, onFileScanned ...func()) []Book {
	noteFile := func() {
		for _, fn := range onFileScanned {
			if fn != nil {
				fn()
			}
		}
	}
	if len(files) <= 1 {
		var books []Book
		for _, f := range files {
			books = append(books, Book{
				FilePath: f,
				Format:   strings.ToLower(filepath.Ext(f)),
			})
		}
		return books
	}

	// Pieces a splitting tool cut out of one recording say so in their names
	// ("Outbound Flight_063m_07s_64h__126m_15s_28h"), which is stronger
	// evidence than any tag, so they are taken out first. The rest of the
	// folder goes through the rules below as if they were not there.
	if groupingRuleOn(ruleTimeRanges) {
		if books, rest := timeRangeBooks(ctx, files); len(books) > 0 {
			return append(books, groupFilesByRules(ctx, rest, onFileScanned...)...)
		}
	}

	// MAYDEPLOY-G1: multi-file audiobook detection — if the folder contains
	// N≥3 audio files matching a sequential naming pattern (Chapter NN,
	// Part N of M, (NN of MM), bare NN, etc.) AND ≥75% of files share an
	// album or album_artist tag, treat the whole folder as ONE Book with
	// N BookFiles rather than letting the existing per-file paths kick in.
	if len(files) >= 3 {
		infos := make([]MultiFileInfo, len(files))
		for i, f := range files {
			// This is the longest uninterrupted stretch of a scan — a tag read
			// per file in the directory. A flat library of tens of thousands of
			// files spends its whole scan here, so a cancel that is not observed
			// in this loop is a cancel not observed for minutes. Returning a nil
			// (partial) result is safe: the caller discards it on ctx error.
			if ctx.Err() != nil {
				return nil
			}
			infos[i] = quickReadMultiFileInfo(f)
			noteFile()
		}
		if ok, sorted := DetectMultiFileGroup(infos, DefaultMultiFileConfig()); ok && len(sorted) > maxDirectoryBookFiles {
			// The ceiling applies to this path too. This detector is the
			// STRONGER rule -- a sequential naming pattern plus a shared album
			// -- but "stronger" is not "unbounded": the 2,162-row organized
			// folder measured on 2026-09-19 is this shape, and a book of that
			// size is not made correct by the evidence being better. Fall
			// through to the album pass below, where the same ceiling splits
			// it, rather than returning one book here.
			logger.WarnCtx(ctx, "scanner refusing multi-file group: too many files for one book",
				"dir", filepath.Dir(sorted[0].Path),
				"count", len(sorted),
				"limit", maxDirectoryBookFiles,
			)
		} else if ok {
			segs := make([]string, len(sorted))
			for i, s := range sorted {
				segs[i] = s.Path
			}
			// The detector orders by ONE number per stem, and for "Part 1,
			// Chapter 03" it reads the chapter, interleaving the parts.
			orderByChapterPosition(segs)
			logger.InfoCtx(ctx, "scanner multi-file group detected",
				"dir", filepath.Dir(segs[0]),
				"count", len(segs),
				"first", filepath.Base(segs[0]),
				"last", filepath.Base(segs[len(segs)-1]),
			)
			return []Book{{
				FilePath:     segs[0],
				Format:       strings.ToLower(filepath.Ext(segs[0])),
				SegmentFiles: segs,
			}}
		}
	}

	// The directory-book verdict: claim the WHOLE directory as one book, with
	// FilePath = the directory and no segment list, which makes
	// createBookFilesForBookWithAudio re-enumerate the folder and mint one row per audio
	// file in it (see the hard bound there). It is the only branch in this
	// function that claims files it never looked at, so the evidence it demands
	// has to scale with how many files that is.
	//
	// Until 2026-09-19 it demanded the same three files no matter how big the
	// directory was: `sampleSize := min(3, len(files))`. A flat iTunes author
	// shelf whose first three entries happen to be consecutive chapters of one
	// work therefore collapsed into ONE book — measured in prod, a 1,494-file
	// Gene Wolfe shelf recorded as a single 404.9-hour "book", and 205 books
	// library-wide holding 20.1% of every book_file row. Two bounds now apply.
	// Bound 1, fast half. A SMALL directory keeps the three-file sample exactly
	// as it was: three of N really is most of N here, and reading only three
	// tags is why this shortcut exists. This is the common folder in the
	// library, so it must not get slower.
	if len(files) <= directoryBookFastSampleMaxDirFiles {
		var firstAlbum string
		allSame := true
		for i := range min(directoryBookFastSampleFiles, len(files)) {
			album := quickReadAlbum(files[i])
			if album == "" {
				allSame = false
				break
			}
			if firstAlbum == "" {
				firstAlbum = util.NormalizeString(album)
			} else if util.NormalizeString(album) != firstAlbum {
				allSame = false
				break
			}
		}
		// The sample says what most of the folder is, not that nothing else is
		// in it. Until 2026-12-24 three chapters that sorted first claimed every
		// other book loose in a small author folder, under the author's name.
		if allSame && len(files) > directoryBookFastSampleFiles {
			albums := make([]string, len(files))
			for i, f := range files {
				albums[i] = quickReadAlbum(f)
			}
			another, err := smallFolderHoldsAnotherBook(ctx, files, albums)
			if err != nil {
				return nil // canceled: the caller discards a partial result
			}
			allSame = !another
		}
		if allSame && firstAlbum != "" && len(files) > 1 {
			return []Book{directoryBook(files)}
		}
	}

	// ONE album-tag pass for everything else, feeding BOTH the unanimity test
	// (bound 1's slow half) and the mixed-directory grouping below.
	//
	// Deliberately one pass and not two. A first cut of this fix ran a separate
	// unanimity loop before this one, so a large unanimous folder read every
	// album tag TWICE -- in the function whose own doc comment calls this the
	// longest uninterrupted stretch of a scan, and on exactly the folders the
	// stuck-op watchdog kills. The map below answers both questions, and the
	// ctx check and noteFile() checkpoint cover the whole of it.
	albumGroups := make(map[string][]string) // normalized album -> file paths
	albumOf := make(map[string]string)       // file path -> album as tagged
	var noAlbum []string
	for _, f := range files {
		// A cancel not observed in this loop is a cancel not observed for
		// minutes on a flat library. Returning nil (partial) is safe: the
		// caller discards it on ctx error.
		if ctx.Err() != nil {
			return nil
		}
		album := quickReadAlbum(f)
		noteFile()
		if album == "" {
			noAlbum = append(noAlbum, f)
		} else {
			key := util.NormalizeString(album)
			albumGroups[key] = append(albumGroups[key], f)
			albumOf[f] = album
		}
	}

	// Bound 1, slow half + bound 2. Above a small directory, three files are
	// not evidence about the other N-3, so the directory verdict now requires
	// EVERY file to carry the same album tag -- which the pass above has just
	// established exactly.
	//
	// Bound 2 is the hard ceiling that no amount of agreement overrides. A
	// single flat directory holding more than maxDirectoryBookFiles audio files
	// is almost certainly an author shelf or a dumping ground, not one work:
	// the measured library has a median of a handful of files per book and only
	// 205 of 76,267 books above 200. A unanimous album tag across 1,494 files
	// is more likely one publisher writing the author's name into every ALBUM
	// tag than a 400-hour book. The refusal is logged, because a silent one is
	// indistinguishable from the folder simply being mixed -- and it must not
	// be allowed to leak out through the album-group branch below either, which
	// is what the same ceiling there is for.
	if len(noAlbum) == 0 && len(albumGroups) == 1 && len(files) > 1 {
		for album, group := range albumGroups {
			if len(group) != len(files) {
				break
			}
			if len(files) > maxDirectoryBookFiles {
				logger.WarnCtx(ctx, "scanner refusing directory-book verdict: too many files in one flat directory",
					"dir", filepath.Dir(files[0]),
					"count", len(files),
					"limit", maxDirectoryBookFiles,
					"album", album,
				)
				break
			}
			return []Book{directoryBook(files)}
		}
	}

	// How many album tags the folder's files disagree on, and how many files
	// carry one, counted before the playlist groups join albumGroups below.
	tagAlbums := len(albumGroups)
	tagged := len(files) - len(noAlbum)

	if len(noAlbum) == 0 && tagAlbums > 1 {
		if book, ok := numberedAlbumBook(ctx, files, albumOf); ok {
			logger.InfoCtx(ctx, "scanner folder of numbered album tags grouped as one book", "dir", filepath.Dir(files[0]), "count", len(files))
			return []Book{book}
		}
		if ctx.Err() != nil {
			return nil
		}
	}

	// For files with no album tag, try CUE/M3U playlist grouping as fallback
	if len(noAlbum) > 1 {
		dirPath := filepath.Dir(noAlbum[0])
		plGroups := findPlaylistGroupings(dirPath, noAlbum)
		if len(plGroups) > 0 {
			claimed := make(map[string]bool)
			for _, groupFiles := range plGroups {
				for _, f := range groupFiles {
					claimed[f] = true
				}
			}
			// Merge playlist groups into albumGroups
			for title, groupFiles := range plGroups {
				key := "pl:" + util.NormalizeString(title)
				albumGroups[key] = append(albumGroups[key], groupFiles...)
			}
			// Reduce noAlbum to only unclaimed files
			var remaining []string
			for _, f := range noAlbum {
				if !claimed[f] {
					remaining = append(remaining, f)
				}
			}
			noAlbum = remaining
		}
	}
	playlistGrouped := len(albumGroups) > tagAlbums

	// A folder of chapter-titled files numbered by a contiguous leading index
	// or disc-track pair ("01-03 <chapter title>") is one book. Every stem
	// has its own title, so no chapter key groups them, and with partly
	// unreadable tags no album claims them all. A playlist is explicit
	// evidence and wins; disagreeing album tags mean separate books.
	if !playlistGrouped && tagAlbums <= 1 {
		if book, facts, ok := folderChapterBook(ctx, files, tagged, tagAlbums, playlistGrouped); ok {
			logger.InfoCtx(ctx, "scanner folder of chapter-titled files grouped as one book",
				"dir", filepath.Dir(files[0]), "count", len(files), "median_sec", facts.MedianSec, "disc_track_pairs", facts.DiscTrackPairs)
			return []Book{book}
		}
		if ctx.Err() != nil {
			return nil
		}
	}

	// Untagged files that are the rest of the folder's ONE album group join
	// it. A partial download leaves some files of a book with unreadable
	// tags: the readable ones form the album group and, until 2026-12-02, the
	// rest were left to consolidateChapterGroups as a second book (or one
	// book per file). Only files whose chapter key a tagged member carries,
	// and whose joined set proves one book, join (foldUntaggedIntoAlbum), so
	// an untagged book of another name -- or a shelf of whole books sharing
	// the name -- stays apart.
	if !playlistGrouped && tagAlbums == 1 && len(noAlbum) > 0 && groupingRuleOn(ruleFoldUntagged) {
		thresholdSec := chapterThresholdMin() * 60
		for album, albumFiles := range albumGroups {
			grown, rest, ferr := foldUntaggedIntoAlbum(ctx, albumFiles, noAlbum, thresholdSec)
			if ferr != nil {
				return nil // canceled: the caller discards a partial result on ctx error
			}
			albumGroups[album], noAlbum = grown, rest
		}
	}

	var books []Book
	for _, albumFiles := range albumGroups {
		// The same ceiling as the directory verdict, on the same SHAPE. A
		// unanimous author shelf that the verdict above refuses lands here as
		// ONE album group holding every file, and emitting it as a single book
		// with an N-entry SegmentFiles recreates precisely the record the
		// refusal was for -- a 1,494-row "book" -- differing only in that its
		// FilePath is a file rather than the directory. Refusing in one place
		// and not the other is not a bound at all.
		//
		// The group is not one book, but it is not one book per file either:
		// until 2026-09-28 it was, and a flat 1,188-file Bible folder became
		// 1,188 books. subGroupOversizedAlbum sub-groups it by filename stem
		// instead. See there for what an author shelf still gets.
		if len(albumFiles) > maxDirectoryBookFiles {
			books = append(books, subGroupOversizedAlbum(ctx, albumFiles)...)
			continue
		}
		if len(albumFiles) > 1 {
			// Multi-file book: use first file as FilePath, store all files for
			// segment creation. The files arrive in os.ReadDir (alphabetical)
			// order, and SegmentFiles is the positional order the book falls
			// back to when its tag numbers are refused, so the segments are put
			// in natural order ("Chapter 2" before "Chapter 10"). FilePath is
			// deliberately still albumFiles[0] as before: it is the book's
			// lookup key until createBookFilesForBookWithAudio normalizes it to the
			// directory, and changing which file it names would stop a rescan
			// from finding a row that was never normalized.
			segs := slices.Clone(albumFiles)
			slices.SortFunc(segs, util.CompareNatural)
			books = append(books, Book{
				FilePath:     albumFiles[0],
				Format:       strings.ToLower(filepath.Ext(albumFiles[0])),
				SegmentFiles: segs,
			})
		} else {
			books = append(books, Book{
				FilePath: albumFiles[0],
				Format:   strings.ToLower(filepath.Ext(albumFiles[0])),
			})
		}
	}
	// Apply chapter consolidation to files with no album tag and no playlist
	// claim. Groups of ≥ 3 files sharing a numbered base title that are
	// individually short are merged into one multi-file book.
	books = append(books, consolidateChapterGroups(ctx, noAlbum)...)
	return books
}

// directoryBook is the directory-book verdict for files, the audio files of ONE
// folder that groupFilesIntoBooks was handed (already filtered by the walk's
// partial-download guard): a book at the folder's path that owns exactly those
// files. See Book.directoryFiles.
func directoryBook(files []string) Book {
	return Book{
		FilePath:       filepath.Dir(files[0]),
		Format:         strings.ToLower(filepath.Ext(files[0])),
		directoryFiles: slices.Clone(files),
	}
}

// scanSaves counts a scan's successful saves, and how many of them created a
// book row.
type scanSaves struct{ saved, created atomic.Int64 }

type scanSavesKey struct{}

func saveCountedBook(ctx context.Context, book *Book) (*ownershipSkip, error) {
	// The save sets createdRowID only when it creates a row.
	before := book.createdRowID
	skip, err := saveBook(ctx, book)
	if err == nil && skip == nil {
		outcomeRunFrom(ctx).saved(book)
		if n, ok := ctx.Value(scanSavesKey{}).(*scanSaves); ok {
			n.saved.Add(1)
			if book.createdRowID != before {
				n.created.Add(1)
			}
		}
	}
	return skip, err
}

// saveBookToDatabase saves the book information to the database.
// ctx is used to abort early if the enclosing operation has been canceled —
// in particular, we snapshot the library root (libroot.Dir) at entry so goroutine
// workers never read the global config after it has been restored by test
// teardown (the CI race detected at scanner.go:1700).
func saveBookToDatabase(ctx context.Context, book *Book) (*ownershipSkip, error) {
	if ctx.Err() != nil {
		return nil, ctx.Err()
	}
	// Snapshot the fields we need from the global config so that even if
	// config.AppConfig is written by another goroutine (e.g. the next test's
	// setupTestServer) after this point, we use a consistent local copy.
	rootDir := libroot.Dir()

	// Prefer using the unified Store API when available
	if getStore() != nil {
		// Ownership first: before an author, series or work is created for this
		// book, and before the organizer-ID relink below can repoint an owning
		// book's FilePath at one of its own chapter files. A scanned "book"
		// whose files already belong to another book's book_file rows is a
		// fragment of that book, not a new one. See checkFileOwnership.
		//
		// A skip is returned as errFileOwnedByOtherBook beside its
		// *ownershipSkip record, not as nil: nil told every caller the book was saved, and they then created
		// book_file rows, chapters and a scan-cache stamp against whatever book
		// the path lookups found -- the owner.
		verdict, ownErr := checkFileOwnership(book)
		if ownErr != nil {
			scanRunCountersFrom(ctx).ownershipLookupErr.Add(1)
			return nil, fmt.Errorf("skipping import of %s: file ownership undeterminable: %w", book.FilePath, ownErr)
		}
		if verdict.skip {
			released, err := releaseReplacedPaths(ctx, getStore(), verdict)
			if err != nil {
				return nil, fmt.Errorf("skipping import of %s: %w", book.FilePath, err)
			}
			if released {
				if verdict, ownErr = checkFileOwnership(book); ownErr != nil {
					return nil, fmt.Errorf("skipping import of %s: file ownership undeterminable: %w", book.FilePath, ownErr)
				}
			}
		}
		if verdict.skip {
			return verdict.asSkip(book.FilePath), errFileOwnedByOtherBook
		}
		// A part handed back to the book that owns its file
		// (deferGroupsToOwnership) is saved onto THAT book or not at all, and
		// this is decided before the file is hashed, so the outcome the walk
		// predicted (handedBackPartRefused) cannot be pre-empted by the
		// block-list skip below.
		if skip, err := refuseHandedBackPart(ctx, getStore(), book, verdict); skip != nil || err != nil {
			return skip, err
		}

		// Compute file hash variants for deduplication/state mapping.
		// If ProcessFile pre-computed the hash, reuse it to avoid a second read.
		var fileHash *string
		var fileSize *int64
		var originalFileHash *string
		var organizedFileHash *string
		precomputedHash := book.FileHash
		var hash string
		var hashErr error
		if precomputedHash != "" {
			hash = precomputedHash
		} else {
			hash, hashErr = ComputeFileHash(book.FilePath)
		}
		if hashErr == nil && hash != "" {
			// Check if this hash is blocked
			blocked, err := getStore().IsHashBlocked(hash)
			if err != nil {
				defaultLog.Warn("failed to check hash blocklist: %v", err)
			} else if blocked {
				defaultLog.Info("Skipping file %s: hash %s is blocked", book.FilePath, hash)
				return &ownershipSkip{Path: book.FilePath, Reason: "its content hash is on the block list", blocked: true}, errFileHashBlocked
			}

			fileHash = stringPtrValue(hash)
			originalFileHash = stringPtrValue(hash)
			if size, err := getFileSize(book.FilePath); err == nil {
				fileSize = &size
			}
			if rootDir != "" && pathutil.IsWithin(book.FilePath, rootDir) {
				organizedFileHash = stringPtrValue(hash)
			}
		}

		// The stored row this book already is -- at its path, named by its
		// organizer-ID tag, owning its files, or matching its content hash --
		// resolved ONCE, before any author, series or work row is resolved or
		// created. The relink and dedup branches below read it instead of
		// querying again. See scanExisting.
		found, err := lookupScanExisting(book, verdict, fileHash)
		if err != nil {
			return nil, err
		}
		if found.retired != nil {
			// Known retired content: the library already holds these bytes as
			// a version another book keeps out of its live files.
			return found.retired.asSkip(book.FilePath), errFileOwnedByOtherBook
		}
		if found.copyOf != nil {
			return &ownershipSkip{Path: book.FilePath, Owners: []string{found.copyOf.ID},
				Reason: fmt.Sprintf("a second copy of book %s, which is still at %s", found.copyOf.ID, found.copyOf.FilePath)}, errFileOwnedByOtherBook
		}
		// A scan writes nothing to a book put away, whichever way it was found:
		// at the path, or by the ID tag of a file that moved.
		for _, b := range []*database.Book{found.byPath, found.byOrgID} {
			if isPutAway(b) {
				files, err := scannedFilesOf(book)
				if err != nil {
					return nil, err
				}
				return &ownershipSkip{Path: book.FilePath, Owners: []string{b.ID}, trashedFiles: len(files),
					Reason: "left alone: it belongs to a trashed or merged-away book; restore that book to use it"}, errFileOwnedByOtherBook
			}
		}
		// The organizer-ID half of the handed-back check
		// (refuseHandedBackPart ran the path and owner half before the hash
		// step): the book the file's tag names must be the part's book too.
		if why := book.handBack.refusal(found); why != "" {
			return &ownershipSkip{Path: book.FilePath, Owners: []string{book.handBack.bookID}, Reason: why}, errFileOwnedByOtherBook
		}
		// Before any author, series, work or version link is written for it.
		if skip, err := refuseNewFrozenITunesBook(ctx, book, found); skip != nil || err != nil {
			return skip, err
		}
		// An entry without files is not filled with a book listed elsewhere.
		if skip, err := stubAtItsPath(ctx, getStore(), book, found.byPath); err != nil {
			return nil, fmt.Errorf("skipping import of %s: %w", book.FilePath, err)
		} else if skip != nil {
			return skip, errFileOwnedByOtherBook
		}
		// A new book whose audio the library has already is not imported.
		// A copy in the library folder of a book stored outside it is judged
		// where its path would be taken over, below.
		if found.byPath == nil && found.byOwner == nil && found.byOrgID == nil && !copyOfOutsideBook(rootDir, book.FilePath, found.byHash) {
			if skip, err := holdKnownCopy(ctx, getStore(), book, found, fileHash); skip != nil || err != nil {
				if err != nil {
					return nil, err
				}
				return skip, errFileOwnedByOtherBook
			}
		}
		// An EXISTING row keeps its title, author, series and position
		// whatever source the scanned value came from (a tag, the file name,
		// the folder or the AI parse; scan_identity_hold.go), and the
		// narrator the folder parse would change (owner, 2026-10-05: the new
		// parse is for searches and new imports only). Decided here, before
		// any author, series or work row is created from those values, so a
		// rescan, a move or a rename neither rewrites the row nor leaves
		// orphan rows behind. What the scan read is captured first: where it
		// differs from what the row keeps, it is recorded as a proposal after
		// the merge.
		scanned := scannedIdentityFor(book)
		hold := mergeHolds(holdIdentityForExisting(book, found.row()), holdFolderFieldsForExisting(book, found.row()))

		// Resolve author/series with conflict-aware get-or-create semantics.
		var authorIDs []int
		var authorID *int
		if hold.author {
			authorID = hold.authorID
		} else {
			ids, err := resolveAuthorIDs(book.Author)
			if err != nil {
				return nil, err
			}
			authorIDs = ids
			if len(authorIDs) > 0 {
				authorID = &authorIDs[0]
			}
		}
		var seriesID *int
		var seriesPos int
		if hold.series {
			seriesID = hold.seriesID
		} else {
			sid, pos, err := resolveSeriesID(book.Series, book.Author, authorID)
			if err != nil {
				return nil, err
			}
			seriesID, seriesPos = sid, pos
		}
		// The position stripped out of the series name is only information while
		// something records it. book.Position (from the file tags) wins when it
		// is set; the stripped number fills the gap when it is not.
		if seriesPos > 0 && book.Position <= 0 {
			book.Position = seriesPos
		}

		// Attempt Work association (normalize title + author).
		// Uses the per-scan worksLookupCache (MAYDEPLOY-H6) to avoid an
		// O(N) GetAllWorks scan per book.
		var workID *string
		if hold.work {
			// The title is held: the work stays the row's own.
			workID = hold.workID
		} else if book.Title != "" {
			canonical := util.NormalizeString(book.Title)
			if id := lookupWorkID(canonical, authorID); id != "" {
				wid := id
				workID = &wid
			}
			if workID == nil {
				newWork := &database.Work{Title: book.Title, AuthorID: authorID}
				created, err := getStore().CreateWork(newWork)
				if err == nil && created != nil {
					wid := created.ID
					workID = &wid
					// Make the new work visible to subsequent books in this scan.
					rememberCreatedWork(created)
				} else if isUniqueConstraintError(err) {
					// A parallel worker likely created the same work — bypass
					// the cache (it may be stale) and re-query.
					works, lookupErr := getStore().GetAllWorks()
					if lookupErr == nil {
						for _, w := range works {
							if util.NormalizeString(w.Title) == canonical &&
								((authorID == nil && w.AuthorID == nil) ||
									(authorID != nil && w.AuthorID != nil && *authorID == *w.AuthorID)) {
								wid := w.ID
								workID = &wid
								// Refresh the cache entry with the resolved ID
								// (found, not written by us: no generation bump).
								rememberResolvedWork(&w)
								break
							}
						}
					}
				}
			}
		}

		var seriesSequence *int
		if book.Position > 0 {
			seriesSequence = &book.Position
		}
		// A number with a fraction keeps it beside its whole part, as an edit
		// does (audiobooks.applySeriesPosition).
		var seriesPositionRaw *string
		if seriesSequence != nil || seriesID != nil && !hold.series {
			base := filepath.Base(book.FilePath)
			seriesPositionRaw = nullablePtr(metadata.PositionWithFraction(book.Position,
				strings.TrimSuffix(base, filepath.Ext(base)), filepath.Base(filepath.Dir(book.FilePath)), book.Title))
			if seriesPositionRaw != nil {
				seriesSequence = &book.Position
			}
		}
		var duration *int
		if book.Duration > 0 {
			duration = &book.Duration
		}

		// LibraryStateImported is the DEFAULT, not an observation: it means "this
		// scan derived no state for the row", which is why applyScannerFields
		// refuses to overlay it onto a row that already has one.
		ls := LibraryStateImported
		if book.LibraryState != "" {
			ls = book.LibraryState
		}
		dbBook := &database.Book{
			Title:             book.Title,
			AuthorID:          authorID,
			SeriesID:          seriesID,
			SeriesSequence:    seriesSequence,
			SeriesPositionRaw: seriesPositionRaw,
			FilePath:          book.FilePath,
			Format:            strings.TrimPrefix(book.Format, "."),
			Duration:          duration,
			WorkID:            workID,
			Narrator:          nullablePtr(book.Narrator),
			Language:          nullablePtr(book.Language),
			Publisher:         nullablePtr(book.Publisher),
			Description:       nullablePtr(book.Description),
			ASIN:              nullablePtr(book.ASIN),
			OpenLibraryID:     nullablePtr(book.OpenLibraryID),
			HardcoverID:       nullablePtr(book.HardcoverID),
			GoogleBooksID:     nullablePtr(book.GoogleBooksID),
			FileHash:          fileHash,
			FileSize:          fileSize,
			OriginalFileHash:  originalFileHash,
			OrganizedFileHash: organizedFileHash,
			LibraryState:      new(ls),
			Quantity:          new(1),
			SourceImportPath:  nullablePtr(book.SourceImportPath),
			NameIdentifiers:   scannedNameIdentifiers(book),
		}

		// Re-link by embedded AUDIOBOOK_ORGANIZER_ID: if the file contains our ID tag,
		// find the existing record and update its path (handles file moves/renames).
		if book.BookOrganizerID != "" {
			existingByOrgID, orgErr := found.byOrgID, found.orgErr
			if orgErr != nil {
				defaultLog.Warn("organizer-ID relink: looking up book %s failed (%v); saving %s by path instead",
					book.BookOrganizerID, orgErr, book.FilePath)
			} else if existingByOrgID != nil {
				if err := requireHeld(ctx, existingByOrgID.ID); err != nil {
					return nil, err
				}
				oldPath := existingByOrgID.FilePath
				relinked := false
				files, ferr := scannedFilesOf(book)
				if ferr != nil {
					return nil, ferr
				}
				stays, serr := pathStays(getStore(), existingByOrgID, book.FilePath)
				if serr != nil {
					return nil, serr
				}
				if err := moveRowsWithRelink(existingByOrgID.ID, files); err != nil {
					return nil, fmt.Errorf("re-link book %s to %s: %w", existingByOrgID.ID, book.FilePath, err)
				}
				// FilePath is the only field this relink owns. It is set on a
				// FRESH copy inside ModifyBook, not via a whole-row UpdateBook of
				// the row read above, which would revert every field another
				// writer committed since that read. A row already at the new path
				// (another scan relinked it first) is left alone.
				res, merr := modifyBookRecorded(existingByOrgID.ID, scanHistorySource, func(fresh *database.Book) error {
					if fresh.FilePath == book.FilePath || stays && fresh.FilePath == oldPath {
						return database.ErrSkipBookWrite
					}
					fresh.FilePath = book.FilePath
					relinked = true
					return nil
				})
				if merr != nil {
					return nil, fmt.Errorf("re-link book %s to %s: %w", existingByOrgID.ID, book.FilePath, merr)
				}
				if res != nil {
					if relinked {
						defaultLog.Info("re-linked book %s (moved from %s to %s)",
							existingByOrgID.ID, oldPath, book.FilePath)
					}
					return nil, nil
				}
				defaultLog.Warn("organizer-ID relink: book %s deleted before the write; saving %s by path instead",
					existingByOrgID.ID, book.FilePath)
			}
		}

		// supersededBook* records the predecessor row when a hash-duplicate is
		// version-linked below and a BRAND NEW Book ULID is minted for this
		// path. It is the untagged-move case: the file has no
		// AUDIOBOOK_ORGANIZER_ID tag to re-link by, so the moved file cannot
		// reuse its old row and the ABS sync identity (plus the listening
		// position keyed to the old ULID) has to be carried forward explicitly
		// once the new row exists. See followSyncIdentityOnVersionLink.
		var supersededBookID, supersededBookPath string
		// linkedVersionGroup is the group a content-hash branch below linked
		// this book into. Once the row exists (created or raced), the group is
		// handed to versionprimary (handOffLinkedGroup) so it ends with one
		// live primary.
		var linkedVersionGroup string

		// Upsert semantics with duplicate detection:
		// 1. The row at the file path (exact match; lookupScanExisting), or
		// else the one live book that owns every scanned file with all of
		// its present files among them -- checkFileOwnership's "rescan of
		// the same book". A segment list's path is only its first file, so a
		// re-sorted chapter order (or a first file whose row is marked Missing)
		// moves it; without this the per-segment
		// vote below matched the book to itself and minted a second row
		// version-linked to it, over the very same files.
		existing := found.byPath
		if existing == nil {
			existing = found.byOwner
		}

		// 2. If not found by path but we have a file hash, check for
		// duplicates via the hash indexes. lookupScanExisting ran them unless
		// the organizer-ID relink was expected to take over and did not (its
		// row was deleted first); lookupHashes runs them once either way, and
		// a failing store with no match skips the import (H5).
		if existing == nil && fileHash != nil && *fileHash != "" {
			if err := found.lookupHashes(book, fileHash); err != nil {
				return nil, err
			}
			existing = found.byHash

			if existing != nil {
				defaultLog.Debug("Found duplicate book by hash: %s (existing: %s, new: %s)",
					existing.Title, existing.FilePath, book.FilePath)

				// Check if these are already version-linked
				alreadyLinked := existing.VersionGroupID != nil && *existing.VersionGroupID != ""

				if copyOfOutsideBook(rootDir, book.FilePath, existing) {
					// The library copy becomes the book's file only when the
					// book has lost its own. Until 2026-12-25 any copy did,
					// and a book whose file was still in place silently
					// pointed at a stray one.
					moved := false
					if !isPutAway(existing) {
						if moved, err = relinkIsMove(getStore(), existing, book); err != nil {
							return nil, fmt.Errorf("skipping %s: whether its book moved is undeterminable: %w", book.FilePath, err)
						}
					}
					if !moved {
						return &ownershipSkip{Path: book.FilePath, Owners: []string{existing.ID}, copyKept: true,
							Reason: fmt.Sprintf("a copy of book %s, which keeps its path %s", existing.ID, existing.FilePath)}, errFileOwnedByOtherBook
					}
					defaultLog.Debug("Promoting organized path for %s", existing.Title)
				} else if alreadyLinked {
					// holdKnownCopy let it pass, so that book's file is gone.
					// It is not a rescan of it either: said, not swallowed.
					return linkedElsewhere(book, existing), errFileOwnedByOtherBook
				} else {
					// Link both records via version_group_id. Primary = the one in RootDir.
					h := sha256.Sum256([]byte(existing.ID + "|" + book.FilePath))
					groupID := fmt.Sprintf("vg-%x", h[:8])

					existingInRoot := rootDir != "" && pathutil.IsWithin(existing.FilePath, rootDir)
					newInRoot := rootDir != "" && pathutil.IsWithin(book.FilePath, rootDir)

					// Mark the one in RootDir as primary; if neither or both are in root, existing wins.
					existingPrimary := existingInRoot || !newInRoot
					newPrimary := newInRoot && !existingInRoot

					// ModifyBook, not UpdateBook: `existing` came from the hash
					// lookup above and writing it back whole reverts whatever
					// another writer committed in the meantime. Only the two
					// version columns are ours to set.
					if err := requireHeld(ctx, existing.ID); err != nil {
						return nil, err
					}
					if err := requirePathRowHeld(ctx, book.FilePath); err != nil {
						return nil, err
					}
					// Whether or not the link lands, the new row has this content.
					found.narrowFrom = append(found.narrowFrom, existing)
					linkedGroup, ok := linkVersionGroup(existing.ID, groupID, existingPrimary)
					if !ok {
						// The link did not land, so there is no group to join.
						// Minting one anyway would leave this new row carrying a
						// group ID no other row belongs to -- an orphan version
						// group, which reads downstream as "this book has other
						// versions" and lists none.
						defaultLog.Warn("Not linking %s as a version of %s: the group write did not land",
							book.FilePath, existing.FilePath)
					} else {
						// linkedGroup is normally groupID. When another writer
						// linked this row first, the write is skipped and their
						// group comes back instead, so the new row joins THAT
						// group rather than orphaning itself in a fresh one.
						dbBook.VersionGroupID = &linkedGroup
						dbBook.IsPrimaryVersion = joinPrimaryFlag(linkedGroup, groupID, newPrimary)
						merge.NarrowVisibility(dbBook, existing)
						linkedVersionGroup = linkedGroup
						defaultLog.Info("Auto-linked hash-duplicate as version group %s (primary=%s): %s <-> %s",
							linkedGroup, existing.FilePath, existing.FilePath, book.FilePath)
						// A new ULID is about to be minted for this path; remember
						// the row it supersedes so the sync identity can follow if
						// this turns out to be a move rather than a second copy.
						supersededBookID, supersededBookPath = existing.ID, existing.FilePath
					}
					// Fall through to create the new (non-primary) record below
					existing = nil
				}
			}
		}

		// 2b. Multi-file book dedup: hash every segment file individually and tally
		// votes per parent book. This correctly handles cases where the first file
		// was damaged/replaced (single-hash check above would miss it) and also
		// detects partial damage (bit rot) when only some files changed.
		if existing == nil && len(book.SegmentFiles) > 1 {
			// The vote (hashing every segment, keeping the hashes on
			// book.SegmentHashes for createBookFilesForBookWithAudio) runs once:
			// lookupScanExisting already ran it when nothing else matched.
			found.lookupSegments(book)

			if found.bySegments != nil {
				bestCount, threshold := found.segCount, found.segThreshold
				if bestCount >= threshold {
					matchedBook := found.bySegments
					if bestCount < len(book.SegmentFiles) {
						defaultLog.Warn(
							"Multi-file dedup: %d/%d files matched existing book %q — possible corruption or bit rot in %s",
							bestCount, len(book.SegmentFiles), matchedBook.Title, book.FilePath)
					} else {
						defaultLog.Debug("Multi-file dedup: all %d files matched existing book %q", bestCount, matchedBook.Title)
					}

					// Version-link the new path to the matched book; same logic as step 2 above.
					alreadyLinked := matchedBook.VersionGroupID != nil && *matchedBook.VersionGroupID != ""
					if alreadyLinked {
						return linkedElsewhere(book, matchedBook), errFileOwnedByOtherBook
					}
					h2 := sha256.Sum256([]byte(matchedBook.ID + "|" + book.FilePath))
					groupID := fmt.Sprintf("vg-%x", h2[:8])
					existingInRoot := rootDir != "" && pathutil.IsWithin(matchedBook.FilePath, rootDir)
					newInRoot := rootDir != "" && pathutil.IsWithin(book.FilePath, rootDir)
					matchedPrimary := existingInRoot || !newInRoot
					newPrimary := newInRoot && !existingInRoot
					// Same ModifyBook link as the single-hash branch above, and
					// the same rule when it does not land: no group on the new
					// row either, rather than an orphan group of one.
					if err := requireHeld(ctx, matchedBook.ID); err != nil {
						return nil, err
					}
					if err := requirePathRowHeld(ctx, book.FilePath); err != nil {
						return nil, err
					}
					// Whether or not the link lands, the new row has this content.
					found.narrowFrom = append(found.narrowFrom, matchedBook)
					linkedGroup, ok := linkVersionGroup(matchedBook.ID, groupID, matchedPrimary)
					if !ok {
						defaultLog.Warn("Multi-file dedup: not linking %s as a version of %s: the group write did not land",
							book.FilePath, matchedBook.FilePath)
					} else {
						dbBook.VersionGroupID = &linkedGroup
						dbBook.IsPrimaryVersion = joinPrimaryFlag(linkedGroup, groupID, newPrimary)
						merge.NarrowVisibility(dbBook, matchedBook)
						linkedVersionGroup = linkedGroup
						defaultLog.Info("Multi-file dedup: linked %q as version group %s (%d/%d files matched)",
							matchedBook.Title, linkedGroup, bestCount, len(book.SegmentFiles))
						// Same untagged-move follow as the single-hash branch above.
						supersededBookID, supersededBookPath = matchedBook.ID, matchedBook.FilePath
					}
					// Leave existing == nil so CreateBook runs below with the version fields set.
				} else {
					defaultLog.Debug("Multi-file dedup: best match %d/%d files (threshold %d) — treating as new book: %s",
						bestCount, len(book.SegmentFiles), threshold, book.FilePath)
				}
			}
		}

		if existing == nil {
			// Smart dedup: same-title books in the same directory may be two
			// COPIES of one book (an .m4b and an .mp3, or a second copy beside
			// the original) -- or they may be the chapter files of ONE book,
			// which share a folder and a title and must never be linked as
			// versions of each other. applySmartVersionLink decides which,
			// links only genuine copies, and elects exactly one primary; see
			// version_link.go for the predicate and the election rule.
			//
			// The sibling read, the election and the CreateBook below are all
			// held under one folder+title stripe. ProcessBooksParallel runs a
			// folder's files concurrently, and the row being decided for is
			// invisible to another worker until CreateBook lands, so without
			// that span two new files in one folder each read a primary-less
			// folder and each crown themselves. The lock is released the
			// moment the row exists.
			// Create-if-absent. The `existing == nil` above was read at the TOP
			// of this function, before the tag reads, hashing and
			// author/series/work resolution -- a span that takes seconds per
			// book on a full scan. Two writers that both read nil in that
			// window both reached CreateBook and both minted a row at the same
			// path; the version-link stripe below does not prevent it, because
			// it is keyed on folder+title and is a no-op for an ineligible row.
			// Take the path's own stripe and re-read inside it: whoever gets
			// here second now sees the first one's row and takes the rescan
			// merge path instead of minting a twin. See LockBookPath.
			unlockPath := LockBookPath(book.FilePath)
			raced, racedErr := getStore().GetBookByFilePath(book.FilePath)
			if racedErr != nil {
				unlockPath()
				return nil, fmt.Errorf("book lookup failed: %w", racedErr)
			}
			if raced != nil {
				// Another writer created this path while we were working.
				// Release the stripe -- there is nothing left to create -- and
				// fall through to the merge path below, which overlays the
				// scanner's fields onto the row that exists.
				unlockPath()
				if err := requireHeld(ctx, raced.ID); err != nil {
					return nil, err
				}
				defaultLog.Info("book row for %s was created concurrently; merging into %s instead of creating a second row",
					book.FilePath, raced.ID)
				existing = raced
				if len(found.narrowFrom) > 0 {
					if _, err := getStore().ModifyBook(raced.ID, func(cur *database.Book) error {
						if isPutAway(cur) {
							return database.ErrSkipBookWrite
						}
						merge.NarrowVisibility(cur, found.narrowFrom...)
						return nil
					}); err != nil {
						return nil, fmt.Errorf("keep %s as restricted as the book it copies: %w", book.FilePath, err)
					}
				}

				// Carry the version link across. A content-hash branch above
				// (single-hash duplicate, or multi-file segment dedup) may
				// already have written a group ID onto the PARTNER row and then
				// cleared `existing` so that the new row created here would join
				// it. The raced row IS that new row now, and the merge path
				// below does not carry the two version fields --
				// applyScannerFields deliberately owns neither. Without this,
				// the partner is left holding a group no other row belongs to:
				// the orphan version group this function's other branches
				// explicitly refuse to mint, which reads downstream as "this
				// book has other versions" and lists none.
				if dbBook.VersionGroupID != nil && *dbBook.VersionGroupID != "" {
					groupID, primary := *dbBook.VersionGroupID, dbBook.IsPrimaryVersion
					joined, heldGroup, merr := joinRacedRow(raced.ID, groupID, primary)
					if merr != nil {
						defaultLog.Warn("could not join raced row %s (%s) to version group %s: %v",
							raced.ID, book.FilePath, groupID, merr)
					} else if !joined {
						// ErrSkipBookWrite comes back as (unmodified row, nil),
						// so this is the branch that used to say nothing at all.
						// It is not benign: the partner was already linked into
						// `groupID` by linkVersionGroup above and now has no
						// second member, and if this row was elected primary the
						// group has no primary either (#3481's rule reads a nil
						// or false primary as NOT primary). Unwinding the
						// partner's link would race the writer that grouped this
						// row, so the partner stays in `groupID` and the
						// hand-off below gives that group its primary back.
						defaultLog.Warn("raced row %s (%s) already belongs to version group %q, "+
							"so it did not join %q; that group may now hold only %s; handing its primary on",
							raced.ID, book.FilePath, heldGroup, groupID, supersededBookID)
					}
					// Both stripes are released above; the hand-off takes the
					// group lock and then each member's write stripe.
					handOffLinkedGroup(ctx, groupID, rootDir)
					if heldGroup != "" && heldGroup != groupID {
						handOffLinkedGroup(ctx, heldGroup, rootDir)
					}
					if joined || heldGroup != "" {
						// The ABS sync identity and the listening position keyed
						// to the superseded ULID follow the row that won either
						// way: it is the record at this path now, whichever
						// group it ended up in.
						followSyncIdentityOnVersionLink(supersededBookID, supersededBookPath, raced.ID)
					}
				}
			} else {
				// The new row gets the id the worker minted and holds
				// (Book.newRowID, in every lock set resolveScanLockSet builds),
				// so it is created already locked. A hold that does not cover
				// it restarts the book with it (no-op outside the worker).
				if id := book.newRowID; id != "" {
					if err := requireHeld(ctx, id); err != nil {
						unlockPath()
						return nil, err
					}
					dbBook.ID = id
				}
				parentDir := filepath.Dir(book.FilePath)
				unlockVersionLink := lockVersionLinkFor(dbBook, parentDir)
				if versionLinkEligible(dbBook) {
					siblings, copyPaths, lookupErr := sameTitleInFolder(getStore(), dbBook.Title, parentDir, book.copyPaths)
					if lookupErr != nil {
						// Cannot tell whether this row has versions, so do not
						// guess one. Leaving it ungrouped keeps it visible in the
						// library, which is the safe side of this call.
						defaultLog.Warn("Version link skipped for %s: same-title lookup in %s failed: %v",
							book.FilePath, parentDir, lookupErr)
					} else if len(siblings) > 0 {
						// The link writes the siblings it joins to the new
						// row (their group, their primary flag, their ident:
						// rows), so the worker must hold them as it holds the
						// new row. A sibling the hold does not cover restarts
						// the book with it locked, before any write
						// (errScanLockWiden; no-op outside the worker).
						if err := requireHeld(ctx, versionLinkWrites(dbBook, siblings, copyPaths...)...); err != nil {
							unlockVersionLink()
							unlockPath()
							return nil, err
						}
						applySmartVersionLink(dbBook, siblings, parentDir, copyPaths...)
					}
				}

				merge.NarrowVisibility(dbBook, found.narrowFrom...)
				var createdBook *database.Book
				createdBook, err = getStore().CreateBook(dbBook)
				unlockVersionLink()
				// The path stripe is held across the re-read and the create, and
				// released only once the row exists (or failed to): that span is
				// the whole point of the lock.
				unlockPath()
				if err == nil {
					listedTitlesFrom(ctx).add(createdBook, book.Author, book.Series)
					// The id is spent: a later create for this book (its row
					// deleted and re-imported) mints and locks a fresh one.
					book.newRowID = ""
					// The scanner's own write: an AI-phase re-save must see it as
					// the baseline, not as another writer's change -- and, being
					// this scan's new import, takes values the identity hold
					// would keep off an existing row.
					book.rememberRow(dbBook)
					if createdBook != nil {
						book.createdRowID = createdBook.ID
					} else {
						book.createdRowID = dbBook.ID
					}
					// A multi-author credit's co-authors go into the junction.
					if createdBook != nil {
						creditScannedAuthors(getStore(), createdBook.ID, createdBook.AuthorID, authorIDs)
					}
					// A new primary book has never been asked about: mark it
					// for the identification driver (identification.advance).
					markNewPrimaryIdentDirty(createdBook, dbBook)
					// After both stripes are released: the hand-off takes the
					// group lock and then each member's write stripe.
					handOffLinkedGroup(ctx, linkedVersionGroup, rootDir)
					// Also after the stripes: folder-cover IO stays out of the
					// locked span (see fillFolderCover).
					fillFolderCover(dbBook)
					followSyncIdentityOnVersionLink(supersededBookID, supersededBookPath, dbBook.ID)
					// Check for metadata hash duplicates
					detectMetadataHashDuplicate(dbBook, defaultLog)
					if hooks := currentScanHooks(); hooks != nil {
						hooks.OnBookScanned(dbBook.ID, dbBook.Title)
						hooks.OnImportDedup(dbBook.ID)
					}
				}
				return nil, err
			}
		}

		// Rescan of an already-imported file (matched by path, or an existing
		// hash-duplicate whose organized path we are promoting above). Writing
		// the partial dbBook literal via a full-replace UpdateBook wiped every
		// Book field the scanner does not populate — fetched metadata, ratings,
		// Whisper transcriptions, media-info, review status, quarantine state,
		// lifecycle timestamps, etc. — because UpdateBook replaces the whole row
		// (data-loss bug).
		//
		// Fix (INVERT): start from the COMPLETE stored row and overlay ONLY the
		// fields the scanner is authoritative for. Everything else survives by
		// construction, so a newly-added Book field can never silently regress.
		//
		// ModifyBook, not UpdateBook: the overlay has to run against the row as
		// it stands at WRITE time. `existing` was read further up, and a
		// metadata apply, an AI parse write-back or a maintenance op can commit
		// in the gap between that read and this write -- on a full-library scan
		// the gap spans everything this function does per book, and metadata
		// applies run concurrently with scans by design. Overlaying a snapshot
		// and writing the whole row back reverts whatever landed in between,
		// with no error to show for it, because the write itself succeeds.
		// Inside the callback the row is re-read under the book's write stripe,
		// so "start from the complete existing row" is true at write time and
		// not merely at read time.
		//
		// applyScannerFields is pure and lockedFieldsForBook is read outside,
		// so the callback does no IO while the stripe is held.
		// The row is written from here: the worker must hold its scan lock.
		if err := requireHeld(ctx, existing.ID); err != nil {
			return nil, err
		}
		locked, ok := lockedFieldsForBook(getStore(), existing.ID)
		if !ok {
			defaultLog.Warn("metadata field state unreadable for book %s (%s); "+
				"treating every guarded field as locked so a scan cannot clobber a user edit",
				existing.ID, existing.FilePath)
		}
		// Changed-since-read wins: any tag-derived column another writer
		// changed after this worker took its snapshot keeps that writer's
		// value (mergeScannedKeepingForeignEdits). ModifyBook may run the
		// callback more than once; only the last run's count is kept.
		var snap *rowSnap
		if s, ok := book.rowSnaps[existing.ID]; ok {
			snap = &s
		}
		// The folder parse never rewrites an existing row's title, author or
		// series (owner, 2026-10-05: "search + new imports only"): those
		// columns are held as if locked, and maintenance.reparse-folder-names
		// lists the rows the parse would change for approval.
		mergeLocks := folderDerivedLocks(locked, book)
		// Nor does any other source (2026-10-06): every identity column the
		// row holds at write time is locked for the overlay
		// (identityMergeLocks), so a gap is filled and a value is never
		// replaced. Not for a row this scan created (a new import's AI-phase
		// re-save). The scanned values that differ become a proposal below.
		createdHere := book.createdRowID != "" && existing.ID == book.createdRowID
		guard := newIdentityGuard(existing, scanned)
		var heldKeys map[string]bool
		kept := 0
		// The row's title and author link at write time, before the overlay:
		// a change to either marks the book for the identification driver.
		var beforeTitle string
		var beforeAuthor *int
		heldForTrash := false
		// The size mark is about the whole book, and this scan may hold one
		// chapter of it: a book over the floor never gets the mark, and loses
		// one it has (its first scan saw only the files that had arrived).
		// Nothing else takes the mark off, and it hides the book from listeners.
		clearSuspicious := false
		if isSuspicious(dbBook.LibraryState) || isSuspicious(existing.LibraryState) {
			if over, ok := wholeBookOverFloor(getStore(), existing, book); ok && over {
				clearSuspicious = true
				dbBook.LibraryState = new(LibraryStateImported)
			}
		}
		stays, serr := pathStays(getStore(), existing, book.FilePath)
		if serr != nil {
			return nil, serr
		}
		written, uerr := modifyBookRecorded(existing.ID, scanHistorySource, func(cur *database.Book) error {
			locks := mergeLocks
			heldKeys = nil
			if !createdHere {
				locks, heldKeys = identityMergeLocks(mergeLocks, cur, guard)
			}
			beforeTitle, beforeAuthor = cur.Title, cur.AuthorID
			// Assigned, not incremented: ModifyBook may run this more than
			// once, and the run counter below is bumped once per book.
			heldForTrash = libraryStateHeldForTrash(cur, dbBook)
			stored := *cur
			kept = mergeScannedKeepingForeignEdits(cur, dbBook, locks, snap)
			keepWholeBookFields(cur, &stored, book)
			if stays && stored.FilePath == existing.FilePath {
				keepFileIdentity(cur, &stored)
			}
			if clearSuspicious && isSuspicious(cur.LibraryState) && scannerMayChangeLibraryState(cur) {
				cur.LibraryState = new(LibraryStateImported)
			}
			return nil
		})
		if uerr != nil {
			return nil, uerr
		}
		if written == nil {
			// The row was deleted between the lookup above and this write. Not
			// an error for the scan: the next scan re-imports the file.
			defaultLog.Warn("book %s (%s) disappeared before the rescan merge could be written; skipping",
				existing.ID, existing.FilePath)
			return nil, nil
		}
		if heldForTrash {
			scanRunCountersFrom(ctx).stateHeldForTrash.Add(1)
		}
		if kept > 0 {
			scanLockKeptFields.Add(int64(kept))
			defaultLog.Info("rescan of %s kept %d field(s) another writer changed while the file was being read",
				existing.ID, kept)
		}
		book.rememberRow(written)
		markRescanIdentDirty(written, beforeTitle, beforeAuthor)
		if !createdHere {
			userLocked := locked
			if !ok {
				// Unreadable locks were treated as all-locked for the overlay;
				// a proposal is only a listing, so it is still recorded.
				userLocked = nil
			}
			persistScanIdentityProposal(written.ID, written.FilePath,
				scanIdentityChanges(written, scanned, heldKeys, userLocked))
		}
		// A multi-author credit's co-authors, only when the scanner's primary
		// author is what the row now holds (creditScannedAuthors), and never
		// on a book whose author the user locked (or whose locks could not be
		// read, which the overlay above treats as locked): a co-author the
		// user removed must not come back from the tag on every rescan.
		if rescanMayCreditAuthors(locked, ok) {
			creditScannedAuthors(getStore(), written.ID, written.AuthorID, authorIDs)
		}
		// Check for metadata hash duplicates after update, against the row that
		// was actually written rather than a local copy of it.
		detectMetadataHashDuplicate(written, defaultLog)
		return nil, nil
	}

	return nil, fmt.Errorf("database store not initialized")
}

// markNewPrimaryIdentDirty marks a book the scan just created for the
// identification driver (identification.advance), when it is a primary book
// in the library's default view. created is CreateBook's result (nil when the
// store returned none), fallback the row the scan built. Best effort and
// nil-safe (database.MarkIdentDirtyBestEffort): never fails the import.
func markNewPrimaryIdentDirty(created, fallback *database.Book) {
	b := created
	if b == nil {
		b = fallback
	}
	if b == nil || b.ID == "" || !database.InLibraryDefaultView(b) {
		return
	}
	database.MarkIdentDirtyBestEffort(getStore(), b.ID, "scan: new primary book")
}

// markRescanIdentDirty marks a rescanned primary book for the identification
// driver when applyScannerFields changed its title or its author link: the
// question its identification asks changed. The store's retitle chokepoint
// marks a title change as well; a second mark only carries a newer epoch.
// Best effort and nil-safe: never fails the scan.
func markRescanIdentDirty(written *database.Book, beforeTitle string, beforeAuthor *int) {
	if written == nil || !database.InLibraryDefaultView(written) {
		return
	}
	if written.Title == beforeTitle && eqInt(written.AuthorID, beforeAuthor) {
		return
	}
	database.MarkIdentDirtyBestEffort(getStore(), written.ID, "scan: title or author changed")
}

// followSyncIdentityOnVersionLink carries a superseded book's ABS sync identity
// (its durable libraryItemId) and each user's listening position onto the
// freshly created row when a hash-duplicate version-link mints a NEW Book ULID
// for a path.
//
// Why the on-disk check decides it: the two situations reaching this point are
// indistinguishable from the DB alone.
//
//   - The predecessor's file is GONE -> the file was moved and, being untagged,
//     could not be re-linked to its own row. The new row is the live book, so
//     the identity must follow it or the device's place in the book is orphaned
//     on a row that points at a path that no longer exists.
//   - The predecessor's file still EXISTS -> a genuine second copy/version.
//     Both books are real; the identity stays on the original.
//
// Note the IsPrimaryVersion flag cannot be used as that signal: in this branch
// newPrimary is `newInRoot && !existingInRoot`, which the enclosing else-if
// has already excluded, so it is always false regardless of what happened on
// disk.
//
// Best-effort and never fails the import; merge.FollowBookIDChange logs at
// ERROR (with both book IDs) if the carry-forward fails, and is a no-op when
// the predecessor never had a sync identity minted.
func followSyncIdentityOnVersionLink(supersededID, supersededPath, newBookID string) {
	if supersededID == "" || supersededPath == "" || newBookID == "" {
		return
	}
	if _, err := os.Stat(supersededPath); err == nil {
		return // predecessor file still present: a second copy, not a move
	} else if !os.IsNotExist(err) {
		// Cannot prove the predecessor is gone (permissions, unmounted share).
		// Stay conservative and leave the identity where it is.
		defaultLog.Warn("sync-identity: cannot stat superseded book path %s, leaving identity on %s: %v",
			supersededPath, supersededID, err)
		return
	}
	merge.FollowBookIDChange(getStore(), supersededID, newBookID)
}

// ComputeSegmentFileHash computes SHA256 of the first 1MB of a file for use as
// a segment-level fingerprint. This lighter hash enables auto-relinking when
// files are moved on disk.
func ComputeSegmentFileHash(filePath string) (string, error) {
	f, err := os.Open(filePath)
	if err != nil {
		return "", err
	}
	defer f.Close()

	const maxBytes = 1024 * 1024 // 1 MB
	h := sha256.New()
	if _, err := io.CopyN(h, f, maxBytes); err != nil && err != io.EOF {
		return "", err
	}
	return hex.EncodeToString(h.Sum(nil)), nil
}

// computeFileHash is the digest implementation ComputeFileHash delegates to.
// It is a package variable only so a test can wrap it to count calls (see
// installHashCounter); production never reassigns it.
var computeFileHash = filehash.BookFileHash

// ComputeFileHash returns the canonical identity digest for filePath — the
// value that belongs in books.file_hash and book_files.file_hash.
//
// The algorithm itself lives in internal/filehash, which is the single entry
// point every writer of those columns must use; this wrapper exists only for
// the in-package callers that predate the split. New code OUTSIDE
// internal/scanner should call filehash.BookFileHash directly rather than
// routing through the scanner.
func ComputeFileHash(filePath string) (string, error) {
	return computeFileHash(filePath)
}

// getFileSize returns the size of a file in bytes. A folder has none: what the
// disk reports for one is the size of its listing, not of the audio in it.
func getFileSize(filePath string) (int64, error) {
	info, err := os.Stat(filePath)
	if err != nil {
		return 0, err
	}
	if !info.Mode().IsRegular() {
		return 0, fmt.Errorf("%s is not a file", filePath)
	}
	return info.Size(), nil
}

func stringPtrValue(s string) *string {
	copy := s
	return &copy
}

func nullablePtr(s string) *string {
	if strings.TrimSpace(s) == "" {
		return nil
	}
	return &s
}

// resolveAuthorIDs resolves the book's author credit to the author rows it
// names, in credit order: the first is the primary AuthorID, every one is a
// book_authors credit. A credit naming several people ("J.N. Chaney, Jonathan
// P. Brazee") is split only into authors that already exist
// (authorcredit.Resolve); otherwise the whole string is looked up and created
// when missing, as before 2026-10-04, when that whole-string create minted
// 1,597 author rows named after several people on production. A junk name, or
// a combined credit whose pieces are all different existing authors
// (authorcredit.ErrCombinedCredit), is no author: the book is saved without
// one rather than failing the save.
func resolveAuthorIDs(authorName string) ([]int, error) {
	trimmed := strings.TrimSpace(authorName)
	if trimmed == "" {
		return nil, nil
	}

	// Normalize collapsed initials: "J.B." → "J. B."
	for scannerInitialsRe.MatchString(trimmed) {
		trimmed = scannerInitialsRe.ReplaceAllString(trimmed, "$1 $2")
	}
	trimmed = strings.TrimSpace(trimmed)

	// The shared creation gate runs BEFORE the lookup, not just before the
	// create: an existing junk row ("read by narrator", "14 BBY") must not be
	// handed back either, or every rescan links more books to it. A junk name
	// means "this source carries no author", the same as an empty one, so the
	// book is saved with no author rather than failing the save.
	cleaned, why := personname.PrepareAuthorNameForCreation(trimmed)
	if why != "" {
		defaultLog.Debug("scanner: not creating author %q (%s)", logger.SanitizeLogValue(trimmed), why)
		return nil, nil
	}

	authors, err := authorcredit.Resolve(scannerAuthorStore{}, cleaned, authorcredit.PrepareGate)
	switch {
	case errors.Is(err, authorcredit.ErrCombinedCredit):
		defaultLog.Debug("scanner: not creating combined author %q (its parts are existing authors the splitter will not split)",
			logger.SanitizeLogValue(cleaned))
		return nil, nil
	case errors.Is(err, database.ErrImplausibleAuthorName):
		// Backstop: the store's gate refused a name the gate above let
		// through. Same meaning -- no author -- never a failed save.
		return nil, nil
	case err != nil:
		return nil, err
	}
	ids := make([]int, 0, len(authors))
	for _, a := range authors {
		ids = append(ids, a.ID)
	}
	return ids, nil
}

// scannerInitialsRe matches collapsed initials ("J.B.").
var scannerInitialsRe = regexp.MustCompile(`([A-Z]\.)([A-Z])`)

// scannerAuthorStore adapts the package store to authorcredit.Store, with the
// scanner's concurrent-create recovery: a unique-constraint error from a
// parallel worker's create re-reads the row.
type scannerAuthorStore struct{}

// Unwrap exposes the package store to database.AsCapability, so the shared
// resolver's title check (authorcredit.TitleSource) reaches it.
func (scannerAuthorStore) Unwrap() database.Store {
	s, _ := getStore().(database.Store)
	return s
}

func (scannerAuthorStore) GetAuthorByName(name string) (*database.Author, error) {
	a, err := getStore().GetAuthorByName(name)
	if err != nil {
		return nil, fmt.Errorf("author lookup failed: %w", err)
	}
	return a, nil
}

func (scannerAuthorStore) CreateAuthor(name string) (*database.Author, error) {
	author, err := getStore().CreateAuthor(name)
	if err != nil && !isUniqueConstraintError(err) {
		return nil, fmt.Errorf("author create failed: %w", err)
	}
	if err == nil {
		return author, nil
	}
	author, err = getStore().GetAuthorByName(name)
	if err != nil {
		return nil, fmt.Errorf("author lookup after conflict failed: %w", err)
	}
	if author == nil {
		return nil, fmt.Errorf("author conflict detected but author not found: %s", name)
	}
	return author, nil
}

// rescanMayCreditAuthors reports whether a rescan may add a tag's co-authors:
// only when the book's field locks were read (locksOK) and the author is not
// user-locked.
func rescanMayCreditAuthors(locked map[string]bool, locksOK bool) bool {
	return locksOK && !locked[database.FieldKeyAuthorName]
}

// bookAuthorsModifier is the junction write creditScannedAuthors needs.
type bookAuthorsModifier interface {
	database.BookModifier
	database.BookAuthorsModifier
}

// creditScannedAuthors records a multi-author credit's co-authors in the
// book's book_authors junction (the scanner writes only the primary AuthorID
// otherwise). Add-only, under the junction's lock (authorcredit.AddCredits):
// a credit a person or another writer added is never removed or reordered.
// Only when the written row's primary is the credit's first author, so a
// rescan whose author write was refused (a lock, a foreign edit) adds nothing.
// A book in the trash or merged away gets none, as the save above left its row.
// Best effort: a failure is logged, never fails the save.
func creditScannedAuthors(store bookAuthorsModifier, bookID string, primary *int, ids []int) {
	if len(ids) < 2 || primary == nil || *primary != ids[0] {
		return
	}
	authors := make([]database.Author, len(ids))
	for i, id := range ids {
		authors[i] = database.Author{ID: id}
	}
	if _, _, err := database.ModifyLiveBookAuthors(store, store, bookID, func(cur []database.BookAuthor) ([]database.BookAuthor, error) {
		next, changed := authorcredit.AddCredits(cur, bookID, primary, authors)
		if !changed {
			return nil, database.ErrSkipBookAuthorsWrite
		}
		return next, nil
	}); err != nil {
		defaultLog.Warn("scanner: could not record the co-authors of book %s: %v", bookID, err)
	}
}

// dropTitlePrefix removes a track number in front of a freshly read title
// (metadata.ImportedTitle). The app's own tag writer numbers the files of a
// multi-file book "03 - <book title>", so such a file read back on its own
// otherwise becomes a book titled with its track number. file is the audio
// file of a single-file book, "" for any other. The folder parse's copy of the
// title follows, so folderDerivedLocks still recognises it.
//
// The number is dropped, not taken as the series position: it is a track as
// often as a volume. The file name still holds it.
func dropTitlePrefix(b *Book, file string) {
	title := metadata.ImportedTitle(b.Title, file, b.Duration, config.AppConfig.SupportedExtensions)
	if title == b.Title {
		return
	}
	if b.folderParse.Title == b.Title {
		b.folderParse.Title = title
	}
	b.Title = title
}

// seriesFromTitle fills a book's missing position and series from its title
// and path: the volume number in the title (metadata.DetectVolumeNumber),
// then matcher.IdentifySeries, which refuses a series naming the book's
// author. A position it supplies is marked positionFromTitle.
func seriesFromTitle(b *Book) {
	if b.Position <= 0 {
		if p := metadata.DetectVolumeNumber(b.Title); p > 0 {
			b.Position, b.positionFromTitle = p, true
		} else {
			b.Position = p
		}
	}
	series, position := matcher.IdentifySeries(b.Title, b.FilePath, b.Author)
	if b.Series == "" && !metadata.NamesNoSeries(series) && !metadata.SameBookName(series, b.Title) && !taglineTitle(series, b.Title) {
		b.Series = series
	}
	if b.Position == 0 && position > 0 {
		b.Position, b.positionFromTitle = position, true
	}
}

// taglineTitle reports a title that is name and a genre tagline ("Night Falls:
// A LitRPG Adventure"): name is the book there, not its series.
func taglineTitle(name, title string) bool {
	rest, ok := strings.CutPrefix(title, name)
	return ok && name != "" && authorjunk.IsGenreTagline(strings.TrimLeft(rest, " :-"))
}

// resolveSeriesID resolves (get-or-create) the series row for seriesName and
// returns its ID plus the book POSITION that was lifted out of the name, 0 when
// none was found.
//
// 🔑 The position is returned rather than discarded, and that is the whole point
// of the second return value. It used to be dropped on the floor here -- the
// comment said "the scanner does not set SeriesSequence", which was true of this
// function but not of its callers, both of which have the book in hand and both
// of which write SeriesSequence from other sources. So the number that said
// where the book sat in its series was deleted from the name and recorded
// nowhere. Callers MUST write it into the book's sequence when the book has none
// yet, and must not overwrite one it already has.
//
// authorName is the book's author credit. A series that names the author, or
// one person of a composite credit (personname.NamesCredit), is refused --
// neither looked up nor created -- and (nil, 0, nil) comes back: it is the
// shape the "Series - Title" split gives "Author - Title". Which creator made
// prod's existing author-named series rows (3,188 filed under their own
// author, 2026-10-06) was not traced; this closes the scanner's own paths.
func resolveSeriesID(seriesName, authorName string, authorID *int) (*int, int, error) {
	trimmed := strings.TrimSpace(seriesName)
	if trimmed == "" {
		return nil, 0, nil
	}

	if metadata.IsCreditSeriesName(trimmed) {
		logger.InfoCtx(context.Background(),
			"scanner: refused a series that is a narrator credit", "series", trimmed)
		return nil, 0, nil
	}

	position := 0
	c := metadata.StripSeriesContamination(trimmed, "")
	switch {
	case c.Flag:
		logger.InfoCtx(context.Background(),
			"scanner: left a series name alone for review",
			"series", trimmed, "reason", string(c.FlagReason),
			"candidate_series", c.CandidateName, "candidate_position", c.CandidatePosition)
	case c.Name != "" && c.Changed(trimmed):
		logger.InfoCtx(context.Background(),
			"scanner: moved the book position out of the series name",
			"rule", c.Rule, "series_before", trimmed, "series_after", c.Name,
			"position", c.Position, "discarded_position", c.DiscardedPosition)
		trimmed = c.Name
		if c.Position != "" {
			if p, err := strconv.Atoi(c.Position); err == nil && p > 0 {
				position = p
			}
		}
	}

	if personname.NamesCredit(trimmed, authorName) {
		logger.InfoCtx(context.Background(),
			"scanner: refused a series named after the book's author",
			"series", trimmed, "author", authorName)
		return nil, 0, nil
	}

	series, err := getStore().GetSeriesByName(trimmed, authorID)
	if err != nil {
		return nil, 0, fmt.Errorf("series lookup failed: %w", err)
	}
	if series != nil {
		return &series.ID, position, nil
	}

	series, err = getStore().CreateSeries(trimmed, authorID)
	if err != nil {
		if !isUniqueConstraintError(err) {
			return nil, 0, fmt.Errorf("series create failed: %w", err)
		}
		// Concurrent create: re-fetch existing record.
		series, err = getStore().GetSeriesByName(trimmed, authorID)
		if err != nil {
			return nil, 0, fmt.Errorf("series lookup after conflict failed: %w", err)
		}
		if series == nil {
			return nil, 0, fmt.Errorf("series conflict detected but series not found: %s", trimmed)
		}
	}
	return &series.ID, position, nil
}

func isUniqueConstraintError(err error) bool {
	if err == nil {
		return false
	}
	lower := strings.ToLower(err.Error())
	return strings.Contains(lower, "unique constraint") ||
		strings.Contains(lower, "duplicate key")
}

// joinRacedRow carries a version link onto a row another writer created at
// the same path while the scan was working (the raced-row carry in
// saveBook): an ungrouped raced row joins groupID with primary as its flag; a
// row already grouped keeps its group, which is returned as heldGroup with
// joined false. The row joins from no group, so the write holds the no-group
// sentinel and groupID (one versionprimary.LockGroups call), as
// linkVersionGroup does, and releases them before returning: the caller's
// hand-off runs after.
func joinRacedRow(racedID, groupID string, primary *bool) (joined bool, heldGroup string, err error) {
	defer versionprimary.LockGroups("", groupID)()
	_, err = modifyBookRecorded(racedID, scanHistorySource, func(fresh *database.Book) error {
		// A row another writer already grouped keeps that
		// group; two groups for one row is worse than one.
		if fresh.VersionGroupID != nil && *fresh.VersionGroupID != "" {
			heldGroup = *fresh.VersionGroupID
			return database.ErrSkipBookWrite
		}
		fresh.VersionGroupID = &groupID
		fresh.IsPrimaryVersion = primary
		joined = true
		return nil
	})
	if err != nil {
		joined = false
	}
	return joined, heldGroup, err
}

// keepWholeBookFields undoes, on a rescan, what the overlay took from ONE file of
// a book of several. The walk names such a book by its first file, so the
// scanned path, size and duration are that file's. The row holds the whole
// book's: its folder (createBookFiles normalizes the path to it) and the totals
// RecomputeBookAggregates derives from its file rows. On 2026-12-24 a rescan
// turned a 56-file book's folder into "file 01" and its 490 MB into 9 MB.
//
// The same holds when the walk names the book by its folder, or by one file of a
// book that has more: the row's totals stay. So do they when the walk names the
// book by a path that is not its one file's. On 2026-12-27 a rehearsal gave
// "Star Runner" the size and length of another book its path pointed at.
//
// The path is kept only while the stored one is a folder above the scanned
// file: a row at one of its files, or at a place the book left, still follows
// the scan, and so does a book that shares its folder with others (a group the
// walk split between its owners included).
func keepWholeBookFields(cur, stored *database.Book, book *Book) {
	if len(book.SegmentFiles) < 2 {
		rows := presentRows(stored.ID)
		switch {
		case isFolder(book.FilePath), len(rows) > 1:
			cur.FileSize, cur.Duration = stored.FileSize, stored.Duration
		case len(rows) == 1 && rows[0].FilePath != book.FilePath:
			// The row's path names a file the book does not hold (another
			// book's, or a second copy): its size and length are not the book's.
			cur.FileSize, cur.Duration = stored.FileSize, stored.Duration
		case len(rows) == 1 && stored.Duration != nil && *stored.Duration > 0 && rows[0].Duration != nil && *stored.Duration == *rows[0].Duration:
			// The file row was measured; the tag reader only estimates. When
			// the file changed, createBookFiles measures it again right after
			// this write and stores the new total.
			cur.Duration = stored.Duration
		}
		return
	}
	cur.FileSize, cur.Duration = stored.FileSize, stored.Duration
	shared := book.sharesDirectory || book.handBack.bookID != ""
	if !shared && stored.FilePath != book.FilePath && pathutil.IsWithin(book.FilePath, stored.FilePath) {
		cur.FilePath = stored.FilePath
		return
	}
	// The book's folder is gone and its rows are on files elsewhere (a repair, a
	// move): it is at their folder now, not at the first of them.
	if folder := wholeBookFolder(book); !shared && folder != "" && stored.FilePath != "" && !audioExts[strings.ToLower(filepath.Ext(stored.FilePath))] {
		if gone, err := pathGone(stored.FilePath); err == nil && gone {
			cur.FilePath = folder
		}
	}
}

func isFolder(path string) bool {
	info, err := os.Stat(path)
	return err == nil && info.IsDir()
}

// presentRows are the files of a book that are not marked missing. A failed
// read gives none: the scan then stores what it read, as for a book without rows.
func presentRows(bookID string) []database.BookFile {
	rows, err := getStore().GetBookFiles(bookID)
	if err != nil {
		defaultLog.Warn("could not read the files of book %s: %v", bookID, err)
		return nil
	}
	return slices.DeleteFunc(slices.Clone(rows), func(r database.BookFile) bool { return r.Missing })
}

// wholeBookFolder is the folder that holds every file of a book of several: the
// work's folder when its discs have one each, "" when the files share none.
func wholeBookFolder(book *Book) string {
	if book.discWork != "" {
		return book.discWork
	}
	folder := filepath.Dir(book.FilePath)
	for _, f := range book.SegmentFiles {
		if filepath.Dir(f) != folder {
			return ""
		}
	}
	return folder
}

// applyScannerFields overlays the fields the scanner freshly derives from the
// file and its tags onto dst (a copy of the COMPLETE existing row), leaving
// every other field untouched. It is the write-side of the rescan data-loss
// fix: previously a rescan wrote a partial Book literal via a full-replace
// UpdateBook, wiping fetched metadata, ratings, Whisper transcriptions,
// media-info (Bitrate/Codec/…), MetadataReviewStatus/Source/Hash,
// ITunesSyncStatus, quarantine state, version links, and lifecycle timestamps.
// Starting from the full row and overlaying only scanner-owned fields makes
// data loss impossible by construction — a future Book field is preserved
// automatically rather than silently dropped.
//
// The rule for every overlaid field is "scanned value wins if present (non-nil
// / non-zero), else keep existing." This reproduces the prior behavior for the
// fields the old preserveExistingFields helper (deleted 2026-10-09) guarded and for the always-set
// LibraryState/Quantity, and adds the same guard to the fields the old code
// overwrote unconditionally (Title/AuthorID/SeriesID/Format/hashes/Duration) —
// which is precisely the wipe this fixes (an untagged file yields nil
// AuthorID/SeriesID), applied consistently.
// linkVersionGroup puts a book into a version group under the book's write
// stripe, setting ONLY the two version columns so no other writer's concurrent
// commit is reverted.
//
// It returns the group the row ends up in and whether the link can be relied on.
// A row another writer already linked keeps ITS group: the scanner has no claim
// on a group someone else established, and the returned group is what the caller
// should join so both copies land in one group instead of two. (false, "") means
// the row could not be linked at all -- the write failed, or the row is gone --
// and the caller must not mint a group for its own row either, or that row
// becomes an orphan advertising versions that do not exist.
//
// The write holds groupID's hand-off lock and the no-group sentinel (one
// versionprimary.LockGroups call): the row joins only from no group. So a
// reader checking that group's members and incumbent under its lock -- a
// hand-off, itunes.regroup's apply-time recheck -- never sees a member join
// mid-check, and neither does a regroup apply relying on its target staying
// ungrouped. Nothing here hands off a primary while holding them.
func linkVersionGroup(bookID, groupID string, primary bool) (string, bool) {
	unlock := versionprimary.LockGroups("", groupID)
	written, err := modifyBookRecorded(bookID, scanHistorySource, func(cur *database.Book) error {
		if cur.VersionGroupID != nil && *cur.VersionGroupID != "" {
			return database.ErrSkipBookWrite
		}
		cur.VersionGroupID = &groupID
		cur.IsPrimaryVersion = &primary
		return nil
	})
	unlock()
	if err != nil {
		defaultLog.Warn("Failed to set version group on book %s: %v", bookID, err)
		return "", false
	}
	if written == nil {
		defaultLog.Warn("Book %s disappeared before it could be version-linked", bookID)
		return "", false
	}
	if written.VersionGroupID == nil || *written.VersionGroupID == "" {
		defaultLog.Warn("Book %s carries no version group after the link write", bookID)
		return "", false
	}
	return *written.VersionGroupID, true
}

// joinPrimaryFlag is the flag a new row takes when it joins linkedGroup.
// When the scanner minted that group (linkedGroup == mintedGroup) it wrote the
// partner's flag itself, so newPrimary is the other half of that pair and the
// group holds exactly one explicit primary. When another writer had grouped
// the partner first, the group is theirs and may already have a primary: the
// new row joins as explicit false and handOffLinkedGroup decides. Until
// 2026-09-24 it joined with newPrimary, which could put a second primary
// beside the group's own.
func joinPrimaryFlag(linkedGroup, mintedGroup string, newPrimary bool) *bool {
	v := newPrimary && linkedGroup == mintedGroup
	return &v
}

// handOffLinkedGroup runs versionprimary.EnsureSinglePrimary on a group the
// scanner just linked a row into, so it ends with one live eligible primary:
// a healthy incumbent is kept and any second primary demoted; otherwise the
// shared rule elects one, or holds the group (nothing written) when no member
// is organized with its files present under rootDir. rootDir is the scan's
// snapshot, not config.AppConfig. It must be called with no book stripe held.
// Best-effort: the link has committed; a failed hand-off is logged and left
// for version-group-primary-repair.
func handOffLinkedGroup(ctx context.Context, gid, rootDir string) {
	if gid == "" {
		return
	}
	res, err := versionprimary.EnsureSinglePrimary(ctx, getStore(), gid, versionprimary.Env{RootDir: rootDir, MayWrite: mayWriteHeld(ctx)})
	if errors.Is(err, versionprimary.ErrWriteRefused) {
		// A member the hand-off would write is not held by this worker (a
		// group over the lock cap, or one that grew after the lock set was
		// read): nothing was written, and the group is left for
		// version-group-primary-repair, which holds what it writes.
		scanHandOffUnheld.Add(1)
		defaultLog.Warn("version group %s: primary hand-off after a scan link not written: %v; version-group-primary-repair settles it",
			logger.SanitizeLogValue(gid), err)
		return
	}
	if err != nil {
		defaultLog.Warn("version group %s: primary hand-off after a scan link failed: %v",
			logger.SanitizeLogValue(gid), err)
		return
	}
	if len(res.Writes) > 0 {
		defaultLog.Info("version group %s: primary hand-off after a scan link (%s, primary %s, %d flag write(s))",
			logger.SanitizeLogValue(gid), res.Outcome, logger.SanitizeLogValue(res.PrimaryID), len(res.Writes))
	}
}

// scanHandOffUnheld counts scan hand-offs refused because a member they would
// write was not held (mayWriteHeld). Process-wide; tests read deltas.
var scanHandOffUnheld atomic.Int64

// mayWriteHeld is a versionprimary MayWrite that refuses any member the scan
// hold on ctx does not cover: the scan declares a book's rows per item, so it
// writes a member's flag (and its ident: rows) only while holding it. With no
// hold on ctx (callers outside the scan worker) it allows every member.
func mayWriteHeld(ctx context.Context) func(*database.Book) error {
	h := scanlock.HoldFrom(ctx)
	if h == nil {
		return nil
	}
	return func(m *database.Book) error {
		if h.Has(m.ID) {
			return nil
		}
		return fmt.Errorf("%w: member %s is not held by this scan", versionprimary.ErrWriteRefused, m.ID)
	}
}

func applyScannerFields(dst *database.Book, scanned *database.Book, locked map[string]bool) {
	// Identity / file-derived fields (freshly read from the file this scan).
	if scanned.FilePath != "" {
		dst.FilePath = scanned.FilePath
	}
	if scanned.Format != "" {
		dst.Format = scanned.Format
	}
	if scanned.FileHash != nil {
		dst.FileHash = scanned.FileHash
	}
	if scanned.FileSize != nil {
		dst.FileSize = scanned.FileSize
	}
	// OriginalFileHash records the pre-organize hash; once stored it must be
	// preserved, so only adopt the scanned value when none is stored yet.
	if dst.OriginalFileHash == nil && scanned.OriginalFileHash != nil {
		dst.OriginalFileHash = scanned.OriginalFileHash
	}
	// OrganizedFileHash: scanned value wins when the file is under RootDir.
	if scanned.OrganizedFileHash != nil {
		dst.OrganizedFileHash = scanned.OrganizedFileHash
	}
	if scanned.Duration != nil {
		dst.Duration = scanned.Duration
	}
	// LibraryState is NOT read off the file, unlike its neighbours here. It is a
	// creation default ("imported") chosen a few hundred lines up, or the mark
	// for a tiny NEW file ("suspicious", the MinBookSizeBytes guard). Overlaying
	// the DEFAULT onto an existing row therefore reverts organize's stamp on every already-organized
	// book, and since the scan root and the organized tree are the same
	// directory that is every organized book, every scan. Measured on prod
	// 2026-09-07: 6 of one author's 9 books read "imported" while still carrying
	// last_organized_at, and they vanished from the ABS layer, which serves only
	// library_state == "organized".
	//
	// So neither overwrites a state already on the row. A row with no state yet
	// gets the default, unless it is in the trash (scannerMayChangeLibraryState);
	// the mark is for the row a scan creates (scanDerivedLibraryState).
	applyScannerLibraryState(dst, scanned)
	if scanned.Quantity != nil {
		dst.Quantity = scanned.Quantity
	}

	// Tag-derived identity fields.
	//
	// A title that differs from the row's only by a track number in front is
	// no news about the book: taking it would put back a number a repair
	// removed, or strip the one that tells a chapter row from its siblings.
	holdTitle := locked[database.FieldKeyTitle] || metadata.SameTitleButForPrefix(dst.Title, scanned.Title)
	if scanned.Title != "" && !holdTitle {
		dst.Title = scanned.Title
	}
	if scanned.AuthorID != nil && !locked[database.FieldKeyAuthorName] {
		dst.AuthorID = scanned.AuthorID
	}
	if scanned.SeriesID != nil && !locked[database.FieldKeySeriesName] {
		dst.SeriesID = scanned.SeriesID
	}
	if scanned.SeriesSequence != nil && *scanned.SeriesSequence != 0 && !locked[database.FieldKeySeriesPosition] {
		if (dst.SeriesSequence == nil || *dst.SeriesSequence != *scanned.SeriesSequence) && !samePosition(dst.SeriesPositionRaw, *scanned.SeriesSequence) {
			dst.SeriesPositionRaw = scanned.SeriesPositionRaw // the old fraction is of the old number
		}
		dst.SeriesSequence = scanned.SeriesSequence
	}
	// The work is derived from the title and author (lookupWorkID /
	// CreateWork on the scanned values), so a held title or author holds it
	// too: a work found or minted for a title the row does not take would
	// file the row under some other book's work.
	if scanned.WorkID != nil && !holdTitle && !locked[database.FieldKeyAuthorName] {
		dst.WorkID = scanned.WorkID
	}

	// Tag-derived enrichment fields.
	if scanned.Narrator != nil && !locked[database.FieldKeyNarrator] {
		dst.Narrator = scanned.Narrator
	}
	if scanned.Language != nil && !locked[database.FieldKeyLanguage] {
		dst.Language = scanned.Language
	}
	if scanned.Publisher != nil && !locked[database.FieldKeyPublisher] {
		dst.Publisher = scanned.Publisher
	}
	// Gap-fill only: a stored description came from a provider or a person, and
	// both are better than the text a file was made with.
	if scanned.Description != nil && !locked[database.FieldKeyDescription] &&
		(dst.Description == nil || strings.TrimSpace(*dst.Description) == "") {
		dst.Description = scanned.Description
	}
	if scanned.ASIN != nil && !locked[database.FieldKeyASIN] {
		dst.ASIN = scanned.ASIN
	}
	// Identifiers read from the file and folder names: evidence kept apart from
	// ASIN/ISBN10/ISBN13 (scannedNameIdentifiers), so this never overwrites an
	// identifier the book has or a person set. A scan that found none keeps
	// what an earlier scan found.
	if scanned.NameIdentifiers != nil {
		dst.NameIdentifiers = scanned.NameIdentifiers
	}
	if scanned.OpenLibraryID != nil {
		dst.OpenLibraryID = scanned.OpenLibraryID
	}
	if scanned.HardcoverID != nil {
		dst.HardcoverID = scanned.HardcoverID
	}
	if scanned.GoogleBooksID != nil {
		dst.GoogleBooksID = scanned.GoogleBooksID
	}

	// SourceImportPath is set on CreateBook only and must never be mutated on
	// UpdateBook, so it is deliberately NOT overlaid here (dst keeps existing's).
}

// identifySeriesUsingExternalAPIs tries to match books to series using external APIs
func identifySeriesUsingExternalAPIs(books []Book) error {
	// Implement API calls to GoodReads or similar services
	// This is a placeholder - actual implementation would depend on available APIs
	return nil
}

// countAudioFilesInDir counts the number of audio files (by extension) in a directory.
// Non-recursive.
func countAudioFilesInDir(dirPath string, supportedExts []string) int {
	return len(listAudioFilesInDir(dirPath, supportedExts))
}

// listAudioFilesInDir returns the audio files directly inside dirPath, by full
// path, in directory order. nil when the folder cannot be read.
func listAudioFilesInDir(dirPath string, supportedExts []string) []string {
	entries, err := os.ReadDir(dirPath)
	if err != nil {
		return nil
	}
	extSet := make(map[string]bool, len(supportedExts))
	for _, e := range supportedExts {
		extSet[strings.ToLower(e)] = true
	}
	var files []string
	for _, e := range entries {
		if !e.IsDir() && extSet[strings.ToLower(filepath.Ext(e.Name()))] && !audioext.IsScratch(e.Name()) {
			files = append(files, filepath.Join(dirPath, e.Name()))
		}
	}
	return files
}

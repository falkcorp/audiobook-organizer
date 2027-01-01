// file: internal/scanner/service.go
// guid: a1b2c3d4-e5f6-7a8b-9c0d-1e2f3a4b5c6d
package scanner

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
)

// scanServiceStore is the narrow slice of scannerStore this service uses.
// scanServiceStore is what this package actually calls, measured by emptying the
// interface and reading the compiler's enumeration. It was a pure
// pass-through of database.* embeds — 93 methods, none of them declared here
// and almost none of them used. The import paths are books' import roots
// (roots.Installed(), ruling R19), not the store's.
type scanServiceStore interface {
	// The Context variants, not the plain ones: both walk a whole table in the
	// scan's startup, and a stand-down cancel must be seen during the walk.
	GetScanCacheMapContext(ctx context.Context) (map[string]database.ScanCacheEntry, error)
	GetScanCacheEntries(ctx context.Context, paths []string) (map[string]database.ScanCacheEntry, error)
	GetDirtyBookFoldersContext(ctx context.Context) ([]string, error)
	CountBooksByPathPrefix(prefix string) (int, error)
}

// startupCanceled reports whether the scan was canceled during its startup
// (the phases before the per-folder loop) and, if so, logs which phase saw it
// and returns the error the scan exits with. Both stop signals are checked,
// the same pair the per-folder loop checks: ctx (a stand-down or server
// cancel) and the operation's own stop flag.
//
// Every startup phase checks this. Until 2026-09-13 none of them did: a
// stand-down canceled the scan during the works load (156,952 works, ~57s on
// production) and the apply op waiting for the scan to park waited the whole
// load before the scan reached the folder loop's first check.
func startupCanceled(ctx context.Context, log logger.Logger, phase string) error {
	if err := ctx.Err(); err != nil {
		log.Info("Scan canceled (context) during startup (%s): %v", phase, err)
		return fmt.Errorf("scan canceled: %w", err)
	}
	if log.IsCanceled() {
		log.Info("Scan canceled during startup (%s)", phase)
		return fmt.Errorf("scan canceled")
	}
	return nil
}

// ScanService orchestrates multi-folder audiobook scanning.
type ScanService struct {
	lastSkippedDirty atomic.Int64
	missingRoots     sync.Map // cleaned path -> struct{}, cleared when accessible again
	missingFiles     missingPaths
	db               scanServiceStore
	embedStore       *database.EmbeddingStore
	// PostScanFn is an optional hook called after each non-batch scan
	// completes, with the scan's context (its run's, so the hook's book locks
	// are the run's), and the folder it was limited to ("" for a library scan):
	// the hook must stay in that folder too.
	PostScanFn     func(ctx context.Context, folder string)
	activityWriter *activity.Writer
	// AutoOrganizeFn is an optional hook called after books are processed in a
	// folder. The server layer wires in the auto-organize logic here to avoid
	// an import cycle (organizer → scanner → organizer).
	AutoOrganizeFn func(ctx context.Context, books []Book, log logger.Logger)

	// cfg is where the folder list and the dirty-folder scope read the
	// configured library and iTunes roots. Nil means a live config.Snapshot
	// (see config()); a test pins it with config.Fixed.
	cfg config.Source
}

// NewScanService creates a new ScanService backed by the given store and embedding store.
func NewScanService(db scanServiceStore) *ScanService {
	return &ScanService{db: db}
}

// SetEmbeddingStore sets the EmbeddingStore for dedup candidate creation.
func (ss *ScanService) SetEmbeddingStore(es *database.EmbeddingStore) {
	ss.embedStore = es
}

// SetActivityWriter sets the activity writer used to batch per-book scan events.
func (ss *ScanService) SetActivityWriter(w *activity.Writer) {
	ss.activityWriter = w
}

// ScanRequest holds parameters for a scan operation.
type ScanRequest struct {
	// OnBookCounts receives the number processed, the successful saves and how
	// many of those saves created a book, even on an early return. The
	// ordinary progress logger need not count writes.
	OnBookCounts func(processed, saved, created int)
	// OnOutcome, when non-nil, receives what the run came to, however it ends. It
	// is for a folder a person named, not for a library scan or a batch.
	OnOutcome   func(ScanOutcome)
	FolderPath  *string
	Priority    *int
	ForceUpdate *bool

	// IncludeRootDir folds the organized library root into this scan WITHOUT
	// disabling the incremental skip cache.
	//
	// ForceUpdate did both at once, and the coupling was the problem: it is the
	// only way to reach RootDir, but it also sets scanCache = nil below, so the
	// only supported way to scan the whole library was also a full re-hash of
	// every file in it. Measured on the reference deployment that is 1.85 TB of
	// reads against storage that saturates at ~290 MiB/s (flat across 48/96/192
	// workers) -- about 5.5 hours once RootDir's files are included, versus
	// minutes when unchanged files are skipped.
	//
	// Separating them makes "scan everything, skip what has not changed" a
	// reachable combination for the first time.
	IncludeRootDir *bool

	// ResumeFolderPath and ResumeItemOffset restore position from a previous
	// run's checkpoint (see ScanCheckpoint in scan_resume.go). Folders sorting
	// before ResumeFolderPath are skipped entirely; within ResumeFolderPath the
	// first ResumeItemOffset books are skipped.
	//
	// Per-FOLDER granularity alone is not enough and that is the whole reason
	// the offset exists: a single production folder holds ~14,000 items, so both
	// the tag pass and the metadata pass run for hours INSIDE one folder. A
	// checkpoint that can only say "folder 3 of 5" throws away most of a day's
	// work on a restart.
	ResumeFolderPath string
	ResumeItemOffset int

	// Checkpoint, when non-nil, persists resume position. It is called after
	// each completed chunk of books and once per completed folder. Implementations
	// must be safe to call from the scan goroutine and should not block.
	Checkpoint func(ScanCheckpoint)

	// OnAIPhaseWarning, when non-nil, is called with each line of a failed
	// inline AI-parse phase's AIPhaseSummary (the phase.String() verdict, then
	// each FailureDetails() line) -- see AIPhaseSummary.ReportTo. It is the
	// only channel a caller has to learn that a chunk's AI parsing aborted
	// (revoked key, exhausted quota, batch-failure threshold): the phase
	// itself is deliberately non-fatal, so this scan still returns nil and
	// reports success, and without this the only surviving evidence was the
	// process log. Wired to reporter.Log by library.scan and
	// library.folder-auto-scan; left nil (a no-op) everywhere else, including
	// library.import.
	OnAIPhaseWarning func(string)

	// OnFileFailures, when non-nil, is called once at the end of the run --
	// however it ends -- if any file failed, with the total and the bounded
	// sample (at most MaxFileFailureSamples). The per-file lines and the
	// summary are already in the operation log; this lets the op persist
	// them as its result too.
	//
	// File failures deliberately do NOT fail the scan: one unreadable file
	// in a 40,000-file library must not mark the whole run failed, and a
	// failed library.scan is subject to the registry's retry/resume paths,
	// which would re-enter a scan over the same bad file.
	OnFileFailures func(total int, sample []FileFailure)

	// OnLeftAlone, when non-nil, is called once at the end of the run, however
	// it ends, if files were left alone on purpose.
	OnLeftAlone func(LeftAlone)

	// OnOrganizeTally, when non-nil, is called once at the end of the run
	// with the post-scan auto-organize outcome counts (see OrganizeTally), if
	// there were any.
	OnOrganizeTally func(counts map[string]int)

	// OnDeferrals, when non-nil, is called once at the end of the run -- however
	// it ends -- with what the run left for a later scan (files of torrents still
	// downloading, files held back while Deluge could not be asked, new files
	// that could not be read), if there was anything. Nothing it reports is a
	// failure; it exists so the operator can see the count on the operation.
	OnDeferrals func(DeferralTally)
}

// scanChunkSize bounds how many books are processed between checkpoints. It
// trades checkpoint write volume against how much work a restart repeats: at
// 500 a killed scan loses at most 500 books of metadata extraction, while a
// 14,000-item folder writes 28 checkpoints rather than 14,000.
const scanChunkSize = 500

// ScanStats accumulates per-scan book counts by source.
type ScanStats struct {
	TotalBooks   int
	LibraryBooks int
	ImportBooks  int
}

// PerformScan executes the multi-folder scan operation.
// Accepts a logger.Logger for unified logging, progress, and change tracking.
//
// Checkpoint/resume: ScanRequest.Checkpoint, ResumeFolderPath and
// ResumeItemOffset carry position across a restart (a path cursor over the
// sorted folder list, scan_resume.go). Folders already finished are
// skipped whole; the folder that was in flight resumes at the last completed
// chunk boundary.
//
// History, because this comment previously said the opposite. R-7 removed dead
// save/clear calls for a resume path that never existed (LoadParams[ScanParams]
// had zero callers) and recorded that the def used ResumePolicy=ResumeDrop, so a
// full re-walk was simply accepted. The policy became ResumeRestart in #2500,
// which stopped an interrupted scan being discarded but still re-ran it from
// zero — library_core_ops.go said so in capitals. On 2026-08-17 a production
// scan ran 3h50m+ against a 63,044-book library; losing that to a restart is the
// cost this plumbing removes.
//
// A full re-walk remains correct and idempotent — the scan cache skips unchanged
// files — so resuming is an optimisation, not a correctness requirement. Nothing
// breaks if a checkpoint is missing or stale; the worst case is the old
// behaviour of redoing work.
func (ss *ScanService) PerformScan(ctx context.Context, req *ScanRequest, log logger.Logger) error {
	return ss.performScanInternal(ctx, "", req, log)
}

// performScanInternal is the shared implementation behind PerformScan.
// opID may be empty when called without a tracked operation (activity batching is skipped).
func (ss *ScanService) performScanInternal(ctx context.Context, opID string, req *ScanRequest, log logger.Logger) error {
	return ss.withScanSetup(ctx, opID, req, log, nil)
}

// withScanSetup holds the same caches and tallies for the lifetime of either
// an ordinary scan or one batch of exclusively claimed folders.
func (ss *ScanService) withScanSetup(ctx context.Context, opID string, req *ScanRequest, log logger.Logger, batch *PendingBatch) error {
	// Set the active embedding store for dedup detection during this scan
	setActiveEmbeddingStore(ss.embedStore)

	if log == nil {
		log = logger.New("scan")
	}

	// While memdb is not serving, every file's retired-content check reads the
	// retired rows. Hold ONE cache of them for the whole library scan, not one
	// per chunk: ProcessBooksParallel opens a scope of its own for each chunk
	// (the entry for ProcessBooks and the folder auto-scan, which do not come
	// through here), and the store counts overlapping scopes, so that inner one
	// reuses this cache instead of dropping and rebuilding it per chunk. A
	// generation counter keeps it correct against retires made while the scan
	// runs (database.BeginRetiredHashScope).
	defer database.BeginRetiredHashScope(getStore())()

	// Collect per-file failures across every folder and chunk of this run and
	// report them however the run ends: a cancelled scan's failures are as
	// real as a completed one's. See scan_failures.go.
	failures := fileFailuresFrom(ctx)
	if failures == nil {
		failures = &FileFailures{}
		ctx = withFileFailures(ctx, failures)
		defer func() {
			failures.ReportSummary(log)
			if req.OnFileFailures != nil && failures.Total() > 0 {
				req.OnFileFailures(failures.Total(), failures.Samples())
			}
		}()
	}
	// Same run-wide shape for books skipped because their files belong to
	// another book: one warn summary for the whole run, not one per chunk.
	if ownershipSkipsFrom(ctx) == nil {
		skips := &OwnershipSkips{}
		ctx = withListedTitles(withOwnershipSkips(ctx, skips))
		defer func() {
			skips.ReportSummary(log)
			if t := skips.LeftAlone(); req.OnLeftAlone != nil && t.Any() {
				req.OnLeftAlone(t)
			}
		}()
	}
	if organizeTallyFrom(ctx) == nil {
		tally := &OrganizeTally{}
		ctx = withOrganizeTally(ctx, tally)
		defer func() {
			if req.OnOrganizeTally != nil {
				if counts := tally.Snapshot(); len(counts) > 0 {
					req.OnOrganizeTally(counts)
				}
			}
		}()
	}
	forceUpdate := req.ForceUpdate != nil && *req.ForceUpdate
	ctx = withScanMode(ctx, scanModeName(req, forceUpdate, batch != nil))
	if forceUpdate {
		log.Debug("ScanService: Force update enabled - will update all book file paths in database")
	}

	var foldersToScan []string
	if batch != nil {
		for _, row := range batch.Rows {
			foldersToScan = append(foldersToScan, row.Folder)
		}
	} else {
		var err error
		// Determine which folders to scan
		includeRootDir := req.IncludeRootDir != nil && *req.IncludeRootDir
		foldersToScan, err = ss.determineFoldersToScan(req.FolderPath, forceUpdate, includeRootDir, log)
		if err != nil {
			return err
		}
	}

	if len(foldersToScan) == 0 {
		log.Warn("No folders to scan")
		return nil
	}

	if err := startupCanceled(ctx, log, "folders"); err != nil {
		return err
	}

	origin := rootOrigin(foldersToScan, req.FolderPath, batch != nil)
	ctx = context.WithValue(ctx, scanRootOriginKey{}, origin)

	// Pre-load scan cache for incremental skip checks.
	var scanCache map[string]database.ScanCacheEntry
	if !forceUpdate {
		loadStart := time.Now()
		var cache map[string]database.ScanCacheEntry
		var err error
		if batch != nil {
			cache, err = ss.pendingScanCache(ctx, foldersToScan, log)
		} else {
			cache, err = ss.db.GetScanCacheMapContext(ctx)
		}
		if cerr := startupCanceled(ctx, log, "scan cache load"); cerr != nil {
			return cerr
		}
		if err != nil {
			log.Warn("Failed to load scan cache, running full scan: %v", err)
		} else {
			scanCache = cache
			log.Info("Loaded scan cache with %d entries in %s", len(cache), time.Since(loadStart).Round(time.Millisecond))
		}
	}

	// Add any folders that have books flagged needs_rescan. A scan of one named
	// folder (a manual import) stays in that folder: its walk already reaches
	// every flagged book below it, and the flagged books elsewhere wait for a
	// library scan. On 2026-12-24 an import of one folder took in 12,149 others.
	if batch == nil && !forceUpdate && scanCache != nil && !origin.explicit {
		loadStart := time.Now()
		dirtyFolders, err := ss.db.GetDirtyBookFoldersContext(ctx)
		if cerr := startupCanceled(ctx, log, "dirty folders"); cerr != nil {
			return cerr
		}
		log.Info("Dirty-folder check took %s", time.Since(loadStart).Round(time.Millisecond))
		if err == nil {
			defer ss.reportSkippedDirty(origin, log)
		}
		if err == nil && len(dirtyFolders) > 0 {
			// Only dirty folders under an enabled import path, the library
			// root or the iTunes root join the scan (dirty_scope.go).
			foldersToScan = ss.mergeDirtyFolders(foldersToScan, dirtyFolders, origin, log)
		}
	}

	// Progress denominator: the count of BOOKS discovered so far, accumulated as
	// each folder is walked (scanFolder adds len(books) before processing that
	// folder). This is a real, book-unit denominator that matches the per-book
	// numerator, and it grows only by genuine discovered counts.
	//
	// It replaces two older schemes, both removed 2026-09-09:
	//   - a full-tree "count files" PRE-PASS (countFilesAcrossFolders) that
	//     walked everything twice and produced a FILE count against a BOOK
	//     numerator (so the bar topped out at books/files, ~11% on this library);
	//   - for incremental scans, len(scanCache) — a STALE, file-unit estimate
	//     that was then patched upward with max(), which is exactly the
	//     "total counts up instead of a fixed denominator" symptom this fixes.
	// Before the first folder's books are known the total is 0, which the UI
	// renders as an indeterminate bar (see scanner.go discovery/tag phases).
	//
	// Undercount safety (audit 2026-07-17 H6): the removed pre-pass warned when
	// a permission/IO error made the count drop books. That warning has a
	// successor, not a gap: ScanDirectoryParallel tallies non-fatal walk errors
	// and emits "scan walk summary: walk_errors=N (...library may be
	// undercounted)" (scanner.go), so a bar that stops short of 100% is still
	// explained in the log.
	var discoveredBooks atomic.Int64
	var processedFiles atomic.Int32
	if req.OnBookCounts != nil {
		var saves scanSaves
		ctx = context.WithValue(ctx, scanSavesKey{}, &saves)
		defer func() {
			req.OnBookCounts(int(processedFiles.Load()), int(saves.saved.Load()), int(saves.created.Load()))
		}()
	}
	progress := newScanProgress(log, &processedFiles, &discoveredBooks)
	ctx = context.WithValue(ctx, scanProgressKey{}, progress)
	if scanCache != nil {
		log.Info("Incremental scan: ~%d known files, checking for changes", len(scanCache))
	}

	if batch != nil {
		// Never publish a subset or clear a concurrent library scan's cache.
		ctx = withRunScanCache(ctx, scanCache)
	} else {
		releaseScanCache := AcquireScanCache(scanCache)
		defer releaseScanCache()
	}

	// Build the per-scan works lookup cache so saveBookToDatabase does not
	// run GetAllWorks() once per book (MAYDEPLOY-H6: 50K books × 50K works
	// = 2.5B lookups → single load + map access). Reference-counted for the
	// same R-4 concurrent-run reason as the scan cache above. The load is
	// cancelable, and a restarted scan reuses the previous run's map when no
	// work row changed in between (see AcquireWorksLookupCache).
	if err := AcquireWorksLookupCache(ctx); err != nil {
		if cerr := startupCanceled(ctx, log, "works lookup load"); cerr != nil {
			return cerr
		}
		return fmt.Errorf("scan startup: works lookup cache: %w", err)
	}
	defer ReleaseWorksLookupCache()
	if err := startupCanceled(ctx, log, "startup complete"); err != nil {
		return err
	}

	// What this run leaves for a later scan: files and folders of torrents still
	// below 100%, and new files whose tags and audio cannot be read. The torrent
	// list is fetched ONCE here for the whole run (not per folder), fail open if
	// the download client does not answer, and the folders of unfinished torrents
	// are skipped by the loop below without being removed from the list (the
	// resume checkpoint indexes it). ctx carries the tally to
	// ScanDirectoryParallel and ProcessBooksParallel, which share this summary.
	ctx, deferrals, ownDeferrals := withScanDeferrals(ctx)
	if ownDeferrals {
		defer deferrals.reportSummary(log)
		defer func() {
			if t := deferrals.tally(); req.OnDeferrals != nil && !t.Empty() {
				req.OnDeferrals(t)
			}
		}()
	}
	if req.OnOutcome != nil && batch == nil {
		var run *outcomeRun
		ctx, run = withOutcomeRun(ctx)
		defer func() {
			req.OnOutcome(run.outcome(context.WithoutCancel(ctx), int(discoveredBooks.Load()), &deferrals.held, ss.db, log))
		}()
	}
	deferrals.ensureFetched(ctx, log, func() []string {
		return unfinishedGuardRoots(log)
	})

	if batch != nil {
		defer activity.FlushOperation(ss.activityWriter, opID)
		// The caller publishes a line of its own as each folder ends, which
		// would hide the book another folder is still on.
		ctx, left := withLeftAloneRun(ctx)
		rules, err := leftAloneRulesNow(ctx, ss.config())
		if err != nil {
			log.Warn("Files left alone are not noted in this batch, the import paths cannot be read: %v", err)
		}
		restating := *batch
		restating.Finish = func(row database.ScanPending, done bool, cause error) error {
			if cause == nil {
				if err := deferrals.held.store(ctx, ss.db, row.Folder, done); err != nil && ctx.Err() == nil {
					log.Warn("What the scan held back in %s is not listed for review: %v", row.Folder, err)
				}
			}
			if done && cause == nil {
				if err := left.remember(ctx, ss.db, row, rules); err != nil && ctx.Err() == nil {
					log.Warn("Files left alone in %s are not noted, the next scan reads the folder again: %v", row.Folder, err)
				}
			}
			err := batch.Finish(row, done, cause)
			progress.restateBusy()
			return err
		}
		return restating.process(ctx, func(ctx context.Context, i int) (bool, error) {
			folder := foldersToScan[i]
			if deferrals.skipFolder(folder) {
				return false, nil
			}
			err := ss.scanFolder(ctx, i, folder, foldersToScan, &discoveredBooks, &processedFiles, &ScanStats{}, opID, 0, nil, req.OnAIPhaseWarning, log)
			return err == nil, err
		})
	}

	// Scan each folder, in sorted order: the resume cursor is a folder path
	// and means "every folder before this one is done" (scan_resume.go).
	stats := &ScanStats{}
	foldersToScan = orderFoldersForResume(foldersToScan)
	req = resolveResume(req, log)
	checkpoint := folderCheckpointer(req.Checkpoint, foldersToScan)
	folderDone := folderDoneCheckpointer(req.Checkpoint, foldersToScan)
	resumeSkipped := 0

	for folderIdx, folderPath := range foldersToScan {
		// Both cancellation channels have to be checked here. log.IsCanceled()
		// is the operation's own stop flag; ctx is the request/server one. Only
		// the former was checked, so a cancelled CONTEXT did not stop the walk —
		// the loop carried on into every remaining folder and each one failed
		// its metadata pass with "context canceled".
		//
		// Production, 2026-08-11: 2,406 folders were processed that way inside a
		// single scan, each logging the failure and continuing. The scan then
		// reported success.
		if err := ctx.Err(); err != nil {
			log.Info("Scan canceled (context): %v", err)
			return fmt.Errorf("scan canceled: %w", err)
		}
		if log.IsCanceled() {
			log.Info("Scan canceled")
			return fmt.Errorf("scan canceled")
		}

		// Resume: skip folders a previous run already finished. This is the
		// cheap half of resuming -- it avoids re-walking and re-tagging an
		// entire completed folder. A folder that appeared since the checkpoint
		// and sorts before the cursor is skipped too; the next scan walks it
		// (a dirty folder keeps needs_rescan until a scan processes it).
		if resumeSkips(req, folderPath) {
			if resumeSkipped == 0 {
				log.Info("Resuming: skipping folders that sort before %s (finished by the previous run)", req.ResumeFolderPath)
			}
			resumeSkipped++
			continue
		}
		if resumeSkipped > 0 {
			log.Info("Resuming: skipped %d finished folders; continuing at folder %d/%d: %s",
				resumeSkipped, folderIdx+1, len(foldersToScan), folderPath)
			resumeSkipped = -1 // log the summary once
		}
		// A folder that is an unfinished torrent's content is not walked until the
		// torrent finishes. It counts as completed for resume purposes, since the
		// next run will look at it again anyway.
		if deferrals.skipFolder(folderPath) {
			deferrals.held.addFolder(database.HeldNote{Kind: database.HeldDownloading}, folderPath)
			if folderDone != nil {
				folderDone(folderIdx)
			}
			continue
		}
		// Within the folder the previous run died in, skip the books it already
		// processed. Only that one folder carries an offset; every later folder
		// starts at zero.
		itemOffset := resumeOffset(req, folderPath)

		err := ss.scanFolder(ctx, folderIdx, folderPath, foldersToScan, &discoveredBooks, &processedFiles, stats, opID, itemOffset, checkpoint, req.OnAIPhaseWarning, log)
		if err != nil {
			log.Error("Error scanning folder %s: %v", folderPath, err)
			continue
		}
		// The folder finished. Record that, so a restart begins at the next
		// folder with a zero offset rather than re-entering this one.
		if folderDone != nil {
			folderDone(folderIdx)
		}
	}

	// Flush any pending per-file batches before writing the completion entry,
	// so batch rows land in the activity log before the scan-finished marker.
	activity.FlushOperation(ss.activityWriter, opID)

	ss.reportCompletion(int(discoveredBooks.Load()), int(processedFiles.Load()), stats, failures.Total(), log)
	if ss.PostScanFn != nil {
		scope := ""
		if origin.explicit {
			scope = *req.FolderPath
		}
		ss.PostScanFn(ctx, scope)
	}
	return nil
}

func (ss *ScanService) determineFoldersToScan(folderPath *string, forceUpdate, includeRootDir bool, log logger.Logger) ([]string, error) {
	var foldersToScan []string

	if folderPath != nil && *folderPath != "" {
		// Scan specific folder
		foldersToScan = []string{*folderPath}
		log.Info("Starting scan of folder: %s", *folderPath)
	} else {
		// DECISION (2026-08-11): a DEFAULT scan deliberately does NOT walk
		// RootDir; only force_update does. Now that library.scan runs on a
		// timer (scheduled.library_scan, default every 6h) this is a standing
		// choice rather than an accident, so the reasoning is recorded here:
		//
		//  1. RootDir is organize's DESTINATION, not a source. scanFolder
		//     invokes AutoOrganizeFn on the books it processes, so folding the
		//     destination into every timed scan would feed already-organized
		//     books back into the organize path on a loop.
		//  2. RootDir is operator-set and unconstrained, so its blast radius is
		//     unknown at this layer. On the reference deployment the books
		//     tree holds a hands-off iTunes subtree alongside PDFs, archives
		//     and unrelated media; a RootDir pointed at or above that level
		//     would be re-walked every 6 hours. (NOT asserting that is where
		//     RootDir currently points — it is a DB setting this code cannot
		//     see, which is exactly why the timed path stays conservative.)
		//  2b. Point 1 is conditional, not absolute: AutoOrganizeFn returns
		//     immediately unless config.AppConfig.AutoOrganize is set
		//     (server.go:925). Where auto-organize is OFF, scanning RootDir
		//     cannot feed the organize loop at all, and the only remaining cost
		//     is the walk itself -- which the incremental cache already absorbs.
		//     That is why include_root_dir is safe to offer as an explicit
		//     opt-in while the DEFAULT stays exactly as conservative as before.
		//  3. The consequence is bounded and known: a folder dropped straight
		//     into the organized library root is NOT auto-discovered. The
		//     remedy is to add it as an import path (which the watcher
		//     supervisor now picks up without a restart) or to run a scan with
		//     force_update=true.
		//
		// The log line below states the exclusion out loud so this is a
		// visible behaviour, not a silent one.
		rootDir := libroot.Dir()
		if (forceUpdate || includeRootDir) && rootDir != "" {
			foldersToScan = append(foldersToScan, rootDir)
			if forceUpdate {
				log.Info("Full rescan: including library path %s", rootDir)
			} else {
				log.Info("Including library path %s (incremental: unchanged files are still skipped)",
					rootDir)
			}
		}

		// Add all import paths
		folders, err := roots.Installed().List(context.Background())
		if err != nil {
			return nil, fmt.Errorf("failed to get import paths: %w", err)
		}
		for _, folder := range folders {
			if folder.Enabled {
				foldersToScan = append(foldersToScan, folder.Path)
			}
		}
		log.Info("Scanning %d total folders (%d import paths)", len(foldersToScan), len(folders))
		if !forceUpdate && !includeRootDir && rootDir != "" {
			log.Info("Library root %s excluded from this incremental scan (organize destination); "+
				"use include_root_dir=true to add it (still incremental), or force_update=true "+
				"to add it AND re-hash everything", rootDir)
		}
	}

	return foldersToScan, nil
}

// Record the source before dirty folders are merged and resume ordering
// sorts the list. Only the first warning for an outage carries this evidence.
type scanRootOrigin struct {
	skipped  *atomic.Int64
	explicit bool
	pending  bool
	roots    map[string]struct{}
	// directOnly holds the dirty folders that are a configured root or hold
	// one. A flagged book lies loose in such a folder, and only the files
	// directly in it are walked: the rest of the root is not that book's.
	directOnly map[string]struct{}
}

// walksDirectOnly reports whether only the files directly in path are walked.
func (o scanRootOrigin) walksDirectOnly(path string) bool {
	_, ok := o.directOnly[filepath.Clean(path)]
	return ok
}

type scanRootOriginKey struct{}

// scanModeName says what kind of run a scan request is, for progress lines. A
// request without a folder path is a sweep of the import folders; one with a
// path is a scan of that folder, which a manual import also uses, so it is not
// called a sweep. A batch of queued folders carries no path either way (a
// forced one-folder rescan queues the same FullSweep rows a sweep does), so its
// forced label claims neither.
func scanModeName(req *ScanRequest, forceUpdate, batch bool) string {
	switch oneFolder := req.FolderPath != nil && *req.FolderPath != ""; {
	case batch && forceUpdate:
		return "full rescan"
	case batch:
		return "incremental scan"
	case oneFolder && forceUpdate:
		return "full folder rescan"
	case oneFolder:
		return "folder scan"
	case forceUpdate:
		return "full sweep"
	default:
		return "incremental scan"
	}
}

type scanModeKey struct{}

// withScanMode carries the run's mode to the walk, which is shared with callers
// that have none (ScanDirectory) and so takes it from the context.
func withScanMode(ctx context.Context, mode string) context.Context {
	return context.WithValue(ctx, scanModeKey{}, mode)
}

// scanModeLead is the run's mode as the lead-in of a progress line's detail,
// "" when the caller set none.
func scanModeLead(ctx context.Context) string {
	if mode, _ := ctx.Value(scanModeKey{}).(string); mode != "" {
		return mode + ", "
	}
	return ""
}

func rootOrigin(paths []string, explicit *string, pending bool) scanRootOrigin {
	origin := scanRootOrigin{skipped: new(atomic.Int64), explicit: explicit != nil && *explicit != "", pending: pending}
	if !pending {
		origin.directOnly = map[string]struct{}{}
		origin.roots = make(map[string]struct{}, len(paths))
		for _, path := range paths {
			origin.roots[filepath.Clean(path)] = struct{}{}
		}
	}
	return origin
}

func (o scanRootOrigin) source(path string) string {
	if o.pending {
		return "pending"
	}
	if o.roots == nil {
		return "unknown"
	}
	if _, ok := o.roots[filepath.Clean(path)]; !ok {
		return "dirty"
	}
	if o.explicit {
		return "explicit"
	}
	return "configured"
}

// SkippedDirtyFolders is the last incremental library scan's count for Path
// Settings. A scan of one folder looks at no flagged folders and leaves it.
func (ss *ScanService) SkippedDirtyFolders() int64 { return ss.lastSkippedDirty.Load() }

func (ss *ScanService) reportSkippedDirty(origin scanRootOrigin, log logger.Logger) {
	n := origin.skipped.Load()
	ss.lastSkippedDirty.Store(n)
	if n > 0 {
		log.Info("Skipped %d missing or empty book folders marked for rescan", n)
	}
}

// missingRoot reports one warning per outage across discovery and inline scans.
// Other I/O failures must still reach the normal error handling.
func (ss *ScanService) missingRoot(path string, origin scanRootOrigin, log logger.Logger) bool {
	path = filepath.Clean(path)
	_, err := os.Stat(path)
	if os.IsNotExist(err) {
		if origin.source(path) == "dirty" {
			origin.skipped.Add(1)
			return true
		}
		if _, seen := ss.missingRoots.LoadOrStore(path, struct{}{}); !seen {
			log.Warn("Folder does not exist: %s (source=%s)", path, origin.source(path))
		}
		return true
	}
	if err == nil {
		ss.missingRoots.Delete(path)
	}
	return false
}

func (ss *ScanService) scanFolder(ctx context.Context, folderIdx int, folderPath string, foldersToScan []string, discoveredBooks *atomic.Int64, processedFiles *atomic.Int32, stats *ScanStats, opID string, itemOffset int, checkpoint func(folderIdx, itemOffset int), onAIPhaseWarning func(string), log logger.Logger) error {
	// Folder-transition update: current = books processed so far (global,
	// monotonic), total = books discovered so far (previous folders; this
	// folder's books are added below once ScanDirectoryParallel has counted
	// them). Before any folder is walked total is 0, which the UI renders as
	// an indeterminate bar.
	//
	// Every progress write in this folder pass goes through progress, the one
	// owner of the op's (current, total). The sub-steps below get subStep
	// loggers that keep their messages but publish these cumulative counters;
	// see scan_progress_owner.go for the 0/1 <-> 61,000 flip this prevents.
	progress, _ := ctx.Value(scanProgressKey{}).(*scanProgress)
	if progress == nil { // a caller of scanFolder alone
		progress = newScanProgress(log, processedFiles, discoveredBooks)
	}
	folderLabel := fmt.Sprintf("Folder %d/%d", folderIdx+1, len(foldersToScan))
	progress.report(fmt.Sprintf("Scanning folder %d/%d: %s", folderIdx+1, len(foldersToScan), folderPath))
	log.Info("Scanning folder: %s", folderPath)

	// Check if folder exists
	origin, _ := ctx.Value(scanRootOriginKey{}).(scanRootOrigin)
	if ss.missingRoot(folderPath, origin, log) {
		return nil
	}

	// Scan directory for audiobook files (parallel)
	workers := config.AppConfig.ConcurrentScans
	if workers < 1 {
		workers = 4
	}
	walkCtx := ctx
	if origin.walksDirectOnly(folderPath) {
		walkCtx = context.WithValue(ctx, pendingDirectOnly{}, true)
	}
	books, err := ScanDirectoryParallel(walkCtx, folderPath, workers, progress.subStep(log.With("scanner"), folderLabel))
	if err != nil {
		return fmt.Errorf("failed to scan folder: %w", err)
	}

	log.Info("Found %d audiobook files in %s", len(books), folderPath)
	stats.TotalBooks += len(books)
	if folderPath == libroot.Dir() {
		stats.LibraryBooks += len(books)
	} else {
		stats.ImportBooks += len(books)
	}

	// This folder's real book count is now known; fold it into the cumulative
	// denominator BEFORE processing so the per-book callback below reports a
	// total that already includes every book it will advance through. current
	// (global books processed) therefore never exceeds total (cumulative books
	// discovered) — no max() patch needed.
	discoveredBooks.Add(int64(len(books)))
	busy := &busyBook{}
	progressCallback := func(p BookProgress) {
		progress.book(busy, p)
		if p.Done != "" && ss.activityWriter != nil && opID != "" {
			activity.LogBatch(ss.activityWriter, opID, "tag-scan", "scan-service",
				activity.BatchItem{Name: filepath.Base(p.Done)})
		}
	}

	// Process the books to extract metadata (parallel)
	if len(books) > 0 {
		// Tag every book with its source import path before saving to DB.
		// This must happen before ProcessBooksParallel (which calls CreateBook)
		// so that source_import_path is set on first insert and survives organize.
		// Only apply when the folder being scanned is NOT the organized library root,
		// otherwise we'd overwrite the original import path on re-scans.
		if folderPath != libroot.Dir() {
			source := folderPath
			if fi, serr := os.Stat(folderPath); serr == nil && !fi.IsDir() {
				source = filepath.Dir(folderPath) // one file, named by a person
			}
			for i := range books {
				if books[i].SourceImportPath == "" {
					books[i].SourceImportPath = source
				}
			}
		}

		// Deterministic order is what makes an offset mean the same thing across
		// runs. ScanDirectoryParallel returns books in worker-completion order,
		// which varies run to run — resuming at "offset 4200" against a
		// differently-ordered slice would skip an arbitrary 4200 books and
		// re-run others, so the sort is load-bearing, not cosmetic.
		sort.Slice(books, func(i, j int) bool { return books[i].FilePath < books[j].FilePath })

		start := min(max(itemOffset, 0), len(books))
		if start > 0 {
			log.Info("Resuming folder %s at book %d/%d", folderPath, start, len(books))
			processedFiles.Add(int32(start))
		}

		log.Info("Processing metadata for %d books using %d workers (from offset %d)", len(books), workers, start)
		processChunk := func(ctx context.Context, chunk []Book) error {
			// subStep, not the bare logger: the AI parse phase inside reports
			// (batch, totalBatches) of this chunk, which is not the scan's count.
			return ProcessBooksParallel(ctx, chunk, workers, progressCallback, progress.subStep(log.With("scanner"), folderLabel), onAIPhaseWarning)
		}
		if err := ss.processBookChunks(ctx, books, start, folderIdx, checkpoint, processChunk); err != nil {
			// Do NOT fall through to auto-organize. These books did not get
			// their metadata extracted, so their title/author are whatever the
			// scan started with — frequently empty. Organizing them anyway
			// expands the naming pattern over blank fields and sends every one
			// of them to the same degenerate path, where all but the first fail
			// as "target already occupied".
			//
			// That is not a theoretical risk. In the 4h15m production scan of
			// 2026-08-11 this branch fired 2,406 times with "context canceled",
			// and the same run logged 7,561 "safeRename refusing to overwrite
			// existing destination" and 3,481 organize-collision candidates.
			// 848 books collided on one path,
			// "Unknown Author/Unknown Title/Unknown Title - Unknown Author.mp3".
			//
			// Returning the error also stops this folder being counted as a
			// success: scanFolder used to log here and then `return nil`, so a
			// folder whose metadata pass failed outright was indistinguishable
			// from one that worked.
			log.Error("Failed to process books: %v", err)
			return fmt.Errorf("metadata processing failed for %s (%d books), "+
				"skipping auto-organize so unprocessed books are not filed under "+
				"placeholder names: %w", folderPath, len(books), err)
		}
		log.Info("Successfully processed %d books", len(books))

		// Auto-organize if enabled (via server-layer hook to avoid import cycle).
		// The hook runs the full organize pipeline, which reports its own
		// backup (0/1) and this folder's organize count; the subStep logger
		// keeps those as "Auto-organize: ..." messages on the scan's numbers.
		// Logging, change records and cancellation are the parent's, so the
		// hook's organize rows still land under this op.
		if ss.AutoOrganizeFn != nil {
			ss.AutoOrganizeFn(ctx, books, progress.subStep(log, "Auto-organize"))
		}
	}

	// Update book count for this import path
	ss.updateImportPathBookCount(folderPath, len(books), log)

	return nil
}

// processBookChunks runs ProcessBooksParallel over books[start:] in fixed-size
// chunks, checkpointing the absolute offset after each chunk completes.
//
// Chunking is what gives resume a granularity finer than "a whole folder"
// without giving up parallelism: each chunk is still processed by the full
// worker pool, and only the boundary between chunks is a synchronisation point.
// A chunk is checkpointed only after ProcessBooksParallel returns success for
// it, so a chunk that fails is re-run on resume rather than skipped.
// process is injected rather than calling ProcessBooksParallel directly so the
// chunk boundaries and checkpoint sequence can be tested without a database.
func (ss *ScanService) processBookChunks(
	ctx context.Context,
	books []Book,
	start int,
	folderIdx int,
	checkpoint func(folderIdx, itemOffset int),
	process func(ctx context.Context, chunk []Book) error,
) error {
	for off := start; off < len(books); off += scanChunkSize {
		if err := ctx.Err(); err != nil {
			return err
		}
		end := min(off+scanChunkSize, len(books))
		if err := process(ctx, books[off:end]); err != nil {
			// No checkpoint on failure: recording `end` here would let a resume
			// step over a chunk that never actually processed.
			return err
		}
		if checkpoint != nil {
			checkpoint(folderIdx, end)
		}
	}
	return nil
}

// updateImportPathBookCount stores the accurate total book count for an import
// path after a scan. It queries the DB for the real total (not just what was
// found in this incremental batch) so the stored count stays correct across
// both full and incremental scans.
func (ss *ScanService) updateImportPathBookCount(folderPath string, _ int, log logger.Logger) {
	total, err := ss.db.CountBooksByPathPrefix(folderPath)
	if err != nil {
		log.Warn("Failed to count books for folder %s: %v", folderPath, err)
		return
	}
	// The count and the scan time land in the root's rootscan row, a
	// field-level write (RecordScan) under the root's lock: HEAD's
	// read-modify-write of the whole import_path row could lose a concurrent
	// enable toggle.
	ir, err := roots.Installed().ByPath(context.Background(), folderPath)
	if err != nil {
		return
	}
	if err := roots.Installed().RecordScan(context.Background(), ir.ID, total, time.Now()); err != nil {
		log.Warn("Failed to update book count for folder %s: %v", folderPath, err)
	}
}

func (ss *ScanService) reportCompletion(discoveredBooks int, finalProcessed int, stats *ScanStats, filesFailed int, log logger.Logger) {
	var completionMsg string
	if stats.LibraryBooks > 0 && stats.ImportBooks > 0 {
		completionMsg = fmt.Sprintf("Scan completed. Library: %d books, Import: %d books (Total: %d)", stats.LibraryBooks, stats.ImportBooks, stats.TotalBooks)
	} else if stats.LibraryBooks > 0 {
		completionMsg = fmt.Sprintf("Scan completed. Library: %d books", stats.LibraryBooks)
	} else if stats.ImportBooks > 0 {
		completionMsg = fmt.Sprintf("Scan completed. Import: %d books", stats.ImportBooks)
	} else {
		completionMsg = "Scan completed. No books found"
	}

	// finalProcessed <= discoveredBooks by construction (every processed book was
	// first discovered). Report both as-is: equal on a clean run (100%), and
	// finalProcessed < discoveredBooks when some folders errored out — which is
	// the actual result, not a bar forced to 100% by the old max() patch.
	// File failures do not fail the scan (see ScanRequest.OnFileFailures), so
	// the final progress message is where a finished scan says files failed.
	if filesFailed > 0 {
		completionMsg += fmt.Sprintf(" -- %d file(s) failed; see the operation log", filesFailed)
	}
	log.UpdateProgress(finalProcessed, discoveredBooks, completionMsg)
	log.Info("%s", completionMsg)
}

// ApplyOrganizedFileMetadata updates a book's hash and size fields to reflect
// a newly-organized file path. It is exported so server-layer code can reuse it.
func ApplyOrganizedFileMetadata(book *database.Book, newPath string) {
	hash, err := ComputeFileHash(newPath)
	if err != nil {
		defaultLog.Warn("failed to compute organized hash for %s: %v", newPath, err)
	} else if hash != "" {
		book.FileHash = new(hash)
		book.OrganizedFileHash = new(hash)
		if book.OriginalFileHash == nil {
			book.OriginalFileHash = new(hash)
		}
	}
	if info, err := os.Stat(newPath); err == nil {
		size := info.Size()
		book.FileSize = &size
	}
}

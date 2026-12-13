// file: internal/server/server_maintenance_deps.go
// guid: b4c5d6e7-f8a9-0123-7890-345678901234

// This file implements the maintenance.ServerDeps interface on *Server, giving
// the maintenance plugin access to server internals without creating an import
// cycle (internal/plugins/maintenance must NOT import internal/server).

package server

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"runtime"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/appdirs"
	"github.com/falkcorp/audiobook-organizer/internal/applygate"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/decisions"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/operations"
	"github.com/falkcorp/audiobook-organizer/internal/operations/childop"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	maintenanceplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/sweep"
	"github.com/falkcorp/audiobook-organizer/internal/usermerge"
	"github.com/falkcorp/audiobook-organizer/internal/util"
	"github.com/falkcorp/audiobook-organizer/internal/versions"
	"github.com/falkcorp/audiobook-organizer/internal/walkresume"
	logging "github.com/falkcorp/mediacore/log"
	"golang.org/x/sync/errgroup"
)

// Verify *Server implements maintenance.ServerDeps at compile time.
var _ maintenanceplugin.ServerDeps = (*Server)(nil)

// ---- store access (maintenance.StoreProvider) ----
//
// These replaced a single Store() accessor on the plugin side. They cannot be
// named Store(): *Server already has one, returning the full database.Store for
// the 216 call sites inside internal/server, and a type has exactly one method
// per name. The plugin's accessors therefore carry the name of what they serve.
//
// Each returns s.store unchanged -- the narrowing is in the declared type, not
// in the value, so no behaviour changes and no wrapper is allocated.

// OpsStore implements maintenance.StoreProvider. It is the common path: the 39
// methods the maintenance ops invoke directly.
func (s *Server) OpsStore() maintenanceplugin.OpsStore { return s.store }

// ReconcileStore implements maintenance.StoreProvider. It serves runITunesHeal,
// which forwards the store into internal/reconcile.
func (s *Server) ReconcileStore() maintenanceplugin.ReconcileStore { return s.store }

// PlaylistStore implements maintenance.StoreProvider. It serves
// runITunesPlaylistImport, which forwards the store into internal/itunes/service.
func (s *Server) PlaylistStore() database.UserPlaylistStore { return s.store }

// MetadataCacheStore implements maintenance.StoreProvider. It serves the
// metadata-cache reaper, which reads and deletes rows in the "metadata_cache:"
// keyspace that OpsStore does not cover.
func (s *Server) MetadataCacheStore() database.MetadataCacheStore { return s.store }

// OperationQueueStore implements maintenance.StoreProvider. It serves the
// dedupe-book-file-rows scan guard, which must refuse an apply while a
// library.scan is queued or running.
//
// Returned directly rather than through database.AsCapability because
// ListActiveOperationsV2 IS part of database.Store (operationsStore ->
// OpsV2Store), so a Store-embedding decorator forwards it like every other
// Store method.
func (s *Server) OperationQueueStore() maintenanceplugin.OpQueueReader { return s.store }

// VersionPrimaryStore implements maintenance.StoreProvider. It serves
// version-group-primary-repair: GetChaptersForBook and RecordMetadataChange
// are both part of database.Store, so a Store-embedding decorator forwards
// them and no capability resolution is needed.
func (s *Server) VersionPrimaryStore() maintenanceplugin.VersionPrimaryStore { return s.store }

// FileProvenanceStore exposes the append-only file provenance chain.
//
// The provenance methods are intentionally not part of database.Store, so this
// resolves the capability rather than returning s.store directly. A store that
// does not implement them (a narrow test double, for instance) yields nil, and
// callers are required to treat nil as "not initialized".
//
// 🔴 RESOLVED THROUGH database.AsCapability, NOT A BARE TYPE ASSERTION. These
// accessors run at op-run time, when s.store can sit behind a decorator that
// embeds the Store INTERFACE and so exposes none of the capability methods (Start
// replaced s.store with the Bleve indexedStore decorator until 2026-09-13, then
// NewServer did, until 07-S3). A bare
// `s.store.(database.FileProvenanceStore)` compiles, passes every test that hands
// in a *PebbleStore, and returns nil behind one — which is what this accessor did
// in production from 2026-08-21 until 2026-09-02,
// so maintenance.file-provenance-capture reported "provenance store not
// initialized" on every prod run. store_capability.go tells the story in full.
func (s *Server) FileProvenanceStore() database.FileProvenanceStore {
	if fp, ok := database.AsCapability[database.FileProvenanceStore](s.store); ok {
		return fp
	}
	return nil
}

// ReviewStatusIndexStore hands the maintenance plugin the review status-index
// rebuild. It is not part of database.Store for the same reason the provenance
// methods are not: it is a repair of a store-internal structure, not a library
// operation. A store without it yields nil and the op reports that.
//
// Resolved through database.AsCapability for the reason FileProvenanceStore
// gives: the decorator installed by NewServer hides every capability from a bare
// assertion. TestMaintenanceStoreAccessorsResolveThroughIndexedStore holds both
// accessors to that.
// MergeUserStateStore returns the store for repair-merged-user-state.
func (s *Server) MergeUserStateStore() merge.UserStateRepairStore { return s.store }

// UserMerge returns the admin merge-user service, built once. nil when the store
// lacks the storage capability behind it (the maintenance.user-merge op and the
// Users routes then refuse). Resolved through database.AsCapability inside
// usermerge.New: the store installed by NewServer is a decorator that hides
// capabilities from a bare assertion. Its audit sink writes one audit-tier
// activity entry per completed apply or undo.
func (s *Server) UserMerge() *usermerge.Service {
	s.userMergeOnce.Do(func() {
		var opts []usermerge.Option
		if s.activityService != nil {
			opts = append(opts, usermerge.WithAudit(func(summary string, details map[string]any) {
				if err := s.activityService.Record(database.ActivityEntry{
					Timestamp: time.Now().UTC(), Tier: "audit", Type: activity.TypeUserMerge, Level: "info",
					Source: "user_merge", Summary: summary, Details: details,
				}); err != nil {
					logger.New("usermerge").Warn("recording the user-merge audit entry failed: %v", err)
				}
			}))
		}
		// Merges are permanent once the account store is core's (A9): the
		// wiring says so, here, where the service is built.
		opts = append(opts, usermerge.WithIdentityFlipped(func() bool { return s.identity != nil }))
		// The merge and the footprint run on core's handles when the server was
		// given them; without them they stay unavailable under identity
		// (usermerge.CheckAvailable).
		if id := s.identity; id != nil && id.Admin != nil && id.Users != nil && id.Refresh != nil {
			opts = append(opts, usermerge.WithCoreIdentity(usermerge.CoreIdentity{Admin: id.Admin, Users: id.Users, Refresh: id.Refresh}))
		}
		// Under the tasks flip the runs that could write under the absorbed id
		// are core's, which HEAD's active index does not hold.
		if runs := s.userMergeActiveRuns(); runs != nil {
			opts = append(opts, usermerge.WithActiveRuns(runs))
		}
		svc, err := usermerge.New(s.store, opts...)
		if err != nil {
			logger.New("usermerge").Warn("user merge unavailable: %v", err)
			return
		}
		s.userMerge = svc
	})
	return s.userMerge
}

// IngestVersionStore returns the store for the relink-pre-fix-imports fixer,
// which forwards it into internal/versions.
func (s *Server) IngestVersionStore() versions.IngestStore { return s.store }

func (s *Server) ReviewStatusIndexStore() database.ReviewStatusIndexRepairer {
	if r, ok := database.AsCapability[database.ReviewStatusIndexRepairer](s.store); ok {
		return r
	}
	return nil
}

// OwnerVetoes hands the retired-versions fixer the owner's rejects, read from
// one point-in-time snapshot per run with its stored book ids resolved through
// the retired-version index and the merge survivor (NewOwnerVetoReader). The
// decisions store is built over the engine's raw key-value surface, resolved
// through database.AsCapability so a decorated store still reaches it. nil
// when the store has none (a non-Pebble backend): the fixer then refuses to
// plan.
//
// Every call returns a fresh reader (a replan must see the book state of its
// own moment), but the readers share the Server's decisions.RowCache: the raw
// rows of the decision log (live rejects, pair edges, set members) are scanned
// once and reused until a veto row is written. A label-only record (the applied
// record each retired row writes, an undone, approve or skip) does not touch
// them, so across the rows of one apply the log is not re-scanned. What every
// reader still does, each time it loads (a replan and an apply each load per
// row), is resolve every stored id afresh through the book state, a few reads
// each, and scan the merge journals for the flag-holder follows. Only the log
// scan is shared; the resolution is not, because a retire between two rows
// changes where a stored id leads.
func (s *Server) OwnerVetoes() maintenanceplugin.OwnerVetoReader {
	s.ownerVetoRowsOnce.Do(func() { s.ownerVetoRows = decisions.NewRowCache() })
	return maintenanceplugin.NewOwnerVetoReader(s.store, s.ownerVetoRows)
}

// CombineJournals hands the retired-versions fixer the combine undo journal's
// prefix scan, which is part of database.Store (RawKVStore).
func (s *Server) CombineJournals() maintenanceplugin.CombineJournalScanner {
	if s.store == nil {
		return nil
	}
	return s.store
}

// FragmentRepairReader hands the fragment-consolidation fixer the book
// path-change history and the complete book_file-at-path lookup. All three
// methods are part of database.Store, so no capability resolution is needed.
func (s *Server) FragmentRepairReader() maintenanceplugin.FragmentRepairReader { return s.store }

// DedupVerdictReader hands the duplicate-copies fixer the owner's dedup pair
// verdicts (not_dup labels, decided candidates), which live in the embedding
// store. nil when the server has none: the fixer then refuses to plan.
func (s *Server) DedupVerdictReader() maintenanceplugin.DedupVerdictReader {
	if s.embeddingStore == nil {
		return nil
	}
	return s.embeddingStore
}

// BookTagReader hands the duplicate-copies fixer a book's tags. Both methods
// are part of database.Store.
func (s *Server) BookTagReader() maintenanceplugin.BookTagReader { return s.store }

// BookTagWriter hands the tag-franchise fixer's apply the store's tag writes.
func (s *Server) BookTagWriter() repairs.TagStore { return s.store }

// UserReadStateStore serves the Audible read-status fixer: the user and
// listening-state methods of the store plus its timestamped position write,
// resolved as a capability (maintenanceplugin.NewUserReadStateStore).
func (s *Server) UserReadStateStore() maintenanceplugin.UserReadStateStore {
	return maintenanceplugin.NewUserReadStateStore(s.store)
}

// MasterLists serves the master-list import fixer the uploaded lists. It is
// built over the store's Pebble layer (a capability resolved through the
// decorator chain); nil, as an untyped nil interface, when there is none.
func (s *Server) MasterLists() maintenanceplugin.MasterListStore {
	if st := database.NewMasterListStoreFromStore(s.store); st != nil {
		return st
	}
	return nil
}

// ExternalIDBooks serves the (source, source id) tier of the master-list
// matcher. GetBookByExternalID is part of database.Store.
func (s *Server) ExternalIDBooks() maintenanceplugin.ExternalIDBookLookup { return s.store }

// ---- delegated run helpers ----

func (s *Server) RunMetadataRefreshScan(ctx context.Context, progress operations.ProgressReporter) error {
	return s.runMetadataRefreshScan(ctx, progress)
}

func (s *Server) RunBulkWriteBack(ctx context.Context, opID string, bookIDs []string, doRename bool, startIdx int, progress operations.ProgressReporter) error {
	// runBulkWriteBack applies the bulk backup opt-out (tagger.WithoutBackup,
	// owner decision D69) itself.
	return s.runBulkWriteBack(ctx, opID, bookIDs, doRename, startIdx, progress, nil)
}

func (s *Server) RunAutoPurgeSoftDeleted(ctx context.Context, opID string) error {
	return s.runAutoPurgeSoftDeleted(ctx, opID)
}

// ---- one-shot startup ops ----

// BackfillExternalIDs backs maintenance.external-id-backfill. ifNeeded=false
// (an operator's run) runs in full even when an earlier pass recorded
// completion; ifNeeded=true (the boot enqueue) skips once it has, and reports
// skipped. See backfillExternalIDs.
func (s *Server) BackfillExternalIDs(ctx context.Context, ifNeeded bool, progress func(processed, total int, msg string), run walkresume.Run) (skipped bool, err error) {
	return s.backfillExternalIDs(ctx, progress, ifNeeded, walkresume.WithRun(run))
}

// StripMovementAtoms backs maintenance.movement-atom-cleanup and reports
// whether the cleanup's done flag was already set (nothing to do). err is
// walkresume.ErrYield when the walk stopped on purpose after a checkpoint
// (run.YieldDue); the cleanup has no other error to report.
func (s *Server) StripMovementAtoms(ctx context.Context, run walkresume.Run) (alreadyDone bool, err error) {
	res := s.stripMovementAtoms(ctx, walkresume.WithRun(run))
	if res.Yielded {
		return false, walkresume.ErrYield
	}
	return res.AlreadyDone, nil
}

func (s *Server) RemuxMalformedM4BFiles(ctx context.Context, progress func(processed, total int, msg string), run walkresume.Run) (alreadyDone bool, err error) {
	return s.remuxMalformedM4BFiles(ctx, progress, walkresume.WithRun(run))
}

func (s *Server) TranscodeMalformedM4BFiles(ctx context.Context, progress func(processed, total int, msg string), run walkresume.Run) (alreadyDone bool, err error) {
	return s.transcodeMalformedM4BFiles(ctx, progress, walkresume.WithRun(run))
}

// QuarantineKnownBadFiles backs the quarantine_after step of
// maintenance.malformed-m4b-transcode. See quarantineKnownBadFiles.
func (s *Server) QuarantineKnownBadFiles(ctx context.Context) (quarantined int, alreadyDone bool, err error) {
	return s.quarantineKnownBadFiles(ctx)
}

// ---- store helpers ----

func (s *Server) CleanupOrphanedTempFiles(rootDir string, opID string) int {
	// appdirs.Current() rather than a new deps-interface method: the sweep
	// DELETES, and the maintenance plugin's deps interface would have to carry
	// an AppDirs accessor for every future walker otherwise. server already
	// reads the process config, so resolving here keeps the interface at one
	// method and the rule at one resolver.
	removed := sweep.CleanupOrphanedTempFiles(rootDir, appdirs.Current(), s.activityWriter, opID)
	// Flush the sweep's batched per-file entries BEFORE the summary: both reach
	// the feed through the writer's one channel, and an unflushed batch is
	// queued only when its debounce timer fires, so emitting the summary first
	// shows "Removed N" as older than the entries it summarises. The flush
	// lives here, not in the caller, so every caller gets the order.
	activity.FlushOperation(s.activityWriter, opID)
	// The run's summary entry, NoOp-tagged when nothing was removed. It was
	// written only by scheduler.temp-file-cleanup, the scheduled twin merged
	// into maintenance.temp-file-cleanup on 2026-10-10; emitting it here keeps
	// the activity feed's daily line now that the task enqueues the survivor.
	// Same shape as runAutoPurgeSoftDeleted's summary.
	activity.EmitInfo(s.activityWriter, opID, "temp-file-cleanup", "temp-file-cleanup",
		fmt.Sprintf("Removed %d orphaned temp files", removed),
		activity.TagsIf(removed == 0, activity.NoOpTag)...)
	return removed
}

func (s *Server) CleanupTrashedVersions() (versions.CleanupResult, error) {
	// The kept-file sweep's switch is read here, once, and passed down: a flip
	// mid-run cannot make the night half report-only and half applied.
	return CleanupTrashedVersions(s.storeForWiring(), s.versionPurgeGuard(), config.KeptSweepApplyEnabled())
}

// ---- optional component accessors ----

func (s *Server) ActivityFlushOp(opID string) {
	activity.FlushOperation(s.activityWriter, opID)
}

func (s *Server) InvalidateDedupCache() {
	if s.dedupCache != nil {
		s.dedupCache.Invalidate("author-duplicates")
	}
}

// InvalidateAuthorsCache drops the cached author list so a maintenance op that
// renamed or deleted authors is visible immediately rather than after the
// cache's 24-hour TTL. Mirrors what entities_ops.go already does on the
// interactive merge path.
func (s *Server) InvalidateAuthorsCache() {
	if s.authorsCache != nil {
		s.authorsCache.InvalidateAll()
	}
}

// InvalidateSeriesCache drops the cached series list. The series counterpart of
// InvalidateAuthorsCache, and it exists for the same reason: the cache carries a
// 24-hour TTL, is warmed at startup by warmSeriesCache, and was invalidated only
// by the interactive entities API. A maintenance op that merged or deleted
// series therefore left /api/v1/series serving the pre-op list for up to a day.
//
// Measured on production 2026-08-14: a maintenance.series-prune run reported
// "17 duplicates merged, 326 orphans deleted, 0 errors" and the series list kept
// returning the same 14,629 rows with the same 329 zero-book entries — a
// completed repair that is indistinguishable from one that silently did nothing.
func (s *Server) InvalidateSeriesCache() {
	if s.seriesCache != nil {
		s.seriesCache.InvalidateAll()
	}
}

func (s *Server) OptimizeAIScanStore(ctx context.Context) error {
	if s.aiScanStore == nil {
		return nil
	}
	return s.aiScanStore.Optimize(ctx)
}

func (s *Server) OptimizeOLStore(ctx context.Context) error {
	if s.olService == nil {
		return nil
	}
	// One load: a second Store() call can see nil where the first saw a store
	// (a delete or factory reset closing it in between).
	store := s.olService.LiveStore()
	if store == nil {
		return nil
	}
	return store.Optimize(ctx)
}

func (s *Server) AIScanStoreCompactionStats() (database.CompactionStats, bool) {
	if s.aiScanStore == nil {
		return database.CompactionStats{}, false
	}
	return s.aiScanStore.CompactionStats()
}

func (s *Server) OLStoreCompactionStats() (database.CompactionStats, bool) {
	if s.olService == nil {
		return database.CompactionStats{Absent: true}, false
	}
	// Under olService.Mu: the delete-OL-data handler closes and nils the
	// store while holding it.
	return s.olService.CompactionStats()
}

func (s *Server) PruneOldLogs(ctx context.Context, retentionDays int, onProgress func(kind string, scanned, totalPruned int)) (int, error) {
	retLog := logger.New("purge_old_logs")
	return logger.PruneOldLogs(ctx, s.storeForWiring(), retentionDays, retLog, onProgress)
}

// MaintainActivityLog runs the non-compaction half of the nightly activity-log
// retention cycle: summarize old change entries, prune old debug entries, and
// finally repair orphaned secondary index entries. Compaction is NOT here: the
// cleanup op calls CompactActivityEntries itself, and only while nightly
// compaction is disabled, so the two never double-compact.
//
// The repair pass is last on purpose. The three passes before it delete primary
// rows (and, since the index-deletion fix, their own index entries), so running
// repair afterwards also sweeps anything a pass could not reach — an entry whose
// stored JSON would not decode, for instance, keeps both its primary and its
// indexes, and stays consistent rather than becoming an orphan. Repair is
// idempotent and reports its own counts, so a nightly run that finds nothing
// costs one scan and says zero.
func (s *Server) MaintainActivityLog(ctx context.Context, changeDays, debugDays int) (summarized int, pruned int, indexOrphansRemoved int64, err error) {
	if s.activityService == nil {
		return 0, 0, 0, nil
	}

	// Each phase boundary is a liveness stamp for the nightly op (through the
	// WithMaintenanceProgress hook on ctx, if any). Summarize, Prune and the
	// index repair also report from inside, per batch, and each stops at its
	// next batch once ctx is cancelled.
	if changeDays <= 0 {
		changeDays = 90
	}
	changeCutoff := time.Now().AddDate(0, 0, -changeDays)
	database.ReportMaintenanceProgress(ctx, database.MaintenancePhaseSummarize, "", 0)
	sumCount, err := s.activityService.Summarize(ctx, changeCutoff, "change")
	if err != nil {
		return 0, 0, 0, fmt.Errorf("summarize activity: %w", err)
	}

	if debugDays <= 0 {
		debugDays = 30
	}
	debugCutoff := time.Now().AddDate(0, 0, -debugDays)
	database.ReportMaintenanceProgress(ctx, database.MaintenancePhasePrune, "", 0)
	pruneCount, err := s.activityService.Prune(ctx, debugCutoff, "debug")
	if err != nil {
		return sumCount, 0, 0, fmt.Errorf("prune activity: %w", err)
	}

	database.ReportMaintenanceProgress(ctx, database.MaintenancePhaseRepairIndexes, "", 0)
	repair, err := s.activityService.Store().RepairActivityIndexes(ctx)
	if err != nil {
		return sumCount, pruneCount, 0, fmt.Errorf("repair activity indexes: %w", err)
	}

	return sumCount, pruneCount, repair.Deleted, nil
}

// CompactActivityEntries is the compaction pass alone: every compactable-tier
// row older than cutoff collapsed into daily digests. It is the
// single implementation behind both the nightly cleanup (MaintainActivityLog
// above) and the user-triggered maintenance.compact-activity-log op.
//
// The progress hook rides the context (database.WithCompactProgress) rather
// than the store method's signature; see that function for why.
func (s *Server) CompactActivityEntries(ctx context.Context, cutoff time.Time, progress database.CompactProgress) (database.CompactResult, error) {
	if s.activityService == nil {
		return database.CompactResult{}, nil
	}
	return s.activityService.CompactByDay(database.WithCompactProgress(ctx, progress), cutoff)
}

// RecompactActivityDigests re-derives legacy digest items in the activity
// store. It backs the maintenance.recompact-activity-digests op.
func (s *Server) RecompactActivityDigests(ctx context.Context) (database.RecompactResult, error) {
	if s.activityService == nil {
		return database.RecompactResult{}, nil
	}
	return s.activityService.RecompactDigests(ctx)
}

// ActivityFilterIndexBackfiller returns the Pebble activity store behind the
// activity service for maintenance.activity-filter-index-backfill, or nil when
// the service is not wired or holds some other ActivityStorer (a test double);
// the op refuses in that case rather than no-op.
func (s *Server) ActivityFilterIndexBackfiller() database.ActivityFilterIndexBackfiller {
	if s.activityService == nil {
		return nil
	}
	if p := database.FindPebbleActivityStore(s.activityService.Store()); p != nil {
		return p
	}
	return nil
}

// ---- feature flags ----

func (s *Server) HasDedupEngine() bool {
	return s.dedupEngine != nil
}

func (s *Server) HasMetadataFetchService() bool {
	return s.metadataFetchService != nil
}

// HasAIParsing reports that books' AI layer exists and enable_ai_parsing is
// on. HEAD asked for the scalar OpenAI key instead; since the F7-09 flip the
// key is the ai/openai instance's secret and the router picks the endpoint, so
// the key field says nothing about whether a call can be served.
func (s *Server) HasAIParsing() bool {
	l := s.aiLayer()
	return l != nil && l.IsEnabled()
}

func (s *Server) RootDir() string {
	return libroot.Dir()
}

// LogRetentionDays returns the effective purge window: the configured days,
// the default (90) for 0, and 0 ("do not purge") for -1.
func (s *Server) LogRetentionDays() int {
	return logging.ResolveLogRetentionDays(config.Snapshot().LogRetentionDays)
}

func (s *Server) AIJournalRetentionDays() int {
	return config.Snapshot().AIJournalRetentionDays
}

func (s *Server) PurgeSoftDeletedAfterDays() int {
	return config.Snapshot().PurgeSoftDeletedAfterDays
}

func (s *Server) ActivityLogCompactionDays() int {
	return config.Snapshot().ActivityLogCompactionDays
}

func (s *Server) ActivityLogNightlyCompactionEnabled() bool {
	return config.Snapshot().ActivityLogNightlyCompactionEnabled
}

func (s *Server) ActivityLogFullDetailDays() int {
	return config.Snapshot().ActivityLogFullDetailDays
}

func (s *Server) ActivityLogRetentionChangeDays() int {
	return config.Snapshot().ActivityLogRetentionChangeDays
}

func (s *Server) ActivityLogRetentionDebugDays() int {
	return config.Snapshot().ActivityLogRetentionDebugDays
}

func (s *Server) BackupRetentionDays() int {
	return config.EffectiveBackupRetentionDays()
}

// ---- operation orchestration (maintenance.library-optimize) ----

// EnqueueOp implements maintenance.ServerDeps. It delegates to the UOS registry.
// Returns an error if the registry is not initialized or the operation enqueue fails.
func (s *Server) EnqueueOp(ctx context.Context, defID string, params any) (string, error) {
	if s.opRegistry == nil {
		return "", fmt.Errorf("operations registry not initialized")
	}
	return s.opRegistry.EnqueueOp(ctx, defID, params)
}

// ---- scan stand-down (maintenance.ScanController) ----
//
// These delegate to the operations registry's scan stand-down control (PR #3080)
// so a write op can quiesce a running library.scan for its apply phase. Unlike
// EnqueueOp, a nil registry is NOT an error here: no registry means no scanner to
// race, so the safe degraded answer is "granted, nothing to stand down" — a no-op
// release and, for renew/valid, true (the lease can't be lost because there is
// none). That keeps ops running unchanged in test/degraded contexts while still
// enforcing the interlock wherever a real scanner exists.

// AcquireScanStandDown implements maintenance.ScanController.
func (s *Server) AcquireScanStandDown(ctx context.Context, holderOpID, reason string) (func(), error) {
	if s.opRegistry == nil {
		return func() {}, nil
	}
	return s.opRegistry.AcquireScanStandDown(ctx, holderOpID, reason)
}

// RenewScanStandDown implements maintenance.ScanController.
func (s *Server) RenewScanStandDown(holderOpID string) bool {
	if s.opRegistry == nil {
		return true
	}
	return s.opRegistry.RenewScanStandDown(holderOpID)
}

// triageLoadBooks reads every book the candidates name, plus its live file
// rows, on a pool of runtime.NumCPU() workers. books[id] is nil for a failed or
// missing lookup; files has an entry only for a book whose file read worked.
func (s *Server) triageLoadBooks(ctx context.Context, candidates []database.DedupCandidate) (
	books map[string]*database.Book, files map[string][]database.BookFile, lookupErrs int, firstLookupErr error,
) {
	ids := make([]string, 0, len(candidates))
	seen := make(map[string]bool, len(candidates))
	for _, c := range candidates {
		for _, id := range [2]string{c.EntityAID, c.EntityBID} {
			if !seen[id] {
				seen[id] = true
				ids = append(ids, id)
			}
		}
	}
	books = make(map[string]*database.Book, len(ids))
	files = make(map[string][]database.BookFile, len(ids))
	var mu sync.Mutex
	var g errgroup.Group
	g.SetLimit(runtime.NumCPU())
	for _, id := range ids {
		if ctx.Err() != nil {
			break
		}
		g.Go(func() error {
			b, gerr := s.Ops().GetBookByID(id)
			var fs []database.BookFile
			var ferr error
			if gerr == nil && b != nil {
				fs, ferr = s.Ops().GetBookFiles(id)
			}
			mu.Lock()
			defer mu.Unlock()
			books[id] = b
			if gerr != nil {
				lookupErrs++
				if firstLookupErr == nil {
					firstLookupErr = fmt.Errorf("get book %s: %w", id, gerr)
				}
			}
			if gerr == nil && b != nil && ferr == nil {
				files[id] = fs
			}
			return nil
		})
	}
	_ = g.Wait()
	return books, files, lookupErrs, firstLookupErr
}

// ScanStandDownValid implements maintenance.ScanController.
func (s *Server) ScanStandDownValid(holderOpID string) bool {
	if s.opRegistry == nil {
		return true
	}
	return s.opRegistry.ScanStandDownValid(holderOpID)
}

// DedupTriageExactPending implements maintenance.ServerDeps. It pages all
// pending book dedup candidates, classifies each via ClassifyCandidate, and
// returns a TriageReport with per-population counts and up to 5 examples each.
// When apply is false (dry-run), no candidates are modified — PurgeableCount
// communicates what WOULD be dismissed. When apply is true, every candidate
// whose class is maintenanceplugin.IsPurgeable (stub/stale) is dismissed
// via s.embeddingStore.UpdateCandidateStatus(id, "dismissed") — never
// DeleteCandidate: dismiss keeps the historical record, maintains the
// "dedup:s:" status secondary index, is reversible, and (per PR #1973's
// terminal-status guard) prevents a dismissed candidate from resurrecting on
// a later rescan. genuine/fragment/title_leak/unknown candidates are never touched.
// Individual dismiss failures are counted, not fatal — the first error is
// logged and the pass continues so one bad row can't abort the whole apply.
func (s *Server) DedupTriageExactPending(ctx context.Context, apply bool) (*maintenanceplugin.TriageReport, error) {
	if s.embeddingStore == nil {
		return nil, fmt.Errorf("embedding store not initialized")
	}

	candidates, _, err := s.embeddingStore.ListCandidates(database.CandidateFilter{
		EntityType: "book",
		Status:     "pending",
		Limit:      1_000_000,
	})
	if err != nil {
		return nil, fmt.Errorf("list candidates: %w", err)
	}
	slog.Info("dedup triage: starting", "candidates", len(candidates))

	// Load every book a candidate names, with its live file rows, once.
	// A book appears in many pairs; the reads are independent, so they run on
	// a bounded pool (CLAUDE.md "Concurrency"). Failed lookups are counted
	// (not swallowed) — a nil book skews the classification toward
	// stub/unknown, so the report must disclose them. A failed file read
	// only skips the file-overlap check for that book (files stay nil).
	books, files, lookupErrs, firstLookupErr := s.triageLoadBooks(ctx, candidates)
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	getBook := func(id string) *database.Book { return books[id] }

	type popState struct {
		count    int
		examples []maintenanceplugin.TriageExample
	}
	pops := map[maintenanceplugin.TriageClass]*popState{
		maintenanceplugin.TriageClassGenuine:   {},
		maintenanceplugin.TriageClassStale:     {},
		maintenanceplugin.TriageClassStub:      {},
		maintenanceplugin.TriageClassFragment:  {},
		maintenanceplugin.TriageClassTitleLeak: {},
		maintenanceplugin.TriageClassUnknown:   {},
	}

	// dismissedCount / dismissErrs / firstDismissErr only accumulate when
	// apply=true; dismiss failures are logged (first one) but do not abort
	// the pass — one bad row must not stop the rest of the purge.
	var dismissedCount int
	var dismissErrs int
	var firstDismissErr error

	for i := range candidates {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		default:
		}
		if i > 0 && i%5000 == 0 {
			slog.Info("dedup triage: progress",
				"processed", i, "total", len(candidates), "lookup_errors", lookupErrs)
		}
		c := candidates[i]
		a := getBook(c.EntityAID)
		b := getBook(c.EntityBID)

		var tf *maintenanceplugin.TriageFiles
		if fa, okA := files[c.EntityAID]; okA {
			if fb, okB := files[c.EntityBID]; okB {
				tf = &maintenanceplugin.TriageFiles{A: fa, B: fb}
			}
		}
		cls, reason := maintenanceplugin.ClassifyCandidate(c, a, b, tf)
		ps := pops[cls]
		ps.count++

		// A manual candidate is classified and reported like any other but
		// never dismissed: a rowless shell book classifies as a stub, which is
		// exactly the pair a human enqueues to look at.
		//
		// A same-path pair is review-queue-only as well (dedup.SamePathPair),
		// and the write goes through ReclassifyCandidate, which re-checks the
		// row at write time: a pair a human pinned or decided after this pass
		// listed it is left alone and not counted as an error.
		_, reviewOnly := dedup.AutomatedResolutionRefusal(c, a, b)
		if apply && maintenanceplugin.IsPurgeable(cls) && !reviewOnly {
			derr := s.embeddingStore.ReclassifyCandidate(c.ID, "pending", "dismissed")
			if errors.Is(derr, database.ErrManualCandidateProtected) || errors.Is(derr, database.ErrCandidateStatusChanged) {
				logger.InfoCtx(ctx, "dedup triage: left a row changed since the list", "candidate_id", c.ID, "reason", derr)
			} else if derr != nil {
				dismissErrs++
				if firstDismissErr == nil {
					firstDismissErr = fmt.Errorf("dismiss candidate %d: %w", c.ID, derr)
					slog.Error("dedup triage: dismiss failed, continuing pass",
						"candidate_id", c.ID, "class", string(cls), "error", derr)
				}
			} else {
				dismissedCount++
			}
		}

		if len(ps.examples) < 5 {
			titleA, titleB := "", ""
			if a != nil {
				titleA = a.Title
			}
			if b != nil {
				titleB = b.Title
			}
			ps.examples = append(ps.examples, maintenanceplugin.TriageExample{
				CandidateID: c.ID,
				BookAID:     c.EntityAID,
				BookBID:     c.EntityBID,
				BookATitle:  titleA,
				BookBTitle:  titleB,
				Layer:       c.Layer,
				Reason:      reason,
			})
		}
	}

	report := &maintenanceplugin.TriageReport{
		ScannedAt:        time.Now(),
		TotalScanned:     len(candidates),
		Populations:      make(map[maintenanceplugin.TriageClass]maintenanceplugin.TriagePopulation, len(pops)),
		BookLookupErrors: lookupErrs,
		DismissedCount:   dismissedCount,
	}
	for cls, ps := range pops {
		report.Populations[cls] = maintenanceplugin.TriagePopulation{
			Class:    cls,
			Count:    ps.count,
			Examples: ps.examples,
		}
		switch {
		case maintenanceplugin.IsPurgeable(cls):
			report.PurgeableCount += ps.count
		case cls == maintenanceplugin.TriageClassGenuine:
			report.KeepCount += ps.count
		default:
			report.ReviewCount += ps.count
		}
	}
	if lookupErrs > 0 {
		slog.Warn("dedup triage: book lookups failed — population counts may be skewed",
			"lookup_errors", lookupErrs, "first_error", firstLookupErr)
	}
	if dismissErrs > 0 {
		slog.Warn("dedup triage: some dismiss writes failed — DismissedCount is a lower bound",
			"dismiss_errors", dismissErrs, "first_error", firstDismissErr)
	}
	slog.Info("dedup triage: complete",
		"scanned", report.TotalScanned,
		"purgeable", report.PurgeableCount,
		"keep", report.KeepCount,
		"review", report.ReviewCount,
		"lookup_errors", lookupErrs,
		"apply", apply,
		"dismissed", dismissedCount,
		"dismiss_errors", dismissErrs)
	return report, nil
}

// CachedMetadataCandidates implements maintenance.ServerDeps: the cached
// candidate row through metafetch's GetCachedCandidates, so candidates an
// earlier search version cached are filtered by the current position rules.
func (s *Server) CachedMetadataCandidates(bookID string) (*database.MetadataCandidateCache, error) {
	if s.metadataFetchService == nil {
		return nil, nil
	}
	entry, _, err := s.metadataFetchService.GetCachedCandidates(bookID)
	return entry, err
}

// FetchMetadataByTitle implements maintenance.ServerDeps: the title-only
// metadata fetch-and-apply the production-author resolvers loop over. It hands
// back only the author ID the book ends with, the one thing they read.
func (s *Server) FetchMetadataByTitle(ctx context.Context, bookID string) (*int, error) {
	if s.metadataFetchService == nil {
		return nil, errors.New("metadata fetch service not initialized")
	}
	// The resolvers loop over every book credited to a production company and
	// nobody picks one: Unattended, so a retired book comes back as
	// metafetch.ErrBookRetired for the caller to count as a skip.
	resp, err := s.metadataFetchService.FetchMetadataForBookByTitle(ctx, bookID, metafetch.Unattended)
	if err != nil {
		return nil, err
	}
	if resp == nil || resp.Book == nil {
		return nil, nil
	}
	return resp.Book.AuthorID, nil
}

// SearchTranscriptionCandidate implements maintenance.ServerDeps.
// Uses the local metadata cache — no external API calls. Returns the top
// cached candidate (title, author, series, score) and true when one exists;
// the zero value and false on cache-miss or unavailable service.
//
// A top candidate metafetch.CandidateIdentityStale refuses (a row marked
// Stale because the book was retitled or re-credited after the fetch, or one
// fetched for an ASIN the book no longer carries) is not a candidate either:
// ApplyTranscriptionCandidate refuses it (transcriptionCacheIdentity), and the
// op's dry run must skip the same books its real run skips.
func (s *Server) SearchTranscriptionCandidate(ctx context.Context, bookID, transTitle, transAuthor string) (maintenanceplugin.TranscriptionCandidate, bool, error) {
	return s.transcriptionRunner(s.metadataFetchService).SearchTranscriptionCandidate(ctx, bookID, transTitle, transAuthor)
}

// transcriptionRunner is the transcription auto-match over one fetch service:
// the process service for HEAD (the two Server methods), a run's gated service
// for the native kind (TaskInputs, NewTranscriptionRunners). books serves the
// reads only; every write is the service's apply, through the service's store.
type transcriptionRunner struct {
	svc   *metafetch.Service
	books bookReader
}

var _ maintenanceplugin.TranscriptionRunners = transcriptionRunner{}

func (s *Server) transcriptionRunner(svc *metafetch.Service) transcriptionRunner {
	r := transcriptionRunner{svc: svc}
	if s.store != nil {
		r.books = s.store
	}
	return r
}

// SearchTranscriptionCandidate is Server.SearchTranscriptionCandidate over r.
func (r transcriptionRunner) SearchTranscriptionCandidate(_ context.Context, bookID, transTitle, _ string) (maintenanceplugin.TranscriptionCandidate, bool, error) {
	if r.svc == nil {
		return maintenanceplugin.TranscriptionCandidate{}, false, nil
	}
	entry, _, err := r.svc.GetCachedCandidates(bookID)
	if err != nil {
		return maintenanceplugin.TranscriptionCandidate{}, false, err
	}
	if entry == nil || len(entry.Candidates) == 0 {
		return maintenanceplugin.TranscriptionCandidate{}, false, nil
	}
	// Cache is stored score-descending. A row merged from several ladder
	// stand-ins can hold the transcription's book anywhere in it, so the
	// candidate is the best one whose title is the transcription's
	// (transcriptionCandidateSlot), not blindly slot 0.
	var best metafetch.MetadataCandidate
	if err := json.Unmarshal(entry.Candidates[transcriptionCandidateSlot(entry, transTitle)], &best); err != nil {
		return maintenanceplugin.TranscriptionCandidate{}, false, nil
	}
	// A review-only top candidate (Open Library, Google Books; owner decision
	// 2026-10-06) is never applied unattended: the book has no candidate for
	// this op, and ApplyTranscriptionCandidate refuses it too.
	if applygate.ReviewOnlySource(&best) {
		return maintenanceplugin.TranscriptionCandidate{}, false, nil
	}
	if entry.Stale {
		return maintenanceplugin.TranscriptionCandidate{}, false, nil
	}
	// The ASIN leg needs the book. Without a store there is no apply either
	// (ApplyTranscriptionCandidate refuses "database not initialized").
	store := r.books
	if store == nil {
		return maintenanceplugin.TranscriptionCandidate{}, false, nil
	}
	book, err := store.GetBookByID(bookID)
	if err != nil {
		return maintenanceplugin.TranscriptionCandidate{}, false, fmt.Errorf("get book %s for the candidate identity check: %w", bookID, err)
	}
	if book == nil || metafetch.CandidateIdentityStale(entry, book, &best) != nil {
		return maintenanceplugin.TranscriptionCandidate{}, false, nil
	}
	// An owner-rejected top candidate is never offered either: a rejection
	// re-orders the row (owner_rejected_rerank.go), so a rejected slot 0
	// means no other candidate is left. An unreadable rejection list is an
	// error (the op skips and logs the book), never "nothing rejected".
	if why, rerr := transcriptionOwnerRejected(r.books, bookID, &best); rerr != nil {
		return maintenanceplugin.TranscriptionCandidate{}, false, rerr
	} else if why != "" {
		return maintenanceplugin.TranscriptionCandidate{}, false, nil
	}
	// The live runtime gate. The op's own title leg IS a transcription
	// agreement, so the candidate must also fit the book's runtime. The
	// candidate is still returned (found) with RuntimeUnverified set, so the
	// op counts the book in its dry run instead of silently dropping it;
	// ApplyTranscriptionCandidate re-checks and refuses it.
	runtimeUnverified := transcriptionRuntimeUnverified(r.books, book, &best) != nil
	return maintenanceplugin.TranscriptionCandidate{Title: best.Title, Author: best.Author, Series: best.Series, ManualOnly: best.ManualOnly, Score: best.Score, RuntimeUnverified: runtimeUnverified}, true, nil
}

// transcriptionCandidateSlot is the index of the candidate the transcription
// auto-match reads from entry (which holds at least one): the first whose
// title is the transcribed title (util.NormalizeTitle equality, the same test
// the op's own title gate applies), else slot 0. The search half and the apply
// half both use it, with the title the op gated on, so they name the same
// candidate. It only ever selects a candidate the op's title gate would accept,
// and every refusal (review-only, stale identity, owner-rejected, runtime) is
// then applied to the chosen candidate exactly as to slot 0.
func transcriptionCandidateSlot(entry *metafetch.MetadataCandidateCache, transTitle string) int {
	want := util.NormalizeTitle(transTitle)
	if want == "" {
		return 0
	}
	for i, raw := range entry.Candidates {
		var c metafetch.MetadataCandidate
		if json.Unmarshal(raw, &c) == nil && util.NormalizeTitle(c.Title) == want {
			return i
		}
	}
	return 0
}

// transcriptionRuntimeUnverified is the live runtime gate of the transcription
// auto-match: nil when the candidate's runtime fits the book's files, the
// verdict otherwise (fragment, mismatch, unknown). It reads the book's files
// now; it never trusts the stamp a cached row carries, which may predate the
// last file change. An unreadable file list yields an unknown runtime, which
// refuses (the safe direction).
func transcriptionRuntimeUnverified(files database.BookFilesGetter, book *database.Book, cand *metafetch.MetadataCandidate) *metafetch.TranscriptionRuntimeCheck {
	rt, err := database.LoadBookRuntime(files, book)
	if err != nil {
		transcriptionApplyLog.Warn("transcription runtime gate: book files unreadable, runtime treated as unknown: book_id=%s err=%v",
			logger.SanitizeLogValue(book.ID), err)
	}
	return metafetch.TranscriptionRuntimeVerdict(rt, cand.DurationSec)
}

// transcriptionApplyLog is the process log of ApplyTranscriptionCandidate's
// refusals (internal/logger, printf-style).
var transcriptionApplyLog = logger.New("apply-transcription-candidate")

// errTranscriptionASINConflict refuses a transcription apply whose top cached
// candidate names a different ASIN than the book already carries.
var errTranscriptionASINConflict = errors.New("cached candidate ASIN conflicts with the book's ASIN")

// errTranscriptionReviewOnly refuses a transcription apply whose top cached
// candidate is review-only (applygate.ReviewOnlySource).
var errTranscriptionReviewOnly = errors.New("cached candidate is review-only (Open Library / Google Books / the local catalog)")

// errTranscriptionOwnerRejected refuses a transcription apply whose top
// cached candidate the owner rejected (applygate.ReasonOwnerRejected).
var errTranscriptionOwnerRejected = errors.New("cached candidate was rejected by the owner")

// transcriptionOwnerRejected is the owner-rejected check of the transcription
// auto-match, which applies without the bulk gate: the gate's own leg
// (applygate.Rejections), so the two cannot disagree. why is "" when c is not
// rejected; a rejection list that cannot be read is an error.
func transcriptionOwnerRejected(r metafetch.RejectedCandidateReader, bookID string, c *metafetch.MetadataCandidate) (why string, err error) {
	rej := applygate.LoadRejections(r, bookID)
	if rej.ReadErr != nil {
		return "", fmt.Errorf("%s: book %s: %w", applygate.ReasonOwnerRejectionCheckFailed, bookID, rej.ReadErr)
	}
	if rej.Keys.HasCandidate(c) {
		return applygate.ReasonOwnerRejected + ": " + c.Source + " candidate " + strconv.Quote(c.Title), nil
	}
	return "", nil
}

// transcriptionASINConflict describes an ASIN disagreement between book and
// cand, or returns "" when either has none or they agree: the bulk gate's
// asin_conflict rule itself (applygate.CheckASIN), not a copy of it.
func transcriptionASINConflict(book *database.Book, cand metafetch.MetadataCandidate) string {
	if r := applygate.CheckASIN(book, &cand); r.Outcome == applygate.OutcomeBlock {
		return r.Detail
	}
	return ""
}

// ApplyTranscriptionCandidate implements maintenance.ServerDeps.
// Uses the local metadata cache to avoid a redundant external search, then
// applies the top cached candidate. TASK-02 audio-confirm logic sets
// MetadataReviewStatus="audio_confirmed" when the candidate title matches the
// book's transcribed title.
//
// TOCTOU guard (MATCH-6/BUG-3/QUAL-3): the caller (runAutoMatchTranscribed)
// gates on the candTitle/candAuthor returned by an earlier
// SearchTranscriptionCandidate read and passes that exact identity here as
// gatedTitle/gatedAuthor. Because the metadata cache is shared and keyed only
// by book ID, it can be refreshed between the gate and this call (a
// concurrent metadata search, another maintenance op, a UI-driven re-fetch).
// Re-reading Candidates[0] without re-checking identity would risk applying
// an ungated candidate while logging the stale, gated title as "applied". To
// close that window, verify the re-read cache slot 0 still matches the gated
// identity before applying, and error out on mismatch — the caller already
// treats a non-nil error as "skip + log".
//
// SourceHash layer (INIT-3-T5): the slot-0 identity re-check catches a cache
// row whose top candidate was swapped, but NOT a row whose search INPUTS
// drifted (the book's title or author was edited) while the top candidate
// happened to stay put. The row's identity is checked exactly as the bulk-apply
// planner checks it (planCachedApply): ValidateCachedIdentityForBook with the
// book's LIVE authors, and for a row found by the book's transcribed title the
// same transcription lift (cachedTranscribedSearch +
// applygate.TranscribedIdentityLifts). A row the planner accepts is accepted
// here and one it refuses is refused here; before 2026-09-28 this path used
// ValidateCachedIdentity with the Book.Author snapshot and the full
// narrator/series shape, so it refused every batch row hashed with the live
// author or a transcribed query. Legacy rows with an empty hash fail open with
// a warning, as in the planner. Both guards are kept.
func (s *Server) ApplyTranscriptionCandidate(ctx context.Context, bookID, gatedTitle, gatedAuthor string) error {
	return s.transcriptionRunner(s.metadataFetchService).ApplyTranscriptionCandidate(ctx, bookID, gatedTitle, gatedAuthor)
}

// ApplyTranscriptionCandidate is Server.ApplyTranscriptionCandidate over r.
func (r transcriptionRunner) ApplyTranscriptionCandidate(_ context.Context, bookID, gatedTitle, gatedAuthor string) error {
	if r.svc == nil {
		return fmt.Errorf("metadata fetch service not initialized")
	}
	entry, _, err := r.svc.GetCachedCandidates(bookID)
	if err != nil {
		return fmt.Errorf("get cached candidates for book %s: %w", bookID, err)
	}
	if entry == nil || len(entry.Candidates) == 0 {
		return fmt.Errorf("no cached candidates for book %s", bookID)
	}

	// SourceHash guard: recompute the cache row's search-input hash over the
	// book's CURRENT fields and refuse if it drifted since the write. A missing
	// store or book is anomalous at apply time — fail closed (skip + log).
	store := r.books
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	book, err := store.GetBookByID(bookID)
	if err != nil {
		return fmt.Errorf("get book %s for cache-identity check: %w", bookID, err)
	}
	if book == nil {
		return fmt.Errorf("book %s not found for cache-identity check", bookID)
	}
	var cand metafetch.MetadataCandidate
	if err := json.Unmarshal(entry.Candidates[transcriptionCandidateSlot(entry, gatedTitle)], &cand); err != nil {
		return fmt.Errorf("decode cached candidate for book %s: %w", bookID, err)
	}
	if verr := transcriptionCacheIdentity(r.svc, r.books, entry, book, cand); verr != nil {
		slog.Warn("apply-transcription-candidate: cache identity does not match the book",
			"book_id", bookID, "error", verr)
		return verr
	}
	// ASIN guard: the book's cached candidates now survive an ASIN fill or
	// replacement (database candidateSearchIdentityChanged), so a book may
	// carry an ASIN its top candidate contradicts. The bulk-apply gate refuses
	// that pair as asin_conflict; this unattended fill-only path must too, or
	// it would write another record's title and author onto the book.
	// REVIEW-ONLY (owner decision 2026-10-06): an Open Library or Google
	// Books candidate is applied by hand from the review page only.
	if applygate.ReviewOnlySource(&cand) {
		return fmt.Errorf("%w: book %s: %s candidate", errTranscriptionReviewOnly, bookID, cand.Source)
	}
	// OWNER-REJECTED: re-checked here against the row as it is now, not
	// trusted from the search half -- the row may have changed between them.
	if why, rerr := transcriptionOwnerRejected(r.books, bookID, &cand); rerr != nil {
		return rerr
	} else if why != "" {
		return fmt.Errorf("%w: book %s: %s", errTranscriptionOwnerRejected, bookID, why)
	}
	if conflict := transcriptionASINConflict(book, cand); conflict != "" {
		transcriptionApplyLog.Warn("apply-transcription-candidate: candidate ASIN conflicts with the book's: book_id=%s detail=%s",
			logger.SanitizeLogValue(bookID), logger.SanitizeLogValue(conflict))
		return fmt.Errorf("%w: book %s: %s", errTranscriptionASINConflict, bookID, conflict)
	}

	titleMismatch := util.NormalizeTitle(cand.Title) != util.NormalizeTitle(gatedTitle)
	authorMismatch := false
	if len(gatedAuthor) > 3 {
		gl := strings.ToLower(gatedAuthor)
		cl := strings.ToLower(cand.Author)
		authorMismatch = !strings.Contains(cl, gl) && !strings.Contains(gl, cl)
	}
	if titleMismatch || authorMismatch {
		slog.Warn("apply-transcription-candidate: cache changed since gating",
			"book_id", bookID, "gated_title", gatedTitle, "cache_title", cand.Title,
			"gated_author", gatedAuthor, "cache_author", cand.Author)
		return fmt.Errorf("cached candidate for book %s changed since gating (want %q/%q, got %q/%q)",
			bookID, gatedTitle, gatedAuthor, cand.Title, cand.Author)
	}

	// OWNER-MANUAL-ONLY (owner rule, standing): Doctor Who / Big Finish /
	// Torchwood are never written by a bulk apply, and this op is one. The
	// op runs the same check before it counts a book eligible; this re-runs
	// it on the book and cache row as they are at the write: the series row,
	// every book_file path, the transcribed title the candidate was matched
	// by, and the full candidate. A store read fault refuses as well (fail
	// closed).
	transcribed := ""
	if book.TranscribedTitle != nil {
		transcribed = *book.TranscribedTitle
	}
	guard := applygate.BulkManualOnlyGuard(applygate.ManualOnlyReaders{Files: r.books, Series: r.books, Authors: r.books, Tags: r.books}, book, transcribed)
	if reason, detail := applygate.ManualOnlyDetail(book, &cand,
		applygate.TranscribedSearch{Query: transcribed}, guard); reason != "" {
		return fmt.Errorf("book %s: %w: %s: %s", bookID, maintenanceplugin.ErrTranscriptionOwnerManualOnly, reason, detail)
	}

	// 🔴 APPLY ONLY WHAT WAS GATED. This used to pass nil, which means "no
	// allowlist" — so the ENTIRE candidate landed: narrator, series,
	// series_position, year, publisher, ISBN, description, language and
	// cover_url, none of which any gate above ever looked at.
	//
	// The three gates in runAutoMatchTranscribed and the two TOCTOU re-checks
	// here all reason about exactly two fields: title and author. Writing eight
	// more on the strength of those two checks is an unreviewed write, and this
	// repo has already shipped write-back bugs that wiped Author/Series.
	//
	// Widening this is a deliberate decision, not a default — add a field here
	// only once something actually gates on it.
	//
	// No RenamePreflight here, and deliberately so: no rename follows this
	// write. ApplyMetadataCandidate writes the database only; the file sequel
	// (FinishApplyFileWork: cover download, rename, tags) is queued by the
	// caller, and neither this method nor its only caller
	// (maintenance.auto-match-transcribed) queues one. The preflight predicts
	// whether the post-apply rename fails, so it has nothing to guard here.
	// Note it is NOT the two-field allowlist that makes this safe: title and
	// author are exactly the fields that move the rename target. If file work
	// is ever queued after this apply, add
	// RenamePreflight(bookID, cand, transcriptionApplyFields) before this call,
	// gated the way that file work is.
	//
	// FILL-ONLY (owner ruling 2026-09-14): this op may fill an empty title or
	// author, never replace a filled one. FillOnly alone does not do that:
	// StripFilledFields strips descriptive fields and leaves title and author
	// (identity fields) alone, so each filled one is dropped from the
	// allowlist here, against the book as re-read above.
	//
	// A match with nothing left to fill returns ErrTranscriptionNothingToFill
	// and writes nothing; the op logs it and skips the book. That covers both
	// fields already filled (checked here) and a remaining field the apply
	// cannot change: the candidate has no value for it, or it is locked
	// (RefuseEmptyWrite, checked inside the apply after the lock strip).
	//
	// A partial fill (only the author, under a kept title) writes that field
	// and does NOT mark the book matched/audio_confirmed or stamp
	// MetadataSource/MetadataSourceHash unless the kept title is the
	// candidate's (ApplyMetadataCandidateWithOptions). So in every case where
	// the book does not end up holding the candidate's title, it keeps
	// MetadataReviewStatus nil and stays in the ordinary review lane. There is
	// no separate queue for it.
	fields := fillableTranscriptionFields(book)
	if len(fields) == 0 {
		return fmt.Errorf("book %s: %w", bookID, maintenanceplugin.ErrTranscriptionNothingToFill)
	}
	// LIVE RUNTIME GATE: this op's match is a transcription agreement, which
	// alone no longer confirms a book (a CD-sized fragment of a long book
	// carries the same intro). Re-checked against the files as they are now.
	if chk := transcriptionRuntimeUnverified(r.books, book, &cand); chk != nil {
		return fmt.Errorf("%w: book %s: %s: %s", maintenanceplugin.ErrTranscriptionRuntimeUnverified, bookID, chk.Verdict, chk.Detail)
	}

	_, err = r.svc.ApplyMetadataCandidateWithOptions(bookID, cand, fields,
		metafetch.ApplyOptions{FillOnly: true, RefuseEmptyWrite: true})
	if errors.Is(err, metafetch.ErrNothingToApply) {
		return fmt.Errorf("book %s: %w", bookID, maintenanceplugin.ErrTranscriptionNothingToFill)
	}
	if errors.Is(err, metafetch.ErrOwnerRejectedNotApplied) {
		// Rejected after the check above: the apply's own re-read under the
		// book's write stripe refused it, nothing written.
		return fmt.Errorf("%w: book %s: %v", errTranscriptionOwnerRejected, bookID, err)
	}
	return err
}

// transcriptionCacheIdentity is the bulk-apply planner's cache-identity leg
// (planCachedApply) for ApplyTranscriptionCandidate: nil when the row was
// fetched for the book as it is now, else the ErrStaleMetadataCache error.
//
// It is the planner's check, not a copy of it: ValidateCachedIdentityForBook
// with the book's live authors (database.LiveBookAuthorNames; a read failure
// refuses), then, for a stale row, the transcription lift the certainty gate
// applies (cachedTranscribedSearch proves the row differs from the book only
// in its transcribed query, applygate.TranscribedIdentityLifts that the
// candidate matches that transcription and nothing contradicts it).
func transcriptionCacheIdentity(svc cachedApplyService, books bookReader, entry *metafetch.MetadataCandidateCache, book *database.Book, cand metafetch.MetadataCandidate) error {
	// A row marked stale, or fetched for an ASIN the book no longer carries
	// (for a candidate without the new one), is refused first: the planner adds it to the
	// identity leg and no transcription lifts it (planCachedApply).
	if idStaleErr := metafetch.CandidateIdentityStale(entry, book, &cand); idStaleErr != nil {
		return idStaleErr
	}
	live, err := database.LiveBookAuthorNames(books, book)
	if err != nil {
		return fmt.Errorf("read live authors of %s for the cache-identity check: %w", book.ID, err)
	}
	idErr := svc.ValidateCachedIdentityForBook(entry, book, live)
	if idErr == nil {
		return nil
	}
	ts := cachedTranscribedSearch(svc, books, entry, book, live, idErr)
	if applygate.TranscribedIdentityLifts(book, applygate.Authors(live), &cand, ts) {
		return nil
	}
	return idErr
}

// fillableTranscriptionFields is transcriptionApplyFields minus every field
// the book already holds, in the same order. Author counts as filled when
// the book carries an author ID or a named author.
func fillableTranscriptionFields(book *database.Book) []string {
	out := make([]string, 0, len(transcriptionApplyFields))
	for _, f := range transcriptionApplyFields {
		switch f {
		case "title":
			if strings.TrimSpace(book.Title) != "" {
				continue
			}
		case "author":
			if book.AuthorID != nil || (book.Author != nil && strings.TrimSpace(book.Author.Name) != "") {
				continue
			}
		}
		out = append(out, f)
	}
	return out
}

// transcriptionApplyFields is the allowlist for auto-applied transcription
// matches. It must stay in lockstep with what runAutoMatchTranscribed gates on
// (normalized exact title equality + author containment).
var transcriptionApplyFields = []string{"title", "author"}

// WaitForOp implements maintenance.ServerDeps. It follows the operation with
// childop.Follow (a read every 5 seconds) until it reaches a terminal state or
// ctx is canceled, and passes every observation worth relaying as progress to
// onObserve, so the waiting parent can feed its own watchdog from the child.
// Only `completed` returns nil; failed, canceled and interrupted_* are errors.
func (s *Server) WaitForOp(ctx context.Context, opID string, onObserve func(childop.Observation)) error {
	store := s.Ops()
	if store == nil {
		return fmt.Errorf("database not initialized")
	}
	row, err := childop.Follow(ctx, store, opID, childop.Options{
		Paused:    opsregistry.OperationsPaused,
		OnObserve: onObserve,
	})
	if err != nil {
		return err
	}
	switch row.Status {
	case "completed":
		return nil
	case "failed":
		return fmt.Errorf("child operation %s failed", opID)
	case "canceled":
		return fmt.Errorf("child operation %s was canceled", opID)
	default:
		return fmt.Errorf("child operation %s was interrupted (%s)", opID, row.Status)
	}
}

// MergeBooks implements maintenance.BookMerger. It routes through the same
// merge.Service the UI merge and dedup paths use (soft-delete losers, reassign
// external IDs, clean up iTunes ITL entries, one version group), built from the
// full store so every capability method resolves. Returns the loser count. A
// sibling move's undo pointer is journaled under opID, the calling op.
func (s *Server) MergeBooks(opID string, bookIDs []string, primaryID string) (int, error) {
	res, err := merge.NewService(s.storeForWiring()).MergeBooksWithOptions(bookIDs, primaryID, merge.MergeOptions{OperationID: opID})
	if err != nil {
		return 0, err
	}
	// SoftDeleted, not MergedCount: BookMerger is documented to return the number
	// of LOSER records soft-deleted, and MergedCount counts the primary too.
	return res.SoftDeleted, nil
}

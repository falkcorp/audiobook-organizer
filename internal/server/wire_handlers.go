// file: internal/server/wire_handlers.go
// guid: f7a8b9c0-d1e2-3456-7890-abcdef012345

package server

import (
	"context"
	"fmt"

	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	dedupengine "github.com/falkcorp/audiobook-organizer/internal/dedup"
	itunesservice "github.com/falkcorp/audiobook-organizer/internal/itunes/service"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	maintenanceplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	admindebug "github.com/falkcorp/audiobook-organizer/internal/server/handlers/admindebug"
	aibackendshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/aibackends"
	audiobookshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/audiobooks"
	chaptershandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/chapters"
	deduphandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/dedup"
	duplicates "github.com/falkcorp/audiobook-organizer/internal/server/handlers/duplicates"
	entities "github.com/falkcorp/audiobook-organizer/internal/server/handlers/entities"
	metadatahandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/metadata"
	operations "github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	reviewhandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/review"
	system "github.com/falkcorp/audiobook-organizer/internal/server/handlers/system"
	toolshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/tools"
	"github.com/falkcorp/audiobook-organizer/internal/sweep"
	"github.com/falkcorp/audiobook-organizer/internal/undo"
	"github.com/falkcorp/audiobook-organizer/internal/usermerge"
	"github.com/gin-gonic/gin"
)

// wireHandlers instantiates handler structs and registers their routes.
// Called from Start() after the protected group is created.
// Route registration is delegated to per-domain wire*Routes methods.
func (s *Server) wireHandlers(api *gin.RouterGroup, authMiddleware gin.HandlerFunc, protected *gin.RouterGroup, oauthH *handlers.OAuthHandler) {
	authH := handlers.NewAuthHandler(s.storeForWiring(), config.AppConfig.EnableAuth)
	// The login throttle charges the tunnel visitor, not the connector.
	authH.SetThrottleKeyFunc(loginThrottleKey)
	// ...and shares its counters with the Audiobookshelf-compatible /login.
	authH.SetThrottle(s.loginThrottle())
	apiKeyH := handlers.NewAPIKeyHandler(s.storeForWiring())

	// Built before the auth routes: the public invite lookup is one of them.
	userH := handlers.NewUserHandler(s.storeForWiring())
	userH.SetAuthEnabled(config.AppConfig.EnableAuth)
	userH.SetInviteDelivery(s.inviteDelivery())
	userH.SetGuestAccessRevoker(s.revokeGuestAccess)
	// Typed-nil guards: a nil *Service or *Registry stored in an interface is
	// non-nil, and the merge routes answer 503 only for a nil interface.
	if um := s.UserMerge(); um != nil && s.opRegistry != nil {
		userH.SetUserMerge(um, s.opRegistry, usermerge.DefaultGrants)
	}
	authH.SetGuestAccessRevoker(s.revokeGuestAccess)
	// Per-guest service token: revoked on deactivation, not on an email change.
	userH.SetGuestTokenRevoker(s.RevokeGuestKeyForAccount)

	s.wireAuthRoutes(api, authMiddleware, authH, apiKeyH, oauthH, userH)

	// ── Build split-book candidate store ─────────────────────────────────────
	var splitBookCands handlers.SplitBookCandidateStore
	if s.embeddingStore != nil {
		if db := s.embeddingStore.PebbleDB(); db != nil {
			splitBookCands = dedupengine.NewSplitBookStore(db)
		}
	}

	// ── Instantiate Phase 2 handlers ─────────────────────────────────────────
	cacheH := handlers.NewCacheHandler(s.metricsStore, s.storeForWiring(), s.metricsGatherer())
	// Typed-nil guard as for compactEnqueuer below: a nil *Registry boxed into
	// the interface would pass the handler's nil check and then panic.
	// The trash purge's activity row carries every user's progress summary;
	// only a caller who may manage users reads it.
	activityOpts := []handlers.ActivityHandlerOption{handlers.WithActivityOthersUserData(s.othersUserDataAccess())}
	if s.opRegistry != nil {
		activityOpts = append(activityOpts, handlers.WithActivityOpDefs(s.opRegistry))
	}
	// The same Repairs access check the operations routes use (one instance per
	// server): the activity of a Repairs operation is its fixer's data too.
	// Both records an operation has (operations_v2 row, v3 run) are read, so a
	// missing half cannot make a Repairs operation look like an unknown one.
	var activityRuns handlers.ActivityRunReader
	if runs, ok := database.AsCapability[handlers.ActivityRunReader](s.storeForWiring()); ok {
		activityRuns = runs
	}
	activityOpts = append(activityOpts, handlers.WithActivityRepairsAccess(s.repairsOpAccess(), s.storeForWiring(), activityRuns))
	// Under the tasks flip a run is core's: its Activity Log mirror entries carry
	// a run id neither record holds, so core's view rule judges it.
	if core := s.operationsCoreRuns(); core != nil {
		activityOpts = append(activityOpts, handlers.WithActivityCoreRuns(core))
	}
	activityH := handlers.NewActivityHandler(s.activityService, s.storeForWiring(), activityOpts...)
	// Typed-nil guard, as for mcFileIOPool below: s.opRegistry is a concrete
	// pointer and a nil one boxed into the interface would pass the handler's
	// nil check and then panic.
	var compactEnqueuer handlers.CompactionEnqueuer
	if s.opRegistry != nil {
		compactEnqueuer = s.opRegistry
	}
	// The 409 for a compaction already queued or running reads the def's active
	// runs: core's under the tasks flip (activeOpsLister).
	activityCompactH := handlers.NewActivityCompactHandler(compactEnqueuer, s.activeOpsLister(maintenanceplugin.CompactActivityLogDefID))
	readingH := handlers.NewReadingHandler(s.storeForWiring())
	splitBookH := handlers.NewSplitBookHandler(s.opRegistry, splitBookCands, s.storeForWiring())
	// The metadata-cache handler needs the SAME file-I/O pool the single-book
	// apply path uses (see wiring of metadatahandler below) — without it,
	// applying from the Metadata Review screen updates only the database and
	// never writes tags or cover art into the audio files.
	//
	// Guard against typed-nil boxing: s.fileIOPool is a concrete pointer, so
	// assigning it directly would produce a non-nil interface wrapping a nil
	// pointer and the handler's `pool != nil` check would pass, then panic.
	var mcFileIOPool handlers.FileIOPool
	if s.fileIOPool != nil {
		mcFileIOPool = s.fileIOPool
	}
	// The slow-request WARN's "is a library.scan queued/running" attribute is
	// injected as a closure over the real store rather than by widening
	// MetadataCacheBookStore. Guard the nil interface here: a method value on a
	// nil database.Store would panic at evaluation. A nil func omits the
	// attribute.
	var mcScanActive func() bool
	if l := s.activeOpsLister("library.scan"); l != nil {
		mcScanActive = func() bool { return handlers.LibraryScanActive(l.ListActiveOperationsV2) }
	}
	metaCacheH := handlers.NewMetadataCacheHandler(s.storeForWiring(), s.metadataFetchService, mcFileIOPool, s.opRegistry, mcScanActive)
	if s.outcomeLedger != nil {
		metaCacheH.SetOutcomes(s.outcomeLedger)
	}
	metaCacheH.SetPermissionHolds(handlers.PermissionHolds(s.permHolds()))
	// Kept for the startup warmer (warmMetadataReviewSnapshot). Its background
	// snapshot rebuilds run in bgWG under bgCtx, so Stop() waits for one
	// instead of closing the store under it.
	s.metadataCacheH = metaCacheH
	metaCacheH.SetBackgroundRunner(s.bgCtx, func(fn func()) bool {
		// Refusing (false) fails the build cleanly; the cache never waits on
		// a goroutine that was not started.
		if s.bgCtx != nil && s.bgCtx.Err() != nil {
			return false
		}
		s.bgWG.Go("metadata-review-rebuild", fn)
		return true
	})
	organizeH := s.newOrganizeHandler()
	// One reading of the library root and the auto_organize setting for both
	// import endpoints. The setting is read per request, not captured here: see
	// FilesystemHandler.autoOrganize.
	libraryRoot := libroot.Dir()
	autoOrganize := func() bool { return config.Snapshot().AutoOrganize }
	// Both import routes require scan.trigger; an explicit organize:true also
	// needs library.organize, asked of the caller through the server's own
	// permission semantics (auth disabled, first-run bypass).
	organizeHolds := handlers.PermissionHolds(s.permHolds())
	filesystemH := handlers.NewFilesystemHandler(
		s.storeForWiring(),
		s.importService,
		s.opRegistry,
		s.booksEvents(),
		libraryRoot,
		autoOrganize,
		organizeHolds,
		// Lazy: s.configActor is set with the system handler below. Import
		// paths are books' import roots in core.library.roots (R19), written
		// as the request's user with the settings routes' own Actor.
		func(c *gin.Context) config.Actor { return s.configActor(c) },
	)
	importFolderH := handlers.NewImportFolderHandler(s.importService, s.booksEvents(), s.opRegistry, libraryRoot, autoOrganize, organizeHolds)
	playlistH := handlers.NewPlaylistHandler(s.storeForWiring(), s.SearchIndex)
	// One shared handler for the routes and the scheduled refresh; see collectionHandler.
	collectionH := s.collectionHandler()
	pluginsH := handlers.NewPluginsHandler(s.pluginRegistry, nil) // TODO(F7-09 stage 4): R9 deletes /api/v1/plugins
	versionsH := handlers.NewVersionsHandler(s.storeForWiring())

	// Entities domain handler (authors/series/narrators/works). Guard typed-nil
	// boxing for each interface-typed dep so the handler's nil checks (and the
	// concrete pointers' own nil semantics) are preserved. workService and
	// authorSeriesService are concrete *struct pointers on Server that are
	// always constructed in NewServer, but the guards keep parity with the
	// established wiring pattern and are harmless.
	var entWorkSvc entities.WorkService
	if s.workService != nil {
		entWorkSvc = s.workService
	}
	var entAuthorSeriesSvc entities.AuthorSeriesService
	if s.authorSeriesService != nil {
		entAuthorSeriesSvc = s.authorSeriesService
	}
	var entOpReg entities.OperationsRegistry
	if s.opRegistry != nil {
		entOpReg = s.opRegistry
	}
	// enrichBooks mirrors the original getAuthorBooks/getSeriesBooks loop: one
	// batch fetch, then per-book enrichment in order. Returns a non-nil slice so
	// the JSON "items" field is [] (never null) for an empty book list.
	enrichBooks := func(books []database.Book) []any {
		bookIDs := make([]string, len(books))
		for i, b := range books {
			bookIDs[i] = b.ID
		}
		bookAuthorsMap, authorsByID, bookNarratorsMap, narratorsByID := s.batchFetchBookAuthorsAndNarrators(bookIDs)
		out := make([]any, len(books))
		for i := range books {
			out[i] = s.enrichBookForResponse(&books[i], bookAuthorsMap, authorsByID, bookNarratorsMap, narratorsByID)
		}
		return out
	}
	entitiesH := entities.New(
		s.storeForWiring(),
		entWorkSvc,
		entAuthorSeriesSvc,
		entOpReg,
		s.authorsCache,
		s.seriesCache,
		s.dedupCache,
		enrichBooks,
	)

	// Guard typed-nil boxing of the operations registry and event hub. Both are
	// concrete pointers on Server (*opsregistry.Registry / *opsregistry.EventHub)
	// that can legitimately be nil (e.g. container without an opregistry entry;
	// see server_queue_test.go). Boxing a nil pointer into an interface yields a
	// non-nil interface, which would defeat the handlers' `h.registry == nil` /
	// `h.hub == nil` guards (they mirror the old `s.opRegistry == nil` checks on
	// the concrete pointers) and panic instead of returning a clean 500/503.
	var opReg handlers.OperationsRegistry
	if s.opRegistry != nil {
		opReg = s.opRegistry
	}
	var opEventHub handlers.OperationsEventHub
	if s.opHub != nil {
		opEventHub = s.opHub
	}

	// Resolve the opsV2 store from the composite store (nil if unsupported).
	opsV2 := database.GetOpsV2(s.Ops())

	// AI-scan cancellation for DELETE /operations/v2/:id. Same typed-nil boxing
	// guard as the operations-domain wiring below, and for the same reason: a nil
	// *aiscan.PipelineManager assigned straight into the interface produces a
	// NON-nil interface, which would sail past the handler's own nil check and
	// panic on use.
	var v2Pipeline handlers.ScanCanceler
	if s.pipelineManager != nil {
		v2Pipeline = s.pipelineManager
	}
	var v2ScanStore handlers.AIScanLister
	if s.aiScanStore != nil {
		v2ScanStore = s.aiScanStore
	}
	// enforcePerms mirrors s.perm(): when auth is disabled there is no permission
	// set on the request context, so enforcing would 403 every trigger.
	repairsOps := s.repairsOpAccess() // the one shared instance (see repairsOpAccess)
	opsV2H := handlers.NewOperationsV2Handler(opsV2, opReg, opEventHub,
		config.AppConfig.EnableAuth,
		handlers.WithAIScanCancellation(v2Pipeline, v2ScanStore),
		handlers.WithRepairsOpAccess(repairsOps))

	// Operations domain handler (scan/organize/optimize/transcode triggers,
	// operation status/logs/result/changes/revert, stale-op management, DB
	// optimize, tasks, maintenance window). Guard typed-nil boxing for each
	// interface-typed concrete-pointer dep: s.opRegistry (*opsregistry.Registry),
	// s.pipelineManager (*aiscan.PipelineManager) and s.aiScanStore
	// (*database.AIScanStore) can all legitimately be nil; boxing a nil concrete
	// pointer into the interface would yield a non-nil interface and defeat the
	// handler's in-method nil guards (which mirror the old `s.opRegistry == nil` /
	// `s.pipelineManager != nil && s.aiScanStore != nil` checks). opRegistry,
	// pipelineManager and aiScanStore are all wired before setupRoutes
	// (wireServerFromContainer) and aiScanStore is only re-nilled during
	// shutdown, so snapshotting them here is safe. s.scheduler is the exception:
	// it is assigned in afterListen AFTER this runs (atomically), so it is passed as a lazy
	// provider closure (below) instead of a snapshot.
	var opsOpReg operations.OperationsRegistry
	if s.opRegistry != nil {
		opsOpReg = s.opRegistry
	}
	var opsPipeline operations.ScanCanceler
	if s.pipelineManager != nil {
		opsPipeline = s.pipelineManager
	}
	var opsScanStore operations.AIScanLister
	if s.aiScanStore != nil {
		opsScanStore = s.aiScanStore
	}
	// collectStale stays in package server (also called from server_lifecycle.go).
	// preflightUndo / revert wrap server-private re-export helpers that consume a
	// full database.Store opaquely; the controller closes over s.Ops().
	operationsH := operations.New(
		s.storeForWiring(),
		opsOpReg,
		// Lazy scheduler provider: s.scheduler is assigned in Start() (after this
		// wire-time runs), so resolve it at request time. Guard inside the
		// closure so a nil *scheduler.TaskScheduler is not boxed into a non-nil
		// interface (which would defeat the handler's nil check).
		s.operationsSchedulerProvider(),
		opsPipeline,
		opsScanStore,
		s.collectStaleOperations,
		// repairPhantomLive: the v2 half of Clear Stale. s.Ops() is the v2-capable
		// store; the handler holds only the v1 OperationsStore.
		func() (int, error) {
			return s.Ops().RepairOpsV2MissingCompletedAt()
		},
		func(changes []*database.OperationChange) (*undo.UndoConflictReport, error) {
			return undo.PreflightUndoConflictsFromChanges(s.storeForWiring(), changes)
		},
		// revertOperation also drops the series caches when a series_rename
		// row was restored (series_rename_ops.go).
		s.revertOperation,
	).WithRepairsOpAccess(repairsOps).
		// Under the tasks flip an id with no v2 row may be a core run id
		// (core_repairs_lane.go).
		WithCoreRuns(s.operationsCoreRuns()).
		// A revert runs under the write-set its operation declares, so it never
		// runs beside another writer of the same tables (pinned by
		// TestWireHandlers_RevertWriteGateIsInstalled). Guarded like opsOpReg: a
		// nil *Registry must not become a non-nil interface.
		WithRevertWriteGate(s.revertWriteGate()).
		// Under the tasks flip a revert runs as a core run of
		// books.operations.revert instead (operation_revert_on_core.go): the
		// registry's gate sees no core writer.
		WithRevertRunner(s.operationsRevertRunner()).
		// The tombstone sweep unlinks a file only with the book purge's own checks.
		// Resolved per request: s.audiobookService is set from the container, and
		// the closure must not box a nil *AudiobookService into the interface
		// (it would pass the sweep's nil-guard test and panic in Check).
		WithTombstoneSweepGuard(func() sweep.FileGuard {
			if s.audiobookService == nil {
				return nil
			}
			return s.audiobookService.TombstoneSweepGuard()
		})
	// getSystemLogs (system handler) delegates its operation_id branch to
	// operationsH.OperationLogsByID; stash it on the Server for that call.
	s.operationsHandler = operationsH

	// Task-scheduler and maintenance-window handler (TODO.md scheduler-config
	// item, split out of operationsH). Same lazy scheduler-provider shape as
	// above -- a separate closure literal because handlers.Scheduler and
	// operations.Scheduler are distinct (structurally identical) types, so a
	// func() operations.Scheduler value cannot be passed where
	// func() handlers.Scheduler is expected.
	schedulerH := handlers.NewSchedulerHandler(s.handlersSchedulerProvider())

	// System domain handler (health/status/announcements/storage/logs/
	// activity-log/config/SSE events/backups/dashboard/
	// blocked-hashes/user-preferences/policy-tags/quick-queries). Guard typed-nil
	// boxing for each interface-typed concrete-pointer dep so the handler's
	// in-method nil guards (which mirror the old `s.X == nil` / `s.X != nil`
	// checks on the concrete pointers) are preserved: boxing a nil concrete
	// pointer into an interface yields a non-nil interface and would defeat them.
	// s.systemService is a concrete *struct pointer always
	// constructed in NewServer, but the guards keep parity with the established
	// pattern and are harmless. s.pluginRegistry can legitimately be nil
	// (HealthCheckAll skipped). s.hub is passed as a LAZY provider closure (not a
	// snapshot): handleEvents read s.hub at request time, and a test nils s.hub
	// AFTER wiring to drive the SSE 503 guard — snapshotting it here would capture
	// a live hub and invoke HandleSSE instead of 503 (mirrors the operations
	// getScheduler seam). OperationLogsProvider is backed by
	// the v2 handler (see below). The store is passed as a LAZY
	// provider closure (not a snapshot): the original handlers read s.Ops() at
	// request time, and a router-integration test swaps server.store post-wire to
	// inject a mock — snapshotting would miss it. s.Ops() returns the
	// database.Store interface, so a nil store stays a nil interface.
	var sysSvc system.SystemService
	if s.systemService != nil {
		sysSvc = s.systemService
	}
	var sysPlugins system.PluginHealthChecker
	if s.pluginRegistry != nil {
		sysPlugins = s.pluginRegistry
	}
	// OperationLogsProvider is served by the V2 handler, not the legacy one. The
	// legacy GetOperationLogs fell back to the `operations` table when v2 had no
	// row, and that table never moves rows out of `pending` — 183 of 200 rows read
	// as pending against production on 2026-08-16. Diagnostics reading stale
	// "pending" for a finished op is exactly the kind of confidently-wrong answer
	// this migration exists to remove.
	var sysOpLogs system.OperationLogsProvider = opsV2H
	systemH := system.New(
		// Lazy store provider: resolve s.Ops() at request time (late binding, as
		// the original handlers did). A test swaps server.store post-wire, so a
		// snapshot would miss it. s.Ops() returns the database.Store interface,
		// so a nil store stays a nil interface and the handler's store==nil guards
		// hold.
		func() system.SystemStore { return s.storeForWiring() },
		sysSvc,
		sysPlugins,
		sysOpLogs,
		getDiskStats,
		func() string { return appVersion },
		s.filterReviewedAuthorGroups,
		// Lazy: the startup runner is stored in Start, after wiring.
		s.startupDegradedSource,
	).WithRepairsOpAccess(s.repairsOpAccess()).
		// Under the tasks flip the recent-operations panels add core's runs.
		WithCoreRecentRuns(s.coreRecentRunsHook()).
		// Lazy: books installs the provider after wiring (SetPostureTokens).
		WithPostureTokens(s.currentPostureTokens).
		// Lazy: books installs the App registry's reader after wiring
		// (SetHealthSnapshot); /health answers from it (05-health §5H.3.3).
		WithHealthSnapshot(s.currentHealthSnapshot).
		// Lazy: books installs its atom table after wiring (SetConfigAtoms).
		WithConfigAtoms(s.configAtomsFor).
		WithConfigFirstRun(s.configFirstRun)
	s.systemHandler = systemH
	s.configActor = systemH.ConfigActor

	// Dedup domain handler (candidate / cluster / series listing, merge /
	// dismiss / remove, bulk merge, stats, CSV/JSON export, the dedup / embed /
	// acoustid / book-signature scan triggers, and per-segment acoustid compare).
	// Guard typed-nil boxing for each interface-typed concrete-pointer dep so the
	// handler's in-method nil guards (mirroring the old `s.opRegistry == nil` /
	// `s.mergeService == nil` checks) hold: boxing a nil concrete pointer into an
	// interface yields a non-nil interface and would defeat them. s.opRegistry,
	// s.mergeService and s.dedupEngine are all wired before setupRoutes
	// (wireServerFromContainer) and never swapped post-wire, so snapshotting them
	// here is safe. The store and the embedding store are passed as LAZY provider
	// closures (not snapshots): the original handlers read s.Ops() / s.embeddingStore
	// at request time, and a router-integration test swaps server.store post-wire to
	// inject a mock — snapshotting would miss it. s.Ops() returns the
	// database.Store interface (a nil store stays a nil interface); s.embeddingStore
	// is a concrete *database.EmbeddingStore (a nil pointer stays nil, no boxing).
	// booksEvents() is books' publisher seam; markDuplicatesFlaggedDirty is
	// injected as a func because the *Server method stays in package server.
	var dedupOpReg deduphandler.OperationsRegistry
	if s.opRegistry != nil {
		dedupOpReg = s.opRegistry
	}
	var dedupMergeSvc deduphandler.MergeService
	if s.mergeService != nil {
		dedupMergeSvc = s.mergeService
	}
	var dedupEng deduphandler.DedupEngine
	if s.dedupEngine != nil {
		dedupEng = s.dedupEngine
	}
	// storeForWiring, not Ops(): DedupStore now carries the two reads of the
	// include_books iTunes flag (GetBookFilesForIDsCore, GetExternalIDsForBook),
	// which internal/server itself never calls, and a callee that declares its
	// own narrow interface is exactly what that accessor is for.
	dedupStore := s.storeForWiring()
	// The bulk-apply cap, read at request time; shared by the dedup and review
	// handlers so the setting has one reader here.
	bulkApplyMax := func() int { return config.AppConfig.BulkApplyMaxItems }
	dedupH := deduphandler.New(
		dedupStore,
		dedupStore,
		s.embeddingStore,
		dedupOpReg,
		dedupMergeSvc,
		dedupEng,
		s.booksEvents(),
		s.markDuplicatesFlaggedDirty,
	)
	dedupH.SetBulkApplyMax(bulkApplyMax)

	// Duplicates domain handler (SQL-backed author/series duplicate listing,
	// async link/refresh/dedup/prune triggers, combine and its undo, series
	// prune preview, and dedup-entry metadata validation; 15 handlers).
	// Guard typed-nil boxing for each interface-typed concrete-pointer dep so the
	// handler's in-method nil guards (mirroring the old `s.opRegistry == nil`,
	// `s.metadataFetchService` checks) hold. s.opRegistry and
	// s.metadataFetchService are both wired before
	// setupRoutes and never swapped post-wire, so snapshotting them here is safe.
	// The store is a LAZY provider closure (not a snapshot): the original handlers
	// read s.Ops() at request time and a router-integration test swaps
	// server.store post-wire; s.Ops() returns the database.Store interface so a
	// nil store stays a nil interface. s.dedupCache is the concrete
	// *cache.Cache[gin.H] (the cache exception), passed as-is.
	//
	// The merge service is reached through getMergeService, which reproduces the
	// original nil-fallback (s.mergeService when set, else merge.NewService(s.Ops())).
	// computeSeriesPrunePreview wraps a helper that STAYS in package server
	// (server_title_helpers.go) because it is shared with files that did not
	// move; the closure lets the sub-package call it without importing package
	// server.
	var dupOpReg duplicates.OperationsRegistry
	if s.opRegistry != nil {
		dupOpReg = s.opRegistry
	}
	var dupMetadataSvc duplicates.MetadataFetchService
	if s.metadataFetchService != nil {
		dupMetadataSvc = s.metadataFetchService
	}
	duplicatesH := duplicates.New(
		s.Ops(),
		s.dedupCache,
		dupOpReg,
		dupMetadataSvc,
		func() duplicates.MergeService {
			if s.mergeService != nil {
				return s.mergeService
			}
			return merge.NewService(s.storeForWiring())
		},
		func() (any, error) {
			store := s.storeForWiring()
			if store == nil {
				return nil, nil
			}
			return computeSeriesPrunePreview(store)
		},
	).WithOthersUserDataAccess(s.othersUserDataAccess())

	// iTunes handlers. Guard the service/importer wiring: s.itunesSvc is set
	// from the service registry and may be nil (iTunes disabled / not
	// configured). Boxing a typed-nil *Service into the interface would make
	// the handler's `h.svc == nil` guard read false, so only assign when the
	// concrete service is non-nil.
	var itSvc handlers.ITunesService
	var itImporter handlers.ITunesImporter
	if s.itunesSvc != nil {
		itSvc = s.itunesSvc
		itImporter = s.itunesSvc.Importer
	}
	itunesH := handlers.NewITunesHandler(itSvc, itImporter, opReg, s.storeForWiring()).WithOpAccess(s.repairsOpAccess()).WithCoreRuns(s.coreRunRow)

	// AI handlers. Guard each concrete dependency so a typed-nil pointer is not
	// boxed into the handler's interface fields — that would defeat the
	// `h.scanStore == nil` / `h.pipeline == nil` guards (which mirror the old
	// `s.aiScanStore == nil` checks on the concrete pointers).
	var aiScanStore handlers.AIScanStore
	if s.aiScanStore != nil {
		aiScanStore = s.aiScanStore
	}
	var aiPipeline handlers.AIPipeline
	if s.pipelineManager != nil {
		aiPipeline = s.pipelineManager
	}
	var aiUpdater handlers.AudiobookUpdater
	if s.audiobookUpdateService != nil {
		aiUpdater = s.audiobookUpdateService
	}
	aiH := handlers.NewAIHandler(
		s.Ops(),
		aiScanStore,
		aiPipeline,
		aiUpdater,
		opReg,
		func(b *database.Book) any { return s.enrichBookForResponseSingle(b) },
		s.aiParserOrDisabled(),
		s.testAIConnection(),
	)

	// Diagnostics handlers. Resolve the AI batch parser from the (unexported)
	// batchPoller field — the handler cannot import package server, so the
	// controller reads parser here and passes it in. Guard typed-nil boxing of
	// the diagnostics/merge services so the handler's nil-fallback (lazy
	// construction) fires correctly.
	var diagMergeSvc handlers.MergeService
	if s.mergeService != nil {
		diagMergeSvc = s.mergeService
	}
	diagH := handlers.NewDiagnosticsHandler(
		s.storeForWiring(),
		diagMergeSvc,
		s.embeddingStore,
		s.aiScanStore,
		opReg,
	).WithOpAccess(s.repairsOpAccess()).WithCoreRuns(s.coreRunRow).
		WithAIReady(func() bool { return s.aiLayer() != nil })
	// Runtime flight recorder snapshots (list + download). Guard typed-nil
	// boxing so a Server built without NewServer lists nothing.
	var traceStore handlers.TraceStore
	if s.flight != nil {
		traceStore = s.flight
	}
	tracesH := handlers.NewDiagnosticsTracesHandler(traceStore)

	// Audiobooks domain handler (main library list / CRUD: list, count, facets,
	// soft-delete listing / restore / purge, rescan, cover, get, segments,
	// book-file listing + patch, track-info extract, relocate, segment tags,
	// metadata + path history, field states, undo, external IDs, user tags +
	// detailed tags, alternative titles CRUD, batch tag update, update / delete /
	// batch update / batch operations, changelog, changes; 36 handlers).
	//
	// Guard typed-nil boxing for each interface-typed concrete-pointer dep so the
	// handler's in-method nil guards (mirroring the old `s.audiobookService`/
	// `s.metadataFetchService` checks) hold. All of these are
	// wired before setupRoutes and never swapped post-wire, so snapshotting them
	// here is safe. The store is a LAZY provider closure (not a snapshot): the
	// original handlers read s.Ops() at request time and a router-integration
	// test swaps server.store post-wire; s.Ops() returns the database.Store
	// interface (un-stripped) so the handlers' inline type assertions
	// (Unwrap / ListBooksWithFileErrors / GetAllBookIDsForQuickQuery /
	// GetBookFilesForIDsCore / InvalidateLibraryStats) still resolve against the
	// dynamic type. The caches are concrete (*cache.Cache[T], the cache exception).
	//
	// buildListResponse wraps the relocated *Server.buildAudiobookListResponse
	// (audiobooks_helpers.go), shared with the library list cache warmer.
	// isProtectedPath / enrichBook / getFieldStates / getExternalIDStore wrap
	// helpers / behavior that STAY in package server (and in two cases reference
	// server- or metafetch-private types); the closures let the sub-package call
	// them without importing package server. booksEvents() is books' publisher
	// seam (topics.Publisher).
	var abSvc audiobookshandler.AudiobookService
	if s.audiobookService != nil {
		abSvc = s.audiobookService
	}
	var abUpdater audiobookshandler.AudiobookUpdater
	if s.audiobookUpdateService != nil {
		abUpdater = s.audiobookUpdateService
	}
	var abMetaState audiobookshandler.MetadataStateService
	if s.metadataStateService != nil {
		abMetaState = s.metadataStateService
	}
	var abMetaFetch audiobookshandler.MetadataFetchService
	if s.metadataFetchService != nil {
		abMetaFetch = s.metadataFetchService
	}
	var abBatch audiobookshandler.BatchService
	if s.batchService != nil {
		abBatch = s.batchService
	}
	var abChangelog audiobookshandler.ChangelogService
	if s.changelogService != nil {
		abChangelog = s.changelogService
	}
	audiobooksH := audiobookshandler.New(
		s.storeForWiring(),
		abSvc,
		abUpdater,
		abMetaState,
		abMetaFetch,
		abBatch,
		abChangelog,
		s.listCache,
		s.facetsCache,
		s.authorsCache,
		s.seriesCache,
		s.buildAudiobookListResponse,
		s.buildFacetsResponse,
		s.isProtectedPath,
		func(b *database.Book) any { return s.enrichBookForResponseSingle(b) },
		func(id string) (any, error) { return s.metadataStateService.LoadMetadataState(id) },
		func() audiobookshandler.ExternalIDStore {
			eid := asExternalIDStore(s.Ops())
			if eid == nil {
				return nil
			}
			return eid
		},
		s.booksEvents(),
	)
	// The same check the operations handlers got (repairsOps, above): a
	// Repairs fixer's change-journal rows on a book need its permissions.
	audiobooksH.WithRepairsOpAccess(repairsOps)
	// A batch hard delete needs library.delete, checked after the body is read
	// (same semantics as s.perm: no-op with auth off, first-run bypass).
	audiobooksH.SetPermissionCheck(audiobookshandler.PermissionCheck(s.permCheck()))
	audiobooksH.SetPermissionHolds(audiobookshandler.PermissionHolds(s.permHolds()))
	audiobooksH.SetPurgeEnqueuer(func(ctx context.Context, actorUserID string, params any) (string, error) {
		if s.opRegistry == nil {
			return "", fmt.Errorf("operation registry not initialized")
		}
		var opts []opsregistry.EnqueueOption
		if actorUserID != "" {
			opts = append(opts, opsregistry.WithActor(actorUserID))
		}
		return s.opRegistry.EnqueueOp(ctx, purgeSoftDeletedOpID, params, opts...)
	})
	// A force-rescan flags a book only where a scan would walk its folder
	// (scanner.ScanService.DirtyFolderInScope). s.scanService is read at call
	// time: it is assigned after the handlers are wired.
	audiobooksH.SetDirtyFolderScope(func(dir string) (bool, error) {
		if s.scanService == nil {
			return false, fmt.Errorf("scan service not initialized")
		}
		return s.scanService.DirtyFolderInScope(dir)
	})
	audiobooksH.SetSearchResultCached(func(search string, authorID, seriesID *int, f audiobookspkg.ListFilters) bool {
		return s.audiobookService != nil && s.audiobookService.SearchIsCached(search, authorID, seriesID, f)
	})

	// ── Metadata domain (handlers/metadata) ──────────────────────────────────
	// The 18 metadata HTTP handlers (batch-update / validate / export / import,
	// external search, per-book fetch / search / apply / mark-no-match / revert,
	// metadata-rejections, cow-versions(+prune), write-back, bulk
	// write-back enqueue, batch write-back enqueue, fields, rating PATCH).
	// "write-back" here is the audio-tag write-back, not iTunes.
	//
	// metadataFetchService / opRegistry / fileIOPool are wire-time
	// interface snapshots, each typed-nil guarded so the in-method `!= nil` /
	// `== nil` checks hold. enrichBook wraps the server-private
	// enrichBookForResponseSingle (return type private → any).
	// isProtectedPath wraps a helper that STAYS in package server
	// (server_middleware.go); booksEvents() is books' publisher seam.
	var mdMetaFetch metadatahandler.MetadataFetchService
	if s.metadataFetchService != nil {
		mdMetaFetch = s.metadataFetchService
	}
	var mdOpRegistry metadatahandler.OperationsRegistry
	if s.opRegistry != nil {
		mdOpRegistry = s.opRegistry
	}
	var mdFileIOPool metadatahandler.FileIOPool
	if s.fileIOPool != nil {
		mdFileIOPool = s.fileIOPool
	}
	metadataH := metadatahandler.New(
		s.storeForWiring(),
		mdMetaFetch,
		mdOpRegistry,
		mdFileIOPool,
		s.listCache,
		func(b *database.Book) any { return s.enrichBookForResponseSingle(b) },
		s.isProtectedPath,
		s.booksEvents(),
	)
	// A single-book apply the library scan holds past the request's wait
	// bound is handed to metadata.apply-when-scanned (apply_when_scanned_op.go).
	metadataH.SetQueuedApplyEnqueuer(s)
	// The write-back routes require library.edit_metadata; renaming files needs
	// library.organize, asked of the caller through the server's own permission
	// semantics (auth disabled, first-run bypass, core identity).
	metadataH.SetPermissionHolds(metadatahandler.PermissionHolds(s.permHolds()))
	if s.outcomeLedger != nil {
		metadataH.SetOutcomes(s.outcomeLedger)
		metadataH.SetOutcomeReader(s.outcomeLedger)
	}
	s.applyWhenScannedHandler = metadataH

	// Tools lifecycle handler (instantiated here so wireMediaRoutes receives it).
	toolsH := toolshandler.New(s.toolRegistry, &config.AppConfig.Tools, nil)

	// AI backend-mode status/pull-model handler (TASK-11, FE half of TASK-10's
	// AIBackendConfig toggle). Reuses the same ToolRegistry/OllamaDaemon
	// lifecycle as the tools handler above.
	aiBackendsH := aibackendshandler.New(s.toolRegistry, s.ollamaDaemon, aibackendshandler.WithAI(s.ai.Router, s.ai.Registry))

	// Review-queue handler (PR-A1). The store is the wide database.Store, which
	// embeds database.ReviewStore. s.Ops() returns the interface so a nil store
	// stays a nil interface (the handler guards on store == nil). Apply handlers
	// are registered later by producers (Track B2); none exist at A1.
	// The global apply "big switch" (default OFF): when disabled, approving a hold
	// records the decision but never executes its apply handler — everything stays
	// visible in the review pane. Read at approve time so a config change takes effect
	// without re-wiring.
	reviewH := reviewhandler.New(s.storeForWiring(),
		func() bool { return config.AppConfig.ReviewApplyEnabled },
		bulkApplyMax)

	// Register the regroup APPLY handlers (PR-B2) so approving a hold in the review
	// UI performs the real action.
	//
	// 🔴 REGISTERED PER ACTION, NOT PER KIND (owner item 2, 2026-08-06). Approve now
	// dispatches on the action a hold recommends (or a human explicitly chose), so
	// there are exactly two entries — one per thing the system can actually DO —
	// instead of one per classifier Kind. ApplyMultidisc is the combine path
	// (multidisc AND anthology both collapse into one multi-file book: an
	// anthology/collection is a single real book with one ISBN, owner decision
	// 2026-07-26); ApplyVersionGroup links editions without destroying anything.
	// `separate` and `insufficient-evidence` deliberately have no entry — the former
	// is a status transition, the latter is not approvable at all.
	//
	// 🔴 BLAST RADIUS THIS WIDENS, DELIBERATELY. Under Kind-keyed dispatch,
	// `regroup.ambiguous` had no handler and so could never merge anything. Keyed by
	// action, an ambiguous hold that recommends `combine` (24 of them as measured on
	// 2026-08-06) now reaches ApplyMultidisc, which hard-deletes absorbed Book rows.
	// That is intended — the recommendation is evidence-backed where the Kind was
	// only a shape — but it is a real expansion, and it is why the recommendation
	// refuses to say `combine` without a majority of known runtimes. Nothing here
	// runs while review_apply_enabled is off.
	//
	// Guarded on a real store — with a nil store the review handler short-circuits
	// before dispatch, so the closures would never run anyway.
	if s.Ops() != nil {
		mergeSvc := s.mergeService
		if mergeSvc == nil {
			mergeSvc = merge.NewService(s.storeForWiring())
		}
		reviewH.RegisterApplyHandler(itunesservice.ActionCombine,
			maintenanceplugin.ApplyMultidisc(s.storeForWiring(), mergeSvc))
		reviewH.RegisterApplyHandler(itunesservice.ActionVersionGroup,
			maintenanceplugin.ApplyVersionGroup(s.storeForWiring()))
		// duplicate-of merges the folder's debris into a canonical book that lives
		// OUTSIDE the folder. The survivor is named by the dedup track's candidate
		// rows, so this handler needs the embedding store as well; with no embedding
		// store the apply refuses (no nominations) rather than guessing a survivor.
		if embStore := database.NewEmbeddingStoreFromStore(s.storeForWiring()); embStore != nil {
			reviewH.RegisterApplyHandler(itunesservice.ActionDuplicateOf,
				maintenanceplugin.ApplyDuplicateOf(s.storeForWiring(), mergeSvc, embStore))
		}
	}

	// ── Register protected routes via per-domain methods ─────────────────────
	s.wireLibraryRoutes(protected, cacheH, activityH, activityCompactH, splitBookH, filesystemH, importFolderH, organizeH, metaCacheH, readingH, playlistH, collectionH, userH, versionsH)
	s.wireMediaRoutes(protected, itunesH, aiH, diagH, tracesH, toolsH, aiBackendsH, pluginsH)
	s.wireEntitiesRoutes(protected, entitiesH)
	s.wireOperationsRoutes(protected, opsV2H, operationsH, schedulerH)
	s.wireSystemRoutes(protected, systemH)
	s.wireDedupRoutes(protected, dedupH, duplicatesH)
	s.wireReviewRoutes(protected, reviewH)
	s.wireChaptersRoutes(protected, chaptershandler.New(s.storeForWiring()))
	s.wireRepairsRoutes(protected)
	s.wireMasterListRoutes(protected)
	s.wireCatalogRoutes(protected)
	s.wireAudiobooksRoutes(protected, audiobooksH)
	s.wireMetadataRoutes(protected, metadataH)

	// Admin debug API: one-off field fixes of book / book_file rows with a
	// preview, an audit row and an undo. The reads sit behind adminRole (open
	// with authentication off); the writes sit behind the
	// always-authenticated gate, so they answer 401 in that mode
	// (wire_admin_role.go).
	// Typed-nil guard as above: a nil *activity.Service boxed into the
	// interface would pass the handler's nil check (apply refuses with 503
	// when there is no audit log).
	var adminDebugActivity admindebug.ActivityRecorder
	if s.activityService != nil {
		adminDebugActivity = s.activityService
	}
	for _, rt := range admindebug.New(s.storeForWiring(), adminDebugActivity).Register(protected, s.adminRole(), s.adminGate(adminRouteAlwaysAuthenticated)) {
		kind := adminRouteReadOnly
		if rt.Writes {
			kind = adminRouteAlwaysAuthenticated
		}
		s.recordAdminRoute(rt.Method, rt.Path, kind)
	}
}

// newOrganizeHandler builds the single-book organize handler. Preview and
// apply resolve a protected original to its library copy through ONE function
// (organizeLibraryCopyResolver), so the preview shows the row and target the
// apply acts on. A method rather than inline wiring so a test can drive the
// handler exactly as production builds it.
func (s *Server) newOrganizeHandler() *handlers.OrganizeHandler {
	resolveLibraryCopy := s.organizeLibraryCopyResolver()
	organizePreviewSvc := audiobookspkg.NewOrganizePreviewService(s.storeForWiring())
	organizePreviewSvc.ResolveLibraryCopy = resolveLibraryCopy
	// Typed-nil guard, as elsewhere in this file: a nil *organizer.Service
	// boxed into the interface would pass the handler's nil checks.
	var organizeSvc handlers.OrganizeServicer
	if s.organizeService != nil {
		organizeSvc = s.organizeService
	}
	organizeH := handlers.NewOrganizeHandler(
		s.storeForWiring(),
		organizePreviewSvc,
		organizeSvc,
		s.booksEvents(),
	)
	organizeH.SetLibraryCopyResolver(resolveLibraryCopy)
	// An organize the library scan holds past the request's wait bound is
	// handed to library.organize-when-scanned (kind "organize").
	organizeH.SetOrganizeQueuer(s)
	s.queuedOrganizeRunner = organizeH
	return organizeH
}

// organizeLibraryCopyResolver is the resolver the single-book organize preview
// and apply share: metafetch's ExistingLibraryCopyOfFile, which maps a
// protected original to the library copy of its OWN file (never to another
// edition in its version group). It reads s.metadataFetchService at call
// time; nil (metafetch not wired) means every book organizes as itself, as it
// did before the resolver existed.
func (s *Server) organizeLibraryCopyResolver() organizer.LibraryCopyResolver {
	return func(b *database.Book) (*database.Book, bool, *database.Book) {
		if s.metadataFetchService == nil {
			return b, true, nil
		}
		return s.metadataFetchService.ExistingLibraryCopyOfFile(b)
	}
}

// asCollectionMembers resolves the locked collection membership operations from
// the store, or nil when the backend does not implement them. Nil is a supported
// state: the add/remove-books routes then answer 503 instead of the whole
// handler failing to build.
func asCollectionMembers(s any) handlers.CollectionMembers {
	if m, ok := database.AsCapability[handlers.CollectionMembers](s); ok {
		return m
	}
	return nil
}

// collectionHandler returns the one native collection handler. The store is
// passed three times on purpose, each as the narrow role the handler needs: the
// CollectionStore it writes through, the locked membership operations (resolved
// with AsCapability, NOT part of database.Store), and the wider store the query
// evaluator reads books and per-user state from. Keeping them separate parameters
// means the handler's own dependency surface stays inspectable. There is no user
// lookup: a dynamic collection is evaluated for the requesting viewer.
//
// It is built once and shared by the routes, the ABS surface's per-viewer member
// lookup and the scheduled relative-date refresh (collection_refresh_op.go).
func (s *Server) collectionHandler() *handlers.CollectionHandler {
	s.collectionHOnce.Do(func() {
		s.collectionHV = handlers.NewCollectionHandler(
			s.storeForWiring(), asCollectionMembers(s.storeForWiring()),
			s.storeForWiring(), s.SearchIndex)
	})
	return s.collectionHV
}

// operationsSchedulerProvider is the operations handler's lazy scheduler
// provider: s.scheduler is stored by afterListen on its own goroutine, after
// the handlers are wired, so it is resolved atomically at request time. A nil
// *scheduler.TaskScheduler is not boxed into a non-nil interface, which would
// defeat the handler's nil check.
func (s *Server) operationsSchedulerProvider() func() operations.Scheduler {
	return func() operations.Scheduler {
		if ts := s.scheduler.Load(); ts != nil {
			return ts
		}
		return nil
	}
}

// handlersSchedulerProvider is operationsSchedulerProvider for the scheduler
// handler: a separate method because handlers.Scheduler and
// operations.Scheduler are distinct (structurally identical) types, so a
// func() operations.Scheduler cannot be passed where func() handlers.Scheduler
// is expected.
func (s *Server) handlersSchedulerProvider() func() handlers.Scheduler {
	return func() handlers.Scheduler {
		if ts := s.scheduler.Load(); ts != nil {
			return ts
		}
		return nil
	}
}

// revertWriteGate is the operations registry as the revert handler's write-set
// gate, or a nil interface when the server has no registry (a typed nil would
// pass the handler's nil check and panic in HoldWriteSet).
func (s *Server) revertWriteGate() operations.RevertWriteGate {
	if s.opRegistry == nil {
		return nil
	}
	return s.opRegistry
}

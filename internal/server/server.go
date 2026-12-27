// file: internal/server/server.go
// guid: 4c5d6e7f-8a9b-0c1d-2e3f-4a5b6c7d8e9f

package server

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/taskkit"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/authorcredit"
	"github.com/falkcorp/audiobook-organizer/internal/batch"
	"github.com/falkcorp/audiobook-organizer/internal/bookfileaudio"
	"github.com/falkcorp/audiobook-organizer/internal/booklock"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/searchindex"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/cache"
	"github.com/falkcorp/audiobook-organizer/internal/cfaccess"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/decisions"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/diagnostics"
	"github.com/falkcorp/audiobook-organizer/internal/feedback"
	"github.com/falkcorp/audiobook-organizer/internal/fingerprint"
	"github.com/falkcorp/audiobook-organizer/internal/flight"
	"github.com/falkcorp/audiobook-organizer/internal/importer"
	"github.com/falkcorp/audiobook-organizer/internal/libroot"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	_ "github.com/falkcorp/audiobook-organizer/internal/maintenance/jobs"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metadata"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/metrics"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/scheduler"
	"github.com/falkcorp/audiobook-organizer/internal/server/authbridge"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers"
	abshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/abs"
	deduphandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/dedup"
	operationshandlers "github.com/falkcorp/audiobook-organizer/internal/server/handlers/operations"
	repairshandler "github.com/falkcorp/audiobook-organizer/internal/server/handlers/repairs"
	systemhandlers "github.com/falkcorp/audiobook-organizer/internal/server/handlers/system"
	servermiddleware "github.com/falkcorp/audiobook-organizer/internal/server/middleware"
	"github.com/falkcorp/audiobook-organizer/internal/tools"
	"github.com/falkcorp/mediacore/backup"
	diagflight "github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/httpapi"
	imail "github.com/falkcorp/mediacore/integrations/notify/mail"
	"github.com/falkcorp/mediacore/storage/index"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/gin-gonic/gin"
	"github.com/prometheus/client_golang/prometheus"
	dto "github.com/prometheus/client_model/go"

	"github.com/oklog/ulid/v2"

	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	"github.com/falkcorp/audiobook-organizer/internal/outcomes"
	acoustidplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/acoustid"
	maintenanceplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/maintenance"
	"github.com/falkcorp/audiobook-organizer/internal/quarantine"
	"github.com/falkcorp/audiobook-organizer/internal/repairs"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/searchcache"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/fpworker"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
	"github.com/falkcorp/audiobook-organizer/internal/sysinfo"
	"github.com/falkcorp/audiobook-organizer/internal/tagger"
	"github.com/falkcorp/audiobook-organizer/internal/usermerge"
	"github.com/falkcorp/audiobook-organizer/internal/work"
	"github.com/quic-go/quic-go/http3"
)

// isDebugMode returns true if logging is set to debug level, indicating
// we should enable Gin debug logging for development.
func isDebugMode() bool {
	return strings.EqualFold(config.AppConfig.LogLevel, "debug")
}

// Cached library and import path sizes to avoid expensive recalculation on frequent status checks
var cachedLibrarySize int64
var cachedImportSize int64
var cachedSizeComputedAt time.Time
var cacheLock sync.RWMutex

const librarySizeCacheTTL = 24 * time.Hour

// appVersion is set at startup via SetVersion(), injected from main.version
var appVersion = "dev"

// SetVersion sets the application version string.

// resetLibrarySizeCache resets the library size cache (for testing)

// Helper functions for pointer conversions

// aiParser is books' AI layer as the server's AI features call it
// (handlers.AIParser; Server.aiParserOrDisabled is never nil).
type aiParser = handlers.AIParser

// enrichedBookResponse wraps a Book with resolved names for JSON responses.
type enrichedBookResponse struct {
	*database.Book
	AuthorName                       *string         `json:"author_name,omitempty"`
	SeriesName                       *string         `json:"series_name,omitempty"`
	Authors                          []authorEntry   `json:"authors,omitempty"`
	Narrators                        []narratorEntry `json:"narrators,omitempty"`
	FileExists                       *bool           `json:"file_exists,omitempty"`
	MetadataSourceHashDuplicateCount *int            `json:"metadata_source_hash_duplicate_count,omitempty"`
}

type authorEntry struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	Position int    `json:"position"`
}

type narratorEntry struct {
	ID       int    `json:"id"`
	Name     string `json:"name"`
	Role     string `json:"role"`
	Position int    `json:"position"`
}

// batchFetchBookAuthorsAndNarrators pre-fetches author and narrator join table
// entries plus their full details for all given books. Returns maps keyed by
// book ID for join entries, plus maps keyed by author/narrator ID for details.
// Nil maps are returned if the global store is not available.

// enrichBookForResponseSingle enriches a single book by pre-fetching its
// author and narrator data. Convenience wrapper for single-book endpoints.

// enrichBookForResponse resolves author, series, and narrator names from join
// tables so the JSON response contains all the fields the frontend expects.
// Pre-fetched maps of authors and narrators (by book ID) are used instead of
// per-book DB calls to eliminate N+1 queries.

// buildComparisonValuesFromActivityLog reconstructs a "before" tag snapshot by
// querying the activity log for metadata_apply entries for the given book
// recorded within a ±5 second window of ts. For each field found, the
// old_value (i.e. the value BEFORE that operation) is used as the comparison
// value. This is the fallback when GetBookAtVersion is unavailable (SQLite) or
// when the exact version key is not present in PebbleDB.

// nonEmpty returns the string if non-empty, nil otherwise (for comparison map building).

// calculateLibrarySizes computes library and import path sizes with caching

// SetRestorePoints binds the module's local checkpoint service at registration.
func (s *Server) SetRestorePoints(points backup.RestorePoints) { s.restorePoints = points }

func (s *Server) SetRestorePolicy(read func() taskkit.Thresholds, restart func(string)) {
	s.restoreThresholds = read
	s.restoreRestart = restart
}

// SetQueueDupes installs the live reader of the setting that puts duplicate
// pairs in the unified review queue.
func (s *Server) SetQueueDupes(on func() bool) { s.queueDupes = on }

// SetFeedbackTarget installs the live reader of where feedback reports are
// filed. Without it reports are stored and wait.
func (s *Server) SetFeedbackTarget(f func(context.Context) (feedback.Target, error)) {
	s.feedbackTarget = f
}

// Server represents the HTTP server.
type Server struct {
	restorePoints     backup.RestorePoints
	restoreThresholds func() taskkit.Thresholds
	// restoreChanges counts a failed run's journaled changes for its restore
	// offer; the narrow read finishPoint needs, so run bodies never reach s.store.
	restoreChanges operationChangeReader
	restoreRestart func(string)
	restoreMu      sync.Mutex
	restorePending bool
	// cfRecovery is the Cloudflare service-token page recovery the routes
	// setup built (nil func without Cloudflare Access); UIPageMiddleware
	// reads it. A pointer so books can read it from the UI handler while the
	// server is still being set up.
	cfRecovery atomic.Pointer[func(http.Handler) http.Handler]
	// identity is non-nil only on a server built to run under core identity
	// (WithIdentity); every adopted auth site reads it, or the request's bound
	// copy, and takes HEAD's path when it is nil.
	identity *authbridge.Identity
	// accessVerifier is WithAccessVerifier's value.
	accessVerifier cfaccess.CFAssertionVerifier
	// accessAllowList is WithAccessAllowList's value (keepGuestPolicyEmail).
	accessAllowList func() (string, error)
	// tasksOnCore is WithTasksOnCore's value: set, HEAD's op registry forwards
	// every enqueue to core's executor and HEAD's scheduler is not started.
	tasksOnCore opsregistry.StartForward
	// taskClient is WithTasksOnCore's client getter: the module's task
	// client, read per call (the kernel binds it at P7). nil off the flip.
	taskClient func() tasks.Client
	// taskRows is WithTaskRows' value: the books module's own-kinds run-store
	// handle under the tasks flip (core_repairs_lane.go).
	taskRows func() TaskRows
	store    database.Store
	// credRoutes records every route registered through credRoute /
	// credRouteWhen ("METHOD /full/path"), for credential_routes_test.go.
	credRoutes map[string]credRouteKind
	// adminRoutes records every route registered through adminRoute /
	// adminGroup ("METHOD /full/path"), for admin_routes_test.go.
	adminRoutes map[string]adminRouteKind
	// ownerRoutes records every route registered through ownerCredRoute
	// ("METHOD /full/path"), for legacy_manifest_test.go's Guards.Owner check.
	ownerRoutes map[string]bool
	// repairsLaneH is the Repairs lane's handler, kept for the review summary.
	repairsLaneH *repairshandler.Handler
	// queueDupes reads modules.books.review_queue.dupes_enabled
	// (SetQueueDupes); nil is off.
	queueDupes func() bool
	// feedbackSender files what people send with the feedback button
	// (wireFeedbackRoutes); feedbackTarget is where (SetFeedbackTarget), nil
	// until it is set up.
	feedbackSender *feedback.Sender
	feedbackTarget func(context.Context) (feedback.Target, error)
	// metadataCacheH is the metadata-cache handler, kept so the startup
	// warmer can build its review snapshot (warmMetadataReviewSnapshot).
	metadataCacheH *handlers.MetadataCacheHandler
	// collectionHOnce/collectionHV hold the one native collection handler, shared
	// by the routes and the scheduled relative-date refresh so the owner-fallback
	// warning is once per collection per process (see collectionHandler).
	collectionHOnce sync.Once
	collectionHV    *handlers.CollectionHandler
	httpServer      *http.Server
	// httpBoundAddr is the main listener's real address ("host:port"),
	// stored by bindMainListener once the port is bound and before
	// READY=1 is sent. With --port 0 it is the only record of the port.
	httpBoundAddr          atomic.Pointer[string]
	router                 *gin.Engine
	audiobookService       *audiobookspkg.AudiobookService
	audiobookUpdateService *AudiobookUpdateService
	batchService           *batch.BatchService
	workService            *work.WorkService
	authorSeriesService    *audiobookspkg.AuthorSeriesService
	importService          *importer.ImportService
	pendingBatchSize       func() int
	scanService            *scanner.ScanService
	organizeService        *OrganizeService
	metadataFetchService   *metafetch.Service
	// outcomeLedger is the per-book outcome ledger (internal/outcomes); nil when the
	// store has no Pebble handle, in which case nothing records and readers are empty.
	outcomeLedger        *outcomes.Ledger
	systemService        *sysinfo.SystemService
	metadataStateService *metafetch.MetadataStateService
	dashboardService     *sysinfo.DashboardService
	olService            *metafetch.OpenLibraryService
	// releasePebbleMetricsSources undoes registerPebbleMetricsSources; nil until it runs.
	releasePebbleMetricsSources func()
	dedupCache                  *cache.Cache[gin.H]
	// dedupHandler is the dedup domain handler, kept for the
	// books.dedup.candidate-merge kind's body (dedup_merge_job_on_core.go).
	dedupHandler *deduphandler.Handler
	// absHandler is the Audiobookshelf surface, nil while it is disabled. Kept so
	// a change to who may see a book reaches its caches (audienceChanged).
	absHandler *abshandler.Handler
	listCache  *cache.Cache[gin.H]
	// libGenWarnOnce keeps the "store has no generation counter" warning to a
	// single line instead of one per list request.
	libGenWarnOnce sync.Once
	facetsCache    *cache.Cache[gin.H]
	// facetsFlight shares one library-wide facets build between the startup
	// warmer and concurrent handler misses (buildFacetsResponse).
	facetsFlight flight.Group[gin.H]
	authorsCache *cache.Cache[*audiobookspkg.AuthorWithCountListResponse]
	seriesCache  *cache.Cache[*audiobookspkg.SeriesWithCountsResponse]
	// scheduler is assigned by afterListen, on its own goroutine, after the
	// routes were wired, and read per request by the lazy providers (wire_*.go)
	// and by the maintenance-window op: an atomic pointer, not a plain field,
	// so those reads need no lock and do not race the assignment.
	scheduler       atomic.Pointer[scheduler.TaskScheduler]
	aiScanStore     *database.AIScanStore
	pipelineManager *aiscan.PipelineManager
	// operationsHandler is the migrated operations-domain handler (instantiated
	// in wireHandlers). getSystemLogs delegates its operation_id branch to
	// operationsHandler.OperationLogsByID; routes are registered in the same
	// wireHandlers call that populates this field, so it is never nil at request
	// time.
	operationsHandler *operationshandlers.Handler
	// systemHandler is the migrated system-domain handler (instantiated in
	// wireHandlers). The public /health routes are registered in
	// setupRoutes (before the /api/* redirect middleware, so their pre-middleware
	// ordering is preserved) via closures that delegate to this handler; the
	// remaining protected system routes are registered directly in wireHandlers.
	systemHandler *systemhandlers.Handler
	// configActor fills the config writer of a route that writes a config key
	// on the request's behalf (the import-path routes write
	// core.library.roots, R19). wireHandlers sets it to the system handler's
	// ConfigActor, so every such route fills its Actor the settings routes'
	// way; read at request time.
	configActor func(*gin.Context) config.Actor
	// startupSteps is the App's startup table (05-health §5H.3.2), handed in
	// ServerConfig.StartupSteps (books passes Deps.Startup); Start stores it
	// here and runs its own steps through it, and /health reads its
	// degraded tokens. Atomic because /health reads it through a lazy
	// provider and Start writes it; nil before Start, which /health renders
	// as "no startup step degraded".
	startupSteps atomic.Pointer[diagflight.Startup]
	// startExtend is WithStartExtender's function, kept for the start hook's
	// own loops (the iTunes write-back purge); nil when none was given.
	startExtend func(step string)
	// postureTokens yields GET /system/status's authenticated posture
	// tokens (the storage_checkpoint_* tokens from R1), installed by books'
	// Attach once the App exists, after the handlers are wired: atomic for
	// the same reason as startupSteps. Nil reports none. See
	// SetPostureTokens.
	postureTokens atomic.Pointer[func() []systemhandlers.PostureToken]
	// healthSnapshot reads the App's health registry for /health (05-health
	// §5H.3.3: books' /health is served from the registry), installed by
	// books' Attach as postureTokens is. Nil: /health pings the store itself.
	// See SetHealthSnapshot.
	healthSnapshot atomic.Pointer[func() diagflight.Snapshot]
	// configAtoms is the lookup the settings routes build Actor.Can from (HEAD's
	// permission atoms whose native scopes include a permission): books' atom table
	// is books' code, so books installs it from Attach once the handlers are
	// wired, as with postureTokens. Nil holds no section permission, which fails
	// closed. See SetConfigAtoms.
	configAtoms        atomic.Pointer[systemhandlers.ConfigPermissionAtoms]
	mergeService       *merge.Service
	diagnosticsService *diagnostics.Service
	changelogService   *activity.ChangelogService
	activityService    *activity.Service
	// userMergeOnce builds userMerge on first use (UserMerge): the admin merge-user
	// service shared by the Users handler and the maintenance.user-merge op.
	userMergeOnce  sync.Once
	userMerge      *usermerge.Service
	embeddingStore *database.EmbeddingStore
	embedClient    *aicall.Embedder
	// ai is books' AI layer, core's AI router and integrations registry
	// (WithAI); zero without AI.
	ai AIServices
	// aiParserOverride, when set (tests in this package), is what
	// aiParserOrDisabled hands the AI ops and handlers instead of the layer.
	aiParserOverride aiParser
	metricsStore     database.MetricsStorer
	dedupEngine      *dedup.Engine
	activityWriter   *activity.Writer
	bookEvents       topics.Publisher
	quarantineSvc    *quarantine.QuarantineService
	// searchIndex is books' full-text index (core storage/index, F7-09
	// ruling R20), from WithBookIndex. nil when no index was handed over;
	// Start's "searchindex" step reports that, and search falls back to the
	// store scan. The engine indexes from the durable dirty marks a write
	// stages in its own batch (searchindex.Stager); the server writes
	// nothing to it.
	searchIndex *searchindex.Searcher
	// searchChanges is the store-wide search change log and searchResults the
	// shared search result cache (nil when search.result_cache.enabled is
	// false); see search_result_cache.go.
	searchChanges *searchcache.ChangeLog
	searchResults *searchcache.Cache
	// bookIndexMarks marks book ids dirty in the full-text index, in core
	// batches of its own (WithBookIndexMarks). An author or series rename
	// changes the documents of books it does not write, so the stager never
	// sees them; the rename fan-out marks them through this. nil: a rename
	// reaches the index only with a rebuild.
	bookIndexMarks func(ctx context.Context, ids []string) error
	// renameMarks holds fan-out ids waiting for bookIndexMarks, flushed by
	// one goroutine at a time (renameMarksFlushing); see markRenamedBooks.
	renameMarksMu       sync.Mutex
	renameMarks         map[string]struct{}
	renameMarksFlushing bool
	// releaseSearchObserver removes this server's change observer from the
	// store, by identity (installSearchObserver); nil if none was installed.
	releaseSearchObserver func()
	// searchFanOutBusy counts rename fan-outs queued or running and rename
	// marks not yet flushed. Tests wait on it instead of sleeping.
	searchFanOutBusy int32
	http3Server      *http3.Server
	// httpRedirectServer is the port-80 HTTP->HTTPS redirect server, set
	// only when TLS is on and port 80 could be bound; Start shuts it down
	// with the main server.
	httpRedirectServer *http.Server

	// candidateRefetchGate is the provider gate every lost-candidates refetch
	// shares (candidate_refetch.go), built once from the enabled sources'
	// budgets like the candidate-fetch op's own.
	candidateRefetchGate candidateRefetchGate
	// candidateFetchRuns are the books each running native candidate fetch
	// owns (candidate_fetch_in_flight.go).
	candidateFetchRuns candidateFetchRunBooks
	// candidateFetchClaims serialises per-book candidate fetches: the
	// metadata.candidate-fetch op's workers and the lost-candidates refetch
	// claim a book before fetching it (candidate_refetch.go).
	candidateFetchClaims bookFetchClaims

	fileIOPool *FileIOPool
	// opRegistry is the UOS-02 registry. Plugins register their OperationDefs
	// here; the registry owns dispatch and worker pool lifecycle.
	// No plugins are registered until their own bot-tasks wire them in.
	opRegistry *opsregistry.Registry
	// repairFixers is the Repairs lane's fixer registry (internal/repairs),
	// owned by the maintenance plugin.
	repairFixers *repairs.Registry
	// repairsOpAccessCheck is the one opaccess.Repairs every operations route
	// shares (v1 handlers, /api/v3/ops, the activity reads): built on first use
	// by repairsOpAccess, never twice.
	repairsOpAccessCheck *opaccess.Repairs
	repairsOpAccessOnce  sync.Once
	// scanStandDownGateOverride replaces the scan stand-down gate in tests; nil
	// in production (see scanGate in metadata_scan_standdown.go).
	scanStandDownGateOverride opsregistry.ScanStandDownGate
	// applyWhenScannedHandler runs metadata.apply-when-scanned's single-book
	// kinds; set when the metadata handler is wired (wire_handlers.go).
	applyWhenScannedHandler queuedApplyRunner
	// queuedOrganizeRunner runs library.organize-when-scanned (the queued
	// "organize" kind); set when the organize handler is wired (wire_handlers.go).
	queuedOrganizeRunner queuedOrganizeRunner

	// opRegistrationErrs collects failures from the op-registrar loop in
	// NewServer. NewServer returns *Server with no error (47 call sites, most
	// of them tests that never Start), so there is nowhere to return these at
	// construction time -- until 2026-08-16 they were logged at WARN and
	// dropped, which meant a registration failure silently removed an
	// operation from a server that then booted looking perfectly healthy.
	// Start() refuses to come up while this is non-empty, so the error lands
	// on the one path where a real deployment happens and stays out of the
	// way of tests that only construct.
	opRegistrationErrs []error

	// opHub is the UOS-06 SSE event bus for operations events.
	// Created in NewServer, wired to opRegistry via SetBus before Start().
	opHub *opsregistry.EventHub

	// protectedPathCache holds the union of Deluge save_paths and
	// config.ProtectedPaths. Consulted before any in-place tag write.
	// Nil when Deluge is not configured (extra paths only, or no Deluge URL).
	protectedPathCache *deluge.ProtectedPathCache

	// Shutdown coordination. bgCtx is canceled when Shutdown() runs, and
	// bgWG tracks every fire-and-forget background goroutine (embedding
	// backfill, async dedup scans, etc.) so Shutdown can wait for them to
	// finish BEFORE the database is closed. Without this the embedding
	// backfill goroutine would still be holding Pebble iterators when
	// the store was closed, and Pebble would panic with "element has
	// outstanding references" during FileCache.Unref. Every goroutine that
	// touches the store must: (1) start via bgWG.Go(name, fn), which
	// registers name before the goroutine starts and deregisters it when fn
	// returns, and (2) honor bgCtx.Done() for cancellation.
	// namedWaitGroup (see bg_wg.go) extends sync.WaitGroup with name
	// tracking so the 30s-grace-period timeout log names the laggards.
	bgCtx    context.Context
	bgCancel context.CancelFunc

	// flight is the runtime flight recorder (core/health): built in
	// NewServer, started in Start, stopped in Shutdown next to bgCancel. Never
	// nil after NewServer. traceSnap is what the two watchdogs (the ops
	// registry's strike hook and the search-index stall check) call; it is
	// flight in production and a test double in tests.
	flight    *diagflight.Recorder
	traceSnap traceSnapshotter

	// shutdownArmed is closed by Start once every subsystem is up and the
	// signal handler is the only thing left to wait on. Tests use it as the
	// readiness signal before sending SIGTERM (TASK-205) instead of a fixed
	// sleep; production code never reads it.
	shutdownArmed chan struct{}
	armShutdown   sync.Once
	bgWG          namedWaitGroup

	// life is the state one lifecycle run shares between StartHook, the
	// post-listen start, the pre-drain steps and StopHook (server_lifecycle.go).
	life lifecycleRun
	// stopped is closed when StopHook returns: the composition root waits on
	// it before closing the store, because the kernel abandons a stop hook at
	// the shutdown budget without stopping it (Stopped).
	stopped  chan struct{}
	stopOnce sync.Once
	// startHookRan is set when StartHook begins: from then on its stop path
	// owns the teardown, and ReleaseUnstarted does nothing.
	startHookRan atomic.Bool
	// streamsClosing is closed by the pre-drain step (closeStreams), before
	// the listener drains, so the long-lived event streams (the ops v2 events)
	// end instead of holding the drain for its whole budget.
	streamsClosing   chan struct{}
	closeStreamsOnce sync.Once

	// served is the App's Provider registry, bound once by AttachMetrics
	// after app.New and before Run (R1-15: the Provider exists only once New
	// returns, and NewServer runs inside New). /metrics, the cache stats
	// handler and the cache snapshotter read it; before it is bound /metrics
	// answers 503 and the cache readers see no families.
	served atomic.Pointer[servedMetrics]

	// Accept-time Cloudflare Access guest-policy sync (invite_guest_access.go).
	// guestPolicy is the ONE shared client, built once on first accept;
	// guestPolicyOverride, when set before the first accept, replaces it
	// (tests only).
	guestPolicyOnce     sync.Once
	guestPolicy         guestPolicyEnsurer
	guestPolicyErr      error
	guestPolicyOverride guestPolicyEnsurer
	// cloudflareHTTP is the HTTP client every Cloudflare API client this server
	// builds (the guest e-mail policy, the service-token API and the books policy)
	// sends through; nil is those clients' own default (WithCloudflareHTTPClient).
	cloudflareHTTP *http.Client
	// guestTokens: the per-guest Cloudflare service token clients and test
	// overrides (guest_service_tokens.go).
	guestTokens guestTokenState
	// guestKeyClaims holds the unclaimed phone-app key entitlements of accepted
	// invitations (guest_key_claim.go).
	guestKeyClaims guestKeyClaims
	// mailSenderOverride replaces the SMTP sender (tests only).
	mailSenderOverride imail.Sender
	// opsV3Closing is closed when Shutdown begins (closeOpsV3Streams), before
	// the HTTP server's graceful shutdown: an open /api/v3/ops/events stream
	// would otherwise hold that shutdown for its whole 30s timeout.
	opsV3Closing   chan struct{}
	closeOpsV3Once sync.Once
	// authorityEvidence holds the authority lists authorcredit reads, offered
	// to it through authorcredit.SetAuthorityProvider (authority_evidence.go);
	// Start primes its first load. releaseAuthorityProvider unregisters it.
	authorityEvidence        *authorityEvidence
	releaseAuthorityProvider func()

	// services starts and stops the services NewServer built (services.go):
	// Start starts them, StopHook stops them. Nil on a Server not built by
	// NewServer.
	services *serviceLifecycle
	// vectorANN is the dedup engine's in-memory ANN vector store (HNSW or
	// chromem), nil when disabled.
	vectorANN database.VectorANNStore
	// acoustidPlugin is the AcoustID plugin NewServer built, nil without a
	// dedup engine.
	acoustidPlugin *acoustidplugin.Plugin

	// extraOpsRegistrar holds the ExtraOpsRegistrar for the one scheduler op
	// (scheduler.metadata-upgrade), extracted from the server (SERVER-THIN-RESIDUAL).
	// Constructed early (before opRegistrars loop) with empty deps; deps are
	// filled in after all services are wired so closures see correct values
	// at run time.
	extraOpsRegistrar *scheduler.ExtraOpsRegistrar

	// externalURL is the public-facing origin set from ServerConfig.ExternalURL.
	// Used by handlers that build absolute links (e.g. temp-login tokens).
	// Empty means "return relative paths only".
	externalURL string

	// toolRegistry manages external binary lifecycle (Ollama, fpcalc).
	toolRegistry *tools.ToolRegistry
	// fpWorkerHub is the remote fingerprint worker lease manager; nil when
	// the acoustid plugin is absent. See wire_fpworker_routes.go.
	fpWorkerHub fpworker.Hub
	// ollamaDaemon starts/stops the Ollama binary on demand. Nil until
	// StartHook resolves the binary (resolveTools), and nil after it when the
	// tool is disabled or not found.
	ollamaDaemon atomic.Pointer[tools.OllamaDaemon]
	// sweepers are the rate limiters the routes built, whose idle sweepers
	// StartHook starts on bgCtx: NewServer starts no goroutine (06 §6.4.1).
	sweepers []*servermiddleware.IPRateLimiter
	// embedQueue debounces re-embedding requests.
	embedQueue *tools.EmbedQueue
	// hnswPersistDir is the directory where HNSW snapshots are saved/loaded.
	hnswPersistDir string
	// hnswLoad is the snapshot import deferred to the kernel's Run step
	// (3a) (LoadVectorANN, F7-09 ruling R27): set by NewServer when the
	// vector store is HNSW and books' derived builds own the load.
	hnswLoad *deferredHNSWLoad

	// ownerVetoRows lets the owner-veto readers OwnerVetoes hands out (one per
	// retired-versions plan or replan) share one scan of the decisions log while
	// no record is written. Built on first use; only the scan is shared, every
	// reader resolves the stored book ids itself.
	ownerVetoRowsOnce sync.Once
	ownerVetoRows     *decisions.RowCache
}

// ServerConfig holds server configuration
type ServerConfig struct {
	Port         string
	Host         string
	ReadTimeout  time.Duration
	WriteTimeout time.Duration
	IdleTimeout  time.Duration
	TLSCertFile  string // Optional TLS certificate file for HTTPS/HTTP2/HTTP3
	TLSKeyFile   string // Optional TLS key file for HTTPS/HTTP2/HTTP3
	HTTP3Port    string // Optional HTTP/3 port (UDP). If set with TLS, enables HTTP/3

	// ExternalURL is the public-facing origin (e.g. "https://books.example.com").
	// When set, it is used to build absolute links (temp-login URLs, etc.) instead
	// of trusting the inbound Host header. Leave empty to return relative paths.
	ExternalURL string

	// StartupSteps is the App's startup table (module.Deps.Startup), which
	// books ran its pre-server steps through. Start runs its own steps
	// (opRegistrationGate and http from core's rows, services.Start and
	// searchindex from StartupSteps()) through the same value, so /health's
	// `degraded` list covers the whole process. Nil gets a standalone table
	// (standaloneStartup).
	StartupSteps *diagflight.Startup
}

// Ops returns the narrow view of the store: the methods internal/server
// actually invokes (102 by reflect on 2026-10-15), out of database.Store's 398. This is the accessor ordinary
// code should use.
//
// See server_ops_store.go for the measurement and for why narrowing this alone
// does not narrow the wiring sites.
func (s *Server) Ops() ServerOpsStore {
	return s.store
}

// storeForWiring returns the FULL store, and is deliberately unexported and
// deliberately ugly to type.
//
// It exists for one job: handing a store to a callee that declares its own
// narrow interface (dedup.Store, maintenance.JobStore, and 88 others). The union
// of what those callees require is 268 methods, so this role genuinely needs a
// wide value and no amount of trimming changes that. Keeping it separate from
// Ops is what lets the other 216 call sites see only 88.
//
// If you are reaching for this to CALL a method, you want Ops instead -- and if
// Ops lacks the method, add it there rather than widening the call site.
func (s *Server) storeForWiring() database.Store {
	return s.store
}

// listTTL bounds how long a cached library-list response may outlive a change
// that did not go through the store's CreateBook / UpdateBook / DeleteBook —
// a batch write, a direct memdb write, or an index-only edit. Generation
// keying retires stale pages precisely for those three writes, so this is a
// backstop, not the primary mechanism.
//
// It replaces a 24h TTL that was the reason merged-away books stayed on the
// library page for a full day: nothing invalidated the entry (this cache had
// no Invalidate call anywhere in the codebase), Get did not extend expiry so
// entries lived 24h from their Set, and LRU capacity eviction never reached
// them because library-page keys are the most recently used in the cache.
// Ten minutes keeps browsing warm while capping the blast radius of any
// mutation path the counter does not see.
const listTTL = 10 * time.Minute

// libraryGeneration resolves the store's book-mutation counter, which scopes
// every library-list cache key.
//
// Resolved from s.Ops() on each call rather than snapshotted at
// construction: integration tests swap the store post-wire. Resolving
// live means this and the audiobooks handler always agree, because both walk
// to the same underlying PebbleStore and get a pointer to the same counter.
// They must agree — a warmer writing keys the request path cannot read is a
// silent cache-miss regression, not a visible failure.
//
// Never returns nil. When the store exposes no counter (a test double), the
// shared never-bumped fallback is returned and behaviour matches the
// pre-generation code: TTL-only expiry. That case is logged once, because a
// silent fallback would pin every key at generation 0 and quietly reinstate
// the staleness bug.
func (s *Server) libraryGeneration() *cache.Generation {
	gen, resolved := database.LibraryGenerationOf(s.Ops())
	if !resolved {
		s.libGenWarnOnce.Do(func() {
			// CodeQL flags this line as go/clear-text-logging (high), reporting
			// that a `password` field reachable from the store struct flows to
			// a logging call. It is a false positive: the verb is %T, which
			// renders only the *dynamic type name* (e.g. "*database.PebbleStore")
			// and cannot render any field value. Nothing derived from the
			// struct's contents reaches the log record. CodeQL's taint tracking
			// does not model %T as value-suppressing, so it follows the store
			// pointer into Sprintf and reports the sink.
			//
			// Do not "fix" this by dropping the type: it is the only thing that
			// identifies WHICH store failed to expose the counter, and a silent
			// fallback here pins every cache key at generation 0 and quietly
			// reinstates the staleness bug this whole change exists to fix.
			//
			// Instead of arguing with the analyser, the type name is resolved
			// through reflect and only the resulting STRING is handed to the
			// logger. The store value never reaches a logging call, so there is
			// no flow left for the query to follow — the tool is made not to
			// care rather than suppressed into silence. Behaviour is identical:
			// reflect.TypeOf(x).String() and %T produce the same text.
			storeType := "<nil>"
			if st := s.Ops(); st != nil {
				storeType = reflect.TypeOf(st).String()
			}
			slog.Warn("library list cache: store exposes no library generation counter, "+
				"cached list pages will only expire by TTL",
				"store_type", storeType,
				"ttl", listTTL)
		})
	}
	return gen
}

// OpRegistry returns the operations registry.
func (s *Server) OpRegistry() *opsregistry.Registry {
	return s.opRegistry
}

// booksEvents is books' publisher seam (topics.Publisher) for every handler that
// announces a book event: books' publisher over Deps.Events and Deps.Notify
// (WithBookEvents), or one that publishes nothing for a server built without it.
func (s *Server) booksEvents() topics.Publisher {
	return s.bookEvents
}

// opRegistryRunStateGate enforces the invariant that a Pebble-backed server's
// operations registry has its ops v3 run state (opsregistry.Registry.
// HasRunStateV3). ps is the *PebbleStore NewServer resolved from the store it
// was given, before the search-index decorator wraps it (database.
// AsPebbleStore); NewServer is the only place that sees both that store and
// the registry built over the wrapped one.
//
// A nil ps is the lenient path: a store with no *PebbleStore in its chain (a
// mockery mock) leaves the registry on the pre-05-PR4 v2-only paths, which is
// what those tests expect. A nil registry passes too; nothing would run on it.
func opRegistryRunStateGate(ps *database.PebbleStore, reg *opsregistry.Registry) error {
	if reg == nil || ps == nil {
		return nil
	}
	if reg.HasRunStateV3() {
		return nil
	}
	return errors.New("operations registry did not resolve the ops v3 run state from the Pebble store; " +
		"a store decorator between them hides it without an Unwrap, " +
		"so stopping runs, the boot sweep and requeue successors would silently be recorded v2-only")
}

// newBaseRouter returns the bare gin engine NewServer builds the router on.
//
// Gin's trailing-slash and fixed-path redirects are OFF. When a request misses
// a route that exists with or without a trailing slash (or in another case),
// gin answers 301/307 with a Location it builds from the request path
// prefixed by the X-Forwarded-Prefix header, and that header is chosen by the
// caller: the service sits behind a tunnel and reads no such header itself,
// yet the redirect echoed it back (/auth/openid/callback/ with
// X-Forwarded-Prefix: /x answered Location: /x/auth/openid/callback, on a path
// that bypasses Cloudflare Access). Nothing here depends on the redirect: the
// SPA is served from NoRoute, the web client and the ABS surface call exact
// paths, and a slash variant that must resolve is registered explicitly. A
// request that misses now gets the ordinary NoRoute answer.
func newBaseRouter() *gin.Engine {
	router := gin.New() // don't use gin.Default() — we add our own middleware
	router.RedirectTrailingSlash = false
	router.RedirectFixedPath = false
	return router
}

// ActivityLogWriter is the activity feed's line writer, which tees each line
// to stdout and parses it into the Activity Log, or nil when the activity
// service is off. books feeds it from a tap on the App's log pipeline
// (Writer.Feed), so the lines print once, through the pipeline's own stream.
func (s *Server) ActivityLogWriter() *activity.Writer {
	return s.activityWriter
}

// LegacyHandler is the gin engine books mounts with Registrar.MountLegacy
// (R1-15): every legacy route, its global middleware (logger, recovery,
// security headers, CORS, the Basic gate, compression, tracing) and the SPA
// NoRoute chain.
func (s *Server) LegacyHandler() http.Handler { return s.router }

// LegacyRoutes is books' legacy route manifest for an engine built with the
// ABS surface on or off, without an engine: the table LegacyManifest checks a
// built engine against. internal/books derives Manifest.LegacyPrefixes from it
// at P1, before Register builds the engine.
func LegacyRoutes(absEnabled bool) []httpapi.LegacyRoute { return legacyManifest(absEnabled) }

// servedMetrics is the registry AttachMetrics binds: the App's Provider
// registry, which the kernel's /metrics mount serves (core/kernel
// metrics_mount.go, F8-04a).
type servedMetrics struct {
	gatherer prometheus.Gatherer
}

// errMetricsNotAttached is what a read of the served registry returns before
// AttachMetrics bound it.
var errMetricsNotAttached = errors.New("server: the App's metrics registry is not attached yet")

// AttachMetrics registers internal/metrics' families on reg and binds the
// registry the server's own readers gather (05-metrics §6 R1 row, §13 item 2).
// In production reg and g are the App's Provider Registerer and Gatherer
// (books.Attach, after app.New and before Run); the kernel's /metrics mount
// serves the same Provider. A family reg already holds is an error naming
// it, and the caller fails boot. It may be called once.
func (s *Server) AttachMetrics(reg prometheus.Registerer, g prometheus.Gatherer) error {
	if reg == nil || g == nil {
		return errors.New("server: AttachMetrics needs a registerer and a gatherer")
	}
	if s.served.Load() != nil {
		return errors.New("server: the metrics registry is already attached")
	}
	if err := metrics.Register(reg); err != nil {
		return fmt.Errorf("server: register the legacy metric families on the App's registry: %w", err)
	}
	if !s.served.CompareAndSwap(nil, &servedMetrics{gatherer: g}) {
		return errors.New("server: the metrics registry is already attached")
	}
	return nil
}

// metricsGatherer is the served registry as a Gatherer that resolves on each
// Gather, so readers built inside NewServer (the cache stats handler) see the
// registry AttachMetrics binds later.
func (s *Server) metricsGatherer() prometheus.Gatherer {
	return prometheus.GathererFunc(func() ([]*dto.MetricFamily, error) {
		m := s.served.Load()
		if m == nil {
			return nil, errMetricsNotAttached
		}
		return m.gatherer.Gather()
	})
}

// NewServer constructs a Server with an explicit Store dependency.
// s.Ops() is still assigned at startup for code that hasn't
// been migrated to use s.Ops() yet (see DI migration plan 4.4).
// activityStoreOverrideForTest, when non-nil, replaces the activity store
// buildServices opens for every server NewServer builds. Test-only: it is how
// TestNewServer_DoesNotWriteActivitySynchronously hands NewServer a store whose
// writes block, to prove nothing on the startup path waits on one.
var activityStoreOverrideForTest database.ActivityStorer

// ServerOption configures NewServer.
type ServerOption func(*serverOptions)

type serverOptions struct {
	log      *slog.Logger
	extend   func(step string)
	identity *authbridge.Identity
	// accessVerifier checks the Cloudflare Access assertion a request carries,
	// for the failure throttle's visitor bucket under core identity.
	accessVerifier cfaccess.CFAssertionVerifier
	// accessAllowList reads the Cloudflare Access allow-list under core identity.
	accessAllowList func() (string, error)
	tasksOnCore     opsregistry.StartForward
	taskClient      func() tasks.Client
	taskRows        func() TaskRows
	// cloudflareHTTP is WithCloudflareHTTPClient's client.
	cloudflareHTTP *http.Client
	// derivedBuilds is WithDerivedBuilds.
	derivedBuilds bool
	// bookIndex and bookIndexMarks are WithBookIndex and WithBookIndexMarks.
	bookIndex      index.Index
	bookIndexMarks func(ctx context.Context, ids []string) error
	// ai is WithAI's AI services.
	ai AIServices
	// bookEvents is WithBookEvents' publisher.
	bookEvents topics.Publisher
}

// WithBookEvents is books' publisher of its book events (F7-09): its handlers,
// the quarantine service and the iTunes import announce through it, and books
// publishes each announcement on Deps.Events and through Deps.Notify. Without
// it the server's announcements go nowhere.
func WithBookEvents(p topics.Publisher) ServerOption {
	return func(o *serverOptions) { o.bookEvents = p }
}

// WithBookIndex is books' full-text index (F7-09): the server's search reads
// it (searchindex.Searcher) and its document count feeds the search index
// metrics. Without it the server has no index, the "searchindex" startup step
// is degraded, and search runs on the store scan.
func WithBookIndex(idx index.Index) ServerOption {
	return func(o *serverOptions) { o.bookIndex = idx }
}

// WithBookIndexMarks is how the server marks books dirty in the full-text
// index when their documents change without a write to them: the rename
// fan-out (an author's or series' new name is in every one of its books'
// documents). Books supplies it over its own store (a core batch per chunk of
// ids, retried on conflict).
func WithBookIndexMarks(mark func(ctx context.Context, ids []string) error) ServerOption {
	return func(o *serverOptions) { o.bookIndexMarks = mark }
}

// WithDerivedBuilds hands the vector ANN store's hydrate from Pebble to books'
// derived hnsw and chromem builds (F7-09): the dedup engine's PostInit then
// starts no hydrate of an empty store (dedup.Engine.DeferHydrateToBuild), and
// the build runs it once HEAD's own load (the snapshot import below, a stale
// snapshot's reconcile) has ended. Without it PostInit hydrates, as HEAD did.
func WithDerivedBuilds() ServerOption {
	return func(o *serverOptions) { o.derivedBuilds = true }
}

// WithCloudflareHTTPClient is the HTTP client the server's Cloudflare API
// clients send through: the guest e-mail policy client (invite_guest_access.go),
// the service-token API client and the books-policy client
// (guest_service_tokens.go). nil, and the absence of the option, leaves each
// client its own default (a client with its timeout and no transport of its
// own, so it goes through http.DefaultTransport), which is production's.
//
// A test passes a client whose transport is its Cloudflare fake instead of
// swapping http.DefaultTransport: that swap is a process-wide write, and the
// restore at the test's end races the server's background goroutines (the
// accept-time policy sync, the revoke on a disabled account), which keep reading
// the global until the server's work has drained.
func WithCloudflareHTTPClient(c *http.Client) ServerOption {
	return func(o *serverOptions) { o.cloudflareHTTP = c }
}

// WithAccessAllowList is the read of the Cloudflare Access allow-list
// (modules.books.cfaccess.allowed_emails) of a server under core identity
// (WithIdentity). Under identity that key, not the OIDC provider projection
// config.Snapshot().OAuthAllowedEmails, is what admits a person, so the guest
// policy's keep rule (keepGuestPolicyEmail) reads it here. An error means the
// list is unreadable and the rule keeps the entry. It has no effect without
// WithIdentity, and a server under identity built without it keeps every entry
// it cannot rule out.
func WithAccessAllowList(read func() (string, error)) ServerOption {
	return func(o *serverOptions) { o.accessAllowList = read }
}

// WithTasksOnCore is the F5-18 tasks flip's server half: ABO's runs are core's,
// so HEAD's op registry forwards every EnqueueOp to fwd (which starts the def's
// native kind) instead of writing HEAD's retired op families, its dispatcher
// does not start, and HEAD's task scheduler does not start either (core's
// scheduler fires the native kinds' schedules; both would double every run).
// A bridge until step 4 rewires the callers and deletes HEAD's engine.
func WithTasksOnCore(fwd opsregistry.StartForward) ServerOption {
	return func(o *serverOptions) { o.tasksOnCore = fwd }
}

// WithTaskClient is the module's task client under the tasks flip, read per
// call: the routes step 4 re-points from HEAD's run store to core's runs start
// and read through it (diagnostics_on_core.go). Without it those routes keep
// HEAD's registry.
func WithTaskClient(client func() tasks.Client) ServerOption {
	return func(o *serverOptions) { o.taskClient = client }
}

// TaskRows is the part of the books module's own-kinds run-store handle
// (core's module.TaskRows, which only the composition root may import) the
// server reads.
type TaskRows interface {
	List(ctx context.Context, q tasks.RunQuery) iter.Seq2[tasks.RunRecord, error]
	Rows(ctx context.Context, id tasks.RunID) iter.Seq2[tasks.Row, error]
	Marks(ctx context.Context, id tasks.RunID) iter.Seq2[string, error]
}

// WithTaskRows is the module's own-kinds run-store handle under the tasks
// flip, read per call: the Repairs lane reads its plan runs' rows and its
// apply runs' marks through it (core_repairs_lane.go).
func WithTaskRows(rows func() TaskRows) ServerOption {
	return func(o *serverOptions) { o.taskRows = rows }
}

// WithAccessVerifier is the verifier of the Cloudflare Access assertion the
// visitor bucket of a server under core identity (WithIdentity) believes: a
// request from this host that carries an assertion it accepts is keyed on the
// CF-Connecting-IP it names, not on the connector's address. Books passes the
// handle the Access extension also holds, so the throttle and the sign-in agree
// on what is verified. Without it (nil) no assertion is believed and the bucket
// is the peer's: a shared bucket for tunnel visitors, never a skipped one. It
// has no effect without WithIdentity.
func WithAccessVerifier(v cfaccess.CFAssertionVerifier) ServerOption {
	return func(o *serverOptions) { o.accessVerifier = v }
}

// WithIdentity builds the server to run under core identity
// (httpapi.LegacyAuthCore, F4-08 B7): the gin auth chain and every adopted
// in-handler check go through id's bridge, and no decision reads books' own
// user store or EnableAuth. Without the option (and with nil) the server is
// HEAD's, byte for byte: books mounts it with httpapi.LegacyAuthGin and the
// flip's last commit (B10) passes the option together with LegacyAuthCore.
// An incomplete Identity is a wiring fault and NewServer refuses it.
func WithIdentity(id *authbridge.Identity) ServerOption {
	return func(o *serverOptions) { o.identity = id }
}

// WithLogger is the logger the operations registry (and through it every op
// reporter's Logger()) and the flight recorder write to. nil, and the absence
// of the option, is slog.Default().
//
// The composition root passes a logger that is NOT the process default's
// records: the App's pipeline marks records from the process default logger
// as Process, and the Activity tap turns every one of those into a system
// Activity row. The registry logs several info lines per op run (enqueued,
// dispatched, started, finished), and those must reach the journal, the log
// file and the per-op log store without becoming rows of their own: the op's
// structured rows come from the registry's activity mirror.
func WithLogger(log *slog.Logger) ServerOption {
	return func(o *serverOptions) { o.log = log }
}

// WithStartExtender is the start-timeout extension of 05-health §5H.3.4
// (books passes module.Deps.ExtendStart): NewServer's services call it
// before every service's build, PostInit and start, and NewServer calls it
// before the HNSW snapshot import, so each of those startup steps asks the
// service manager for time first, on the goroutine that runs it. nil, and the
// absence of the option, asks for none.
func WithStartExtender(f func(step string)) ServerOption {
	return func(o *serverOptions) { o.extend = f }
}

// errNewServerNilStore is NewServer's refusal of a nil store: a programming
// error, since every caller holds a concrete store.
var errNewServerNilStore = errors.New("NewServer: nil store: callers must provide a concrete database.Store")

// NewServer builds the server over store. It takes options rather than a
// second constructor so that database.Store, the wide type, is named by one
// signature (TestStoreReferenceCount) and cmd's newServer seam stays one type.
//
// It never exits the process. A refusal (an incomplete identity wiring, a nil
// store, a service that does not build, an ABS surface the store
// cannot serve) comes back as an error naming the cause, and the server it had
// begun to build is released first (ReleaseUnstarted), so the caller's own
// teardown finds nothing half-built. The server is nil with an error.
func NewServer(store database.Store, opts ...ServerOption) (*Server, error) {
	var so serverOptions
	for _, o := range opts {
		o(&so)
	}
	log := so.log
	// Set Gin to release mode (production) unless debug flag is set.
	// In release mode, Gin suppresses route-registration logging and uses optimized
	// middleware. See MED-9 in fable5-review-findings.md.
	if !isDebugMode() {
		gin.SetMode(gin.ReleaseMode)
	}

	router := newBaseRouter()

	// Trust no proxy headers. Without this, Gin honors X-Forwarded-For from any
	// source, so c.ClientIP() can be spoofed — bypassing every per-IP rate
	// limiter (bootstrap, login throttle) by cycling the header (pen-test
	// finding HIGH-2). Production is reached through a Cloudflare tunnel whose
	// connectors (cloudflared) run on other LAN hosts and connect to the
	// service from their own private addresses, so c.ClientIP() is a
	// connector's address for every tunnel request and a per-IP limiter on it
	// alone is one bucket shared by every visitor. Proxy headers
	// (X-Forwarded-For, CF-Connecting-IP) are still not trusted globally,
	// because the service cannot prove on its own that any given request came
	// through the tunnel rather than from a direct caller who set them. A route
	// that needs the real client address opts in through visitorThrottleKey, which
	// believes CF-Connecting-IP only when it can be attributed to Cloudflare:
	// the peer is an address configured as a tunnel connector
	// (TUNNEL_CONNECTOR_ADDRS), or the request carries a verified Access
	// assertion and the peer is this host. "The peer is local" or "the peer is
	// private" alone proves nothing, because anything that reaches the port
	// can set the header. Otherwise it keys on the peer's own address, whatever
	// headers it sends; a request from a configured connector or this host
	// with no trusted header skips the invite per-client limit (the bootstrap
	// limiter keys it on one fixed shared key). Invite
	// routes bypass Access, so the deploy must set TUNNEL_CONNECTOR_ADDRS to
	// every connector's address to get a
	// per-client limit there. If a trusted reverse proxy with a fixed address
	// is ever added, replace nil with its CIDR allowlist,
	// e.g. router.SetTrustedProxies([]string{"192.0.2.0/24"}).
	if err := router.SetTrustedProxies(nil); err != nil {
		slog.Warn("failed to disable trusted proxies", "err", err)
	}

	// The perimeter (peer allow-list and client address, request ID, tracing
	// and the HTTP metrics, recovery, the access log, security headers, CORS,
	// cross-origin protection, the Basic gate, compression, the /api rate
	// limit) runs in core's stages around the kernel's router (05-http-api
	// §4.2, R1-17, F3-07 e4): every request passes it before this engine sees
	// it. The Basic gate is stage 8, installed from books' mount
	// (LegacyBasicGate); this engine has no gate of its own.
	//
	// First: marks the request for the perimeter shim (perimeter_shim.go),
	// so a response this engine writes is told apart from one core's router
	// writes itself.
	router.Use(perimeterSeen())
	// Under core identity (WithIdentity) the request is marked before any
	// route-level middleware or handler runs, so every adopted site sees the
	// mode; without it nothing is bound and HEAD's chain decides.
	if so.identity != nil {
		if err := so.identity.Validate(); err != nil {
			return nil, fmt.Errorf("NewServer: identity wiring is incomplete: %w", err)
		}
		router.Use(so.identity.Bind())
	}
	if basicGateHookForTest != nil {
		router.Use(basicGateHookForTest)
	}
	// Keeps the connection's own writer for setBodyReadDeadline (the
	// accept-invite body read deadline), reached through core's writers'
	// Unwrap.
	router.Use(captureRawResponseController())

	// internal/metrics' families are registered on the App's Provider by
	// AttachMetrics (books.Attach, after app.New), never on the default
	// registry (05-metrics §6, R1-15).

	if store == nil {
		return nil, errNewServerNilStore
	}
	// The store is handed to everything below as it is: the service registry
	// (Override("store", ...)), the services constructed inline, the scanner,
	// the file-I/O pool, the extra-ops registrar and the Deluge importer
	// adapter. There is exactly one store object for the life of the server.
	// Search indexing does not wrap it: installSearchObserver (below) installs
	// the server's database.ChangeObserver on it, which sees every write the
	// store commits, whoever made it.
	bgCtx, bgCancel := context.WithCancel(context.Background())
	flightRec := newFlightRecorder(log)
	server := &Server{
		startExtend:            so.extend,
		cloudflareHTTP:         so.cloudflareHTTP,
		store:                  store,
		restoreChanges:         store,
		bgCtx:                  bgCtx,
		bgCancel:               bgCancel,
		flight:                 flightRec,
		traceSnap:              flightRec,
		shutdownArmed:          make(chan struct{}),
		opsV3Closing:           make(chan struct{}),
		stopped:                make(chan struct{}),
		streamsClosing:         make(chan struct{}),
		router:                 router,
		identity:               so.identity,
		accessVerifier:         so.accessVerifier,
		accessAllowList:        so.accessAllowList,
		tasksOnCore:            so.tasksOnCore,
		taskClient:             so.taskClient,
		taskRows:               so.taskRows,
		audiobookUpdateService: NewAudiobookUpdateService(store),
		authorSeriesService:    audiobookspkg.NewAuthorSeriesService(store),
		importService:          importer.NewImportService(store),
		// MAYDEPLOY-I4: caches were bounded only by 24h TTL and could grow
		// to hundreds of thousands of entries (estimated 0.5–1.5 GB) on heavy
		// use. Cap entry count via LRU; defaults are conservative starting
		// points — watch cache_evictions_total{reason="capacity"} in prod.
		dedupCache: cache.NewWithLimit[gin.H]("dedup", 24*time.Hour, 1000),
		// listTTL, not 24h: see the listTTL doc comment. Generation keying is
		// what actually retires stale library pages; the TTL is the backstop.
		listCache:    cache.NewWithLimit[gin.H]("list", listTTL, 2000),
		facetsCache:  cache.NewWithLimit[gin.H]("facets", 24*time.Hour, 100),
		authorsCache: cache.NewWithLimit[*audiobookspkg.AuthorWithCountListResponse]("authors", 24*time.Hour, 1),
		seriesCache:  cache.NewWithLimit[*audiobookspkg.SeriesWithCountsResponse]("series", 24*time.Hour, 1),
		// olService is built by buildServices; adoptServices sets it.
		diagnosticsService: diagnostics.NewService(store, nil),
		changelogService:   activity.NewChangelogService(store),
	}
	// fail is every refusal below this point: the half-built server is torn
	// down the way a built-but-never-started one is (bgCtx cancelled and its
	// goroutines waited for, the search observer and the authority provider
	// detached), and the cause goes back to the caller.
	fail := func(err error) (*Server, error) {
		server.ReleaseUnstarted()
		return nil, err
	}
	// Observe the store's writes BEFORE anything can write: the observer feeds
	// the search result cache and the rename fan-out's index marks. Book-row
	// and tag writes reach the index through the marks their own batch stages
	// (searchindex.Stager), not through the observer.
	//
	// Until 2026-09-13 indexing was a store decorator built in Start, after the
	// registry had already captured the bare store, so every registry service
	// (audiobooks, metafetch, merge, every plugin op) wrote books that were
	// never re-indexed. The decorator was later moved here, and then removed
	// (07-S3): an observer on the store cannot be bypassed by holding the
	// wrong reference to it.
	server.searchIndex = searchindex.NewSearcher(so.bookIndex)
	server.ai = so.ai
	server.bookEvents = so.bookEvents
	if server.bookEvents == nil {
		// Never a nil interface: the quarantine service and the iTunes import
		// call it unconditionally, as they called HEAD's always-built bus.
		server.bookEvents = topics.NewCorePublisher(nil, nil, logger.FromSlog(so.log))
	}
	// The scan's AI phase and maintenance.cover-text-read reach books' AI
	// layer through these package hooks, as the scan hooks are installed
	// below. A nil interface (not a typed nil) without a layer.
	if so.ai.Layer != nil {
		scanner.SetAIParser(so.ai.Layer)
		maintenanceplugin.SetCoverTextLayer(so.ai.Layer)
	} else {
		scanner.SetAIParser(nil)
		maintenanceplugin.SetCoverTextLayer(nil)
	}
	server.bookIndexMarks = so.bookIndexMarks
	server.installSearchObserver()
	// The authority lists as person evidence for authorcredit, behind
	// authority_evidence_enabled (read per resolve under the config read
	// lock; off answers authority.Empty()). Snapshots load from the bare
	// store in the background, enrolled in bgWG and cancelled with the
	// server, so Shutdown waits for a load before Pebble closes. Credit
	// resolution reaches them through authorcredit.SetAuthorityProvider
	// (released in Shutdown), not through a capability on the store.
	server.authorityEvidence = newAuthorityEvidence(bgCtx, store, config.AuthorityEvidenceEnabled, server.bgWG.Go)
	server.releaseAuthorityProvider = authorcredit.SetAuthorityProvider(authorityEvidenceProvider{server.authorityEvidence})
	// Wire the scanner package's local store so its free helpers
	// (createBookFilesForBookWithAudio, saveBookToDatabase, ProcessBooksParallel
	// inline DB calls) no longer reach for database.GetGlobalStore
	// (SERVER-GLOBAL-STORE-AUDIT phase 7). The indexing store, so books a scan
	// creates or updates reach search.
	scanner.SetStore(store)

	// The ops registry and its event hub are constructed here and the rest of
	// the services by buildServices (services.go), in one explicit sequence
	// (R3-05 replaced the service container).
	regCtx := context.Background()
	opHub := opsregistry.NewEventHub()
	server.opHub = opHub
	// A nil logger is slog.Default(), the logger HEAD's init() registration
	// gave the registry.
	opRegistry, err := opsregistry.NewService(store, log, opHub)
	if err != nil {
		return fail(fmt.Errorf("NewServer: ops registry: %w", err))
	}
	server.opRegistry = opRegistry
	svcs, err := buildServices(serviceInputs{
		store:         store,
		cfg:           &config.AppConfig,
		layer:         so.ai.Layer,
		events:        server.bookEvents,
		ops:           opRegistry,
		activityStore: activityStoreOverrideForTest,
		extend:        so.extend,
	})
	if err != nil {
		return fail(fmt.Errorf("NewServer: build services: %w", err))
	}

	// Load the HNSW snapshot BEFORE PostInit so dedup.Engine.PostInit can detect
	// the populated store and skip HydrateChromem. Loading after PostInit caused a
	// crash loop: HydrateChromem re-inserted all ~38K existing keys into the
	// already-populated graph, triggering a nil-deref in coder/hnsw v0.6.1 when
	// Delete+Add violates the per-layer node invariant (HNSW-CRASH-2026-06-18).
	//
	// With books' derived builds (F7-09 ruling R27) an HNSW store's import
	// waits for the kernel's Run step (3a) instead (LoadVectorANN, from books'
	// derived hnsw index's Load): the marker records the embedding model the
	// rows were classified against, and that model is the router's, which
	// resolves only once the kernel has loaded the integration instances, at
	// the end of P6, after this constructor ran. PostInit then wires the
	// store empty (dedup.Engine.DeferANNLoad), so the crash above cannot
	// happen either way.
	if config.AppConfig.DatabasePath != "" {
		hnswDir := database.HNSWSnapshotDir(config.AppConfig.DatabasePath)
		server.hnswPersistDir = hnswDir
		if so.derivedBuilds && hnswVectorStore(svcs.vectorANN) != nil {
			server.hnswLoad = &deferredHNSWLoad{}
			svcs.dedup.DeferANNLoad()
		} else {
			if so.extend != nil {
				// One opaque read of the snapshot, scaling with the embedding
				// count: its own step between two services' PostInit.
				so.extend("hnsw snapshot import")
			}
			importHNSWSnapshot(svcs.vectorANN, svcs.embeddingStore, svcs.dedup, hnswDir)
		}
	}

	if so.derivedBuilds {
		svcs.dedup.DeferHydrateToBuild()
	}
	if err := svcs.postInit(regCtx, so.extend); err != nil {
		return fail(fmt.Errorf("NewServer: services postinit: %w", err))
	}
	server.adoptServices(svcs)
	server.wireOpRegistry()
	// The operations registry resolves its ops v3 run state from the store it
	// was built with, through any decorator's Unwrap chain. If that
	// lookup misses on a Pebble-backed server, every v3 path (stopping runs,
	// the boot sweep, requeue successors) silently degrades to "no record".
	// Refuse to construct such a server instead: return the error, as for a
	// nil store above.
	if err := opRegistryRunStateGate(database.AsPebbleStore(store), server.opRegistry); err != nil {
		return fail(fmt.Errorf("NewServer: %w", err))
	}
	server.initSearchResultCache()
	server.registerPebbleMetricsSources()

	// Propagate rootDir into the store so LibraryStats can split organized vs unorganized.
	store.SetRootDir(libroot.Dir())

	// The ops registry is started in Server.Start (server_lifecycle.go), with
	// the other services, where the bgCtx is available.

	// SERVER-THIN-RESIDUAL: build the ExtraOpsRegistrar before the opRegistrars
	// loop so the scheduler op's registrar (head_op_registrars_test.go, the
	// HEAD-mode test fixtures only since F5-18 step 4b) can delegate to it. The services adoptServices set are available now;
	// closures see the updated values at op run time.
	server.extraOpsRegistrar = scheduler.NewExtraOpsRegistrar(store, scheduler.ExtraOpsDeps{
		MetadataFetchService: server.metadataFetchService,
		ScanStandDown:        server,
	})

	// Every op registration path runs through registerAll. Production
	// registers no HEAD op def since the tasks flip (F5-18 step 4b); only this
	// package's HEAD-mode test fixtures add registrars. Failures are collected, and Start() refuses to come up
	// with any (see opRegistrationErrs).
	server.opRegistrationErrs = append(server.opRegistrationErrs, registerAll(server, server.opRegistry)...)

	// Batch organize locks a protected original together with its library
	// copy, resolved exactly as the single-book organize resolves it.
	if server.organizeService != nil {
		server.organizeService.ResolveLibraryCopy = server.organizeLibraryCopyResolver()
	}

	// Organize collision hook stays inline because it uses serverOrganizeHooks
	// which captures *Server (bgCtx + bgWG + cross-service helpers). Moving
	// it requires further decoupling — tracked under SERVER-LIFECYCLE-FLIP.
	if server.dedupEngine != nil {
		server.organizeService.SetOrganizeHooks(&serverOrganizeHooks{server: server})
		slog.Info("Organize collision hook wired via OrganizeService")
	}

	// --- Managed tool lifecycle ---
	// Wire ToolRegistry, EmbedQueue, and HNSW persist dir. This block runs
	// after adoptServices so server.embedClient is already populated. The
	// binaries (fpcalc, the Ollama daemon) are looked up on disk by
	// StartHook (resolveTools): NewServer touches no file (06 §6.4.1).
	{
		toolsCfg := &config.AppConfig.Tools
		server.toolRegistry = tools.NewToolRegistry(toolsCfg)

		// Register known tools with their latest releases.
		if rel, ok := tools.LatestRelease("ollama"); ok {
			server.toolRegistry.Register(tools.ToolDef{Name: "ollama", Release: rel})
		}
		if rel, ok := tools.LatestRelease("fpcalc"); ok {
			server.toolRegistry.Register(tools.ToolDef{Name: "fpcalc", Release: rel})
		}
		// ffmpeg has no managed release; registering it lets the registry
		// resolve it (system mode, PATH) for fingerprint.ResolveWindowTools,
		// and lists it in /tools status alongside fpcalc.
		server.toolRegistry.Register(tools.ToolDef{Name: "ffmpeg"})

		// Wire embed queue with debounce drain.
		server.embedQueue = tools.NewEmbedQueue(tools.EmbedQueueConfig{
			Capacity:      10_000,
			Debounce:      time.Duration(toolsCfg.OllamaDebounceMin) * time.Minute,
			AllowPeriodic: toolsCfg.AllowPeriodicOllama,
			DrainFn:       server.drainEmbedQueue,
		})

		// Set HNSW persist directory alongside the main database.
		if config.AppConfig.DatabasePath != "" {
			server.hnswPersistDir = database.HNSWSnapshotDir(config.AppConfig.DatabasePath)
		}

		// Wire dedup plugin tool registry so Ollama-gated ops check availability.
		if svcs.dedupPlugin != nil {
			svcs.dedupPlugin.SetToolRegistry(server.toolRegistry)
		}
		// Wire the acoustid plugin's tool registry so acoustid.window-backfill
		// resolves fpcalc and ffmpeg (and stamps their versions) through it.
		if svcs.acoustidPlugin != nil {
			svcs.acoustidPlugin.SetToolRegistry(server.toolRegistry)
		}
	}

	// A dedup.signals save starts its re-band on core (F5-18 step 4b).
	if svcs.dedupPlugin != nil {
		server.wireDedupRescoreStarter(svcs.dedupPlugin)
	}

	// The metafetch ASIN backfill queue starts core runs (F5-18 step 4b).
	if svcs.metafetchPlugin != nil {
		server.wireASINBackfillQueue(svcs.metafetchPlugin)
	}

	// Remote fingerprint worker API (windowed-fingerprint PR 6): its routes
	// reach the lease manager the acoustid plugin owns. Left nil (every
	// worker route 503s) when the plugin is not registered.
	if acoustidPlug := svcs.acoustidPlugin; acoustidPlug != nil {
		server.fpWorkerHub = acoustidPlug.WorkerHub()
		// The window backfill and the hub yield to a running library.scan.
		if probe := server.libraryScanProbe(); probe != nil {
			acoustidPlug.SetLibraryScanProbe(probe)
		}
	}

	// The embedding backfill starts after the listener (afterListen,
	// startEmbeddingBackfill), not here: it writes its marker, and the
	// constructor commits no write (05-storage §5S.4 step 12).

	// The file I/O pool is a Server field. (Hub A, the SSE event hub, and the
	// books.changed coalescer that fed it are gone: books publishes
	// books.book.changed.v1 on core's bus, module.go.)
	server.fileIOPool = NewFileIOPool(4)
	server.fileIOPool.SetStore(store)

	// ScanEnqueuer stays inline: OrganizeService lives in this package and
	// ScanEnqueuer captures server.opRegistry.
	server.organizeService.ScanEnqueuer = func(ctx context.Context) error {
		_, err := server.opRegistry.EnqueueOp(ctx, "library.scan", nil)
		return err
	}

	server.importService.SetDedupEngine(server.dedupEngine)
	// M4: wire the UOS registry so the importer can enqueue dedup.check-book
	// when DedupOnImportViaScheduler is enabled in config (default false).
	server.importService.SetRegistry(server.opRegistry)
	if server.metadataFetchService != nil && server.opRegistry != nil {
		server.metadataFetchService.SetOpEnqueuer(server.opRegistry)
	}

	// Register file-op recovery handler (a closure over the server, so recovery reaches its metadata service)
	registerFileOpRecoveries(func() fileWorkRecoverer {
		// A nil *metafetch.Service must come back as a nil interface, not a
		// typed nil the recovery's own nil check would miss.
		if server.metadataFetchService == nil {
			return nil
		}
		return server.metadataFetchService
	})

	// Activity-service fan-out into metafetch / audiobook / scanner
	// happens in services.postInit.
	// What's left in this block is genuinely server-internal:
	// scanner.SetScanHooks (process-global) and the startup-record entry.
	if server.activityService != nil {
		// activityWriter is started with the other services in Server.Start. The slog default and the stdlib log
		// output are the App's pipeline (app.InstallProcessDefaults); books
		// taps the pipeline into the writer (Writer.Feed, R1-18), so this
		// block installs no second default logger.

		// Task 16: Scanner → activity log (via ScanHooks interface)
		scanner.SetScanHooks(&serverScanHooks{
			activityService: server.activityService,
			dedupFn:         server.fireDedupOnImport,
		})

		// Record server startup in activity log -- DEFERRED. This is the
		// only activity write on the path to the HTTP listener, and it must
		// not wait on the store: on 2026-09-14 it was the first SQLite
		// write after a deploy, hit a multi-GB WAL left by an interrupted
		// compaction, and ran the entire checkpoint synchronously, holding
		// the listener closed for ~6 minutes. It is queued here and written
		// by a background goroutine once Start has started the listener
		// (Service.StartDeferredFlush); shutdown flushes it if the process
		// stops first.
		server.activityService.RecordDeferred(database.ActivityEntry{
			Tier:    "debug",
			Type:    "system",
			Level:   "info",
			Source:  "server",
			Summary: "Server started, activity log initialized",
		})
		slog.Info("Activity log service initialized and recording")
	}

	// Wire post-scan auto-quarantine hook.
	server.scanService.PostScanFn = server.quarantineSvc.AutoQuarantineFailedScans

	// Wire post-folder auto-organize hook (breaks scanner→organizer import cycle).
	server.scanService.AutoOrganizeFn = server.autoOrganizeScannedBooks

	// Keep scans off files of torrents still below 100% (process-global, like
	// SetScanHooks): the scanner takes the lookup, not a download client.
	scanner.SetUnfinishedDownloadsSource(delugeUnfinishedDownloads)

	// Note: the search index is opened in Start(), not here, so
	// tests that construct a Server without calling Start don't
	// leak Bleve file handles.

	// Initialize the protected-path cache. The cache merges Deluge save_paths
	// (fetched lazily on first IsProtected call) with any static prefixes from
	// config.ProtectedPaths. If Deluge is not configured, the cache still works
	// for the static paths (e.g. iTunes library root).
	{
		dc := deluge.GetClient()
		server.protectedPathCache = deluge.NewProtectedPathCache(dc, libroot.ProtectedPathList())
		slog.Info("ProtectedPathCache initialized ( static extra paths)", "count", len(libroot.ProtectedPathList()))

		// Wire the pre-flight safe-write guard into the metadata package so that
		// all taglib writes (metadata apply, single-tag patch) check for Deluge-
		// protected paths before writing. No Importer: a protected path is
		// refused (ErrProtectedPathWrite), never copied into RootDir.
		deps := tagger.SafeWriteDeps{ProtectedCache: server.protectedPathCache}
		metadata.SetSafeWriteDeps(deps)
		// RenameFiles and the in-place organize never move a protected file
		// (Deluge seeding, the iTunes library), and move nothing while the
		// Deluge list has not loaded: an unloaded list reports every seeding
		// file unprotected. The two refusals are told apart, because only the
		// first is about the file; a protected file is reported as protected
		// even while the list is down.
		organizer.SetRenameSourceGuard(server.renameSourceVerdict)
		// Every package-level tag write (the book PATCH write-back, tag
		// reverts, the organizer's rename, single-tag fixes) records the file's
		// new hashes on its book_file row, looked up by path.
		metadata.SetBookFileHashStore(store)
		slog.Info("metadata.SetSafeWriteDeps wired (Deluge pre-flight guard active)")

		// Also wire into the metafetch service so cover-art embeds use the guard.
		server.metadataFetchService.SetSafeWriteDeps(deps)

		// The outcome ledger and the file-event ledger, both over the one Pebble
		// handle. A store without one (a mock) leaves them off: recording is a
		// no-op, never an error. FileEventTagsWritten was never emitted in
		// production before SetProvenance: no caller set the write's Provenance.
		if ledger := outcomes.NewFromStore(store, outcomeLedgerOptions()...); ledger != nil {
			server.outcomeLedger = ledger
			server.metadataFetchService.SetOutcomes(ledger)
		}
		if ps := database.AsPebbleStore(store); ps != nil {
			server.metadataFetchService.SetProvenance(ps)
		}

		// Every apply's file work (single-book, batch, auto-fetch and their
		// restart replays) takes the process-wide path lock itself, on the path
		// it is about to write, so none of them -- nor the bulk write-back,
		// which shares writeBackPathLocks -- touch one set of files at once.
		// Auto-fetch's file work also goes through the file-I/O pool.
		server.metadataFetchService.SetPathLocker(writeBackPathLocks.lock)
		// Operation reverts move files back and rewrite tags; they take the
		// same table, so a revert never races a write-back on one path.
		audiobookspkg.SetRevertPathLocker(writeBackPathLocks.lock)
		// Extra per-file tag writers within one book take free slots of the
		// same process-wide gate every write-back op acquires, non-blocking,
		// so overlapping ops never exceed maxWriteBackWorkers writers.
		server.metadataFetchService.SetFileWriteGate(writeBackFileGate.tryAcquire)
		// Organize's version creation holds the version-group key from the
		// same table, the key metafetch looks library copies up and makes them
		// under, so neither finds or makes a copy while the other is making one.
		if server.organizeService != nil {
			server.organizeService.VersionGroupLocker = writeBackPathLocks.lock
		}
		server.metadataFetchService.SetFileWorkScheduler(newAutoFetchScheduler(
			func() *FileIOPool { return server.fileIOPool }))
		slog.Info("metafetch.Service.SetSafeWriteDeps wired (cover embed guard active)")
	}

	// The local author-catalog blocking stage's matcher (B1/B2). Installing it
	// changes nothing: the search runs it only while
	// metadata_fetch.catalog_stage is on, which ships off.
	wireCatalogStage(server.metadataFetchService, store)

	if err := server.setupRoutes(); err != nil {
		return fail(fmt.Errorf("NewServer: routes: %w", err))
	}

	return server, nil
}

// resolveTools looks the managed binaries up on disk, once, at the start
// (StartHook), never in NewServer, which touches no file (06 §6.4.1): fpcalc
// for the fingerprint package, and the Ollama binary the daemon runs (only
// when its mode is not disabled). A tool that is not found leaves its feature
// off, as before.
func (s *Server) resolveTools() {
	if s.toolRegistry == nil {
		return
	}
	if fpcalcPath, err := s.toolRegistry.Resolve("fpcalc"); err == nil {
		fingerprint.SetResolvedFpcalcPath(fpcalcPath)
	} else {
		slog.Info("fpcalc: not available via registry, fingerprinting disabled", "reason", err)
	}
	toolsCfg := &config.AppConfig.Tools
	if toolsCfg.Ollama.Mode == tools.ToolModeDisabled {
		return
	}
	if ollamaBin, err := s.toolRegistry.Resolve("ollama"); err == nil {
		s.ollamaDaemon.Store(tools.NewOllamaDaemon(tools.OllamaDaemonConfig{
			BinPath: ollamaBin,
			PIDFile: toolsCfg.ManagedDir + "/ollama.pid",
			Port:    11434,
		}))
	}
}

// deferSweeper records a route's rate limiter, whose idle sweeper StartHook
// starts on bgCtx (NewServer starts no goroutine, 06 §6.4.1). Until then an
// idle key is reclaimed by the limiter's entry bound or refreshed on its next
// lookup (IPRateLimiter.AllowKey).
func (s *Server) deferSweeper(l *servermiddleware.IPRateLimiter) {
	s.sweepers = append(s.sweepers, l)
}

// drainEmbedQueue is the EmbedQueue DrainFn: ensures Ollama is running,
// signals the embedding backfill, then stops Ollama when idle.
func (s *Server) drainEmbedQueue(ctx context.Context) error {
	if d := s.ollamaDaemon.Load(); d != nil {
		if err := d.EnsureRunningOrAdopt(ctx); err != nil {
			return fmt.Errorf("drain embed queue: start ollama: %w", err)
		}
		defer d.StopWhenIdle(ctx) //nolint:errcheck
	}
	return nil
}

// safeWriteDeps builds a tagger.SafeWriteDeps from the server's wired
// dependencies. Used by movement_atom_cleanup and any other server-package
// code that calls tag-writing functions directly (outside the metadata
// package path that has its own package-level deps).

// serverScanHooks implements scanner.ScanHooks, bridging scanner
// callbacks to the server's activity service and dedup engine.
type serverScanHooks struct {
	activityService *activity.Service
	dedupFn         func(bookID string)
}

// serverOrganizeHooks implements organizer.OrganizeHooks, bridging
// collision callbacks to the server's dedup engine.
type serverOrganizeHooks struct {
	server *Server
}

// fireDedupOnImport runs the dedup engine's Layer 1 + Layer 2 checks for
// a freshly created book, in a bgWG-tracked goroutine so it doesn't
// block the caller and shutdown drains it before closing Pebble.
//
// This is the single entry point used by every CreateBook path —
// scanner imports (via ScanHooks.OnImportDedup), iTunes sync, manual
// book creation, etc. Having every create path fire the hook means new
// books get exact-match hash/ISBN/title checks against the whole
// library immediately, instead of waiting for a user-triggered Re-scan.
//
// In particular this catches the "iTunes sync creates a parallel row
// for a book we already have under audiobook-organizer/" bug — the
// Layer 1 file-hash check fires inside CheckBook, sees the match, and
// records a pending dedup candidate that surfaces in the UI.
//
// Safe to call even when the dedup engine is disabled — it's a no-op.

// Start starts the HTTP server

// perm returns a Gin middleware that checks the calling user has the
// given permission. It's a thin wrapper around RequirePermission from
// the middleware package, curried with the server's Store. Used inline
// in route registration: `protected.GET("/path", s.perm(P), s.handler)`.

// setupRoutes configures all the routes

// filesCommonDir finds the common parent directory of all BookFile file paths.

// isProtectedPath returns true if the given file path is under an import path
// or the iTunes library folder. Files in protected paths must NEVER be moved,
// renamed, or deleted — only hardlinked or copied to the organized library.

// loadDismissedDedupGroups loads the set of dismissed dedup group keys from user preferences.

// --- User tag handlers ---

// ---- Work handlers ----

// extractSeriesNameForDedup tries to extract the actual series name from patterns like
// "Book Title: Series Name" or "Series Name, Book 3". Returns the suggested
// series name and whether a suggestion was made.

// seriesPrunePreviewGroup describes a duplicate group or orphan for the preview endpoint.
type seriesPrunePreviewGroup struct {
	Name        string `json:"name"`
	CanonicalID int    `json:"canonical_id"`
	MergeIDs    []int  `json:"merge_ids"`
	BookCount   int    `json:"book_count"`
	Type        string `json:"type"` // "duplicate" or "orphan"
}

// seriesPrunePreviewResult holds the dry-run result.
type seriesPrunePreviewResult struct {
	Groups         []seriesPrunePreviewGroup `json:"groups"`
	DuplicateCount int                       `json:"duplicate_count"`
	OrphanCount    int                       `json:"orphan_count"`
	TotalCount     int                       `json:"total_count"`
}

// computeSeriesPrunePreview builds the preview of what a series prune would do.

// Version Management Handlers

// extractTitleFromSegmentFilename tries to extract a meaningful book title
// from a segment filename like "01 ASoIaF 1 - A Game of Thrones.m4b".

// reassignExternalIDsForFiles moves external ID mappings (iTunes PIDs) from
// sourceBookID to targetBookID for the given files. It matches by file_path or
// ITunesPersistentID on the external_id_map entries.

// GetDefaultServerConfig returns default server configuration

// Author alias handlers

// --- AI Scan Pipeline Handlers ---

// --- Preview Rename & Metadata Writeback Handlers ---

// --- Preview Organize & Single-Book Organize Handlers ---

// markDuplicatesFlaggedDirty marks the duplicates_flagged quick-query cache
// entry dirty. Called from dedup handlers (dismiss, scan upsert) so the count
// is recomputed on the next menu open rather than staying stale.
func (s *Server) markDuplicatesFlaggedDirty(reason string) {
	if s.Ops() == nil {
		return
	}
	type quickQueryDirtier interface {
		MarkQuickQueryDirty(id, reason string)
	}
	if qd, ok := database.AsCapability[quickQueryDirtier](s.Ops()); ok {
		qd.MarkQuickQueryDirty("duplicates_flagged", reason)
	}
}

// The scan and import run boundaries own the point. This hook can run
// many times inside a single scan and must never take its own.
func scanAutoOrganizeEnabled() bool { return config.AppConfig.AutoOrganize }

type skipAutoOrganizeKey struct{}

// withoutAutoOrganize marks a scan run whose books the hook below leaves where
// they are (processParams.SkipOrganize).
func withoutAutoOrganize(ctx context.Context) context.Context {
	return context.WithValue(ctx, skipAutoOrganizeKey{}, true)
}

func autoOrganizeSkipped(ctx context.Context) bool {
	skip, _ := ctx.Value(skipAutoOrganizeKey{}).(bool)
	return skip
}

// scannedBookRow is the library row of a scanned book, nil when it has none. A
// book of several files is stored under its folder once it has file rows, but
// the scan hands an unchanged one over under its first file, where no book is
// stored; its row is then the owner of that file.
func (server *Server) scannedBookRow(b *scanner.Book) (*database.Book, error) {
	row, err := server.store.GetBookByFilePath(b.FilePath)
	if err != nil || row != nil || len(b.SegmentFiles) < 2 {
		return row, err
	}
	file, err := server.store.GetBookFileByPath(b.SegmentFiles[0])
	if err != nil || file == nil || file.BookID == "" {
		return nil, err
	}
	return server.store.GetBookByID(file.BookID)
}

// autoOrganizeScannedBooks is the post-scan auto-organize hook, wired to
// scanService.AutoOrganizeFn. It is a named method rather than an inline
// closure so it can be tested: as a closure it was unreachable from any test,
// which is how it ran its own incorrect copy of the organize database logic for
// as long as it did.
// autoOrganizeBackfillLockWait bounds, in total, the auto-organize hook's
// wait for books another run holds before it backfills their file row. A var
// so tests can shorten it.
var autoOrganizeBackfillLockWait = 90 * time.Second

// autoOrganizeNow is the clock the hook ages a book by. A var so tests can
// make a book old: CreateBook stamps created_at itself.
var autoOrganizeNow = time.Now

func (server *Server) autoOrganizeScannedBooks(ctx context.Context, books []scanner.Book, l logger.Logger) {
	if len(books) == 0 {
		return
	}
	if autoOrganizeSkipped(ctx) {
		l.Info("Auto-organize skipped for %d scanned books: this run was started with skip_organize", len(books))
		return
	}
	if !scanAutoOrganizeEnabled() || libroot.Dir() == "" {
		if config.AppConfig.AutoOrganize {
			l.Warn("Auto-organize enabled but root_dir not set")
		}
		return
	}
	// Resolve the scanned books to IDs and hand them to the REAL organize
	// pipeline. This hook used to run its own: OrganizeOneBook (which does
	// the file operation and NO database work at all) followed by a
	// hand-written FilePath update.
	//
	// That hand-written half was wrong in three ways, and PerformOrganize
	// has been getting all three right the whole time:
	//
	//   - It never created the organized VERSION row. organizeBooksHeld routes
	//     an out-of-root book to CreateOrganizedVersion, which creates a row
	//     for the organized copy, clones its BookFiles using paths from the
	//     same planner the copy used, version-links the two, and marks the
	//     original non-primary. Auto-organize instead repointed the single
	//     row at the copy and left the source untracked on disk -- to be
	//     rediscovered and version-linked by a LATER scan, by hashing, for a
	//     relationship that was known here.
	//   - It never transitioned LibraryState. ApplyOrganizedFileMetadata
	//     does not set it (checked, not assumed), so an auto-organized book
	//     stayed "imported" forever and never reached "organized" or
	//     "organized_source".
	//   - It wrote no OperationChange rows, so auto-organize was not
	//     undoable while the manual path was.
	//
	// Request.BookIDs already means "only organize these books", so the
	// scoping this hook needs costs nothing. PerformOrganize takes no
	// database archive, so running it per scan batch costs no backup.
	ids := make([]string, 0, len(books))
	// Counted, not just skipped. "Auto-organize complete: 0 organized" told
	// an operator nothing about WHY zero — on 2026-08-11 it hid 588
	// multi-file routing failures and 3,194 occupied-target collisions.
	var lookupErrors, notInDB, backfilledFiles, backfillBusy, leftUnplaced int
	// holdBackfill takes one book's lock for the book_file backfill below:
	// a try first, then a wait under one deadline shared by the whole loop
	// (autoOrganizeBackfillLockWait), so busy books cost that bound once.
	var waitCtx context.Context
	var waitCancel context.CancelFunc
	defer func() {
		if waitCtx != nil {
			waitCancel()
		}
	}()
	holdBackfill := func(id string) (func(), bool) {
		if rel, ok, err := booklock.TryHold(ctx, id); err == nil && ok {
			return rel, true
		} else if err != nil {
			return nil, false
		}
		if waitCtx == nil {
			waitCtx, waitCancel = context.WithTimeout(ctx, autoOrganizeBackfillLockWait)
		}
		rel, err := booklock.Hold(waitCtx, id)
		return rel, err == nil
	}
	for i := range books {
		if l.IsCanceled() {
			break
		}
		dbBook, err := server.scannedBookRow(&books[i])
		if err != nil {
			// A lookup ERROR and a book that genuinely is not in the DB are
			// different things, and collapsing them into one bare `continue`
			// hid both. Count and log them separately.
			lookupErrors++
			if lookupErrors <= 10 {
				l.Warn("Auto-organize: DB lookup failed for %s: %v", books[i].FilePath, err)
			}
			continue
		}
		if dbBook == nil {
			notInDB++
			continue
		}
		if database.IsInTrash(dbBook) || dbBook.IsRetired() {
			// The scan hands over the books it left alone too. Nothing is
			// written to a trashed or merged-away one, not even a missing file
			// row, and it gives no files to a library copy.
			continue
		}
		if !organizer.AwaitsFirstPlacement(dbBook) {
			// Nor to one that is hidden or was organized before. It is still
			// handed on: files that arrived late go to its library copy, and
			// the organize filter makes no new copy of it.
			ids = append(ids, dbBook.ID)
			continue
		}
		if !organizer.ScanMayPlace(dbBook, autoOrganizeNow()) {
			leftUnplaced++
			continue
		}
		// A book outside RootDir with no book_files is SKIPPED by
		// FilterBooksNeedingOrganization ("rely on book_files to determine
		// readiness"). The scan path only creates book_files for DIRECTORY and
		// MULTI-FILE books -- createBookFilesForBookWithAudio is never called for a
		// genuinely single-file book -- so without this, handing work to the
		// real pipeline would silently stop auto-organizing every single-file
		// book. The old hand-rolled path bypassed that filter entirely, which
		// is the only reason it appeared to work.
		//
		// The row is accurate data: the book has exactly this one file. The
		// durable fix is for the SCAN to give every book its book_files rather
		// than the organize hook backfilling them here; filed in todo.d.
		//
		// The row is written under the book's lock (internal/booklock), as
		// the organize that follows writes the book: the scan declares the
		// book's rows per item. A book another run holds past the shared
		// bound is still handed to the organize, which skips it (no file row)
		// or locks it itself.
		release, held := holdBackfill(dbBook.ID)
		if held {
			ensured, eerr := server.ensureSingleFileBookFile(dbBook)
			release()
			if eerr != nil {
				l.Warn("Auto-organize: could not ensure book_file for %s: %v (it will be skipped by the organize filter)", dbBook.Title, eerr)
			} else if ensured {
				backfilledFiles++
			}
		} else {
			backfillBusy++
		}
		ids = append(ids, dbBook.ID)
	}
	if leftUnplaced > 0 {
		l.Info("Auto-organize: %d older book(s) without a library copy were left where they are; organize them by hand to copy them", leftUnplaced)
	}
	if backfillBusy > 0 {
		l.Info("Auto-organize: %d book(s) were held by another job, so their file row was not checked; the next scan of them does", backfillBusy)
	}

	if len(ids) == 0 {
		l.Info("Auto-organize complete: 0 organizable, %d not in DB, %d lookup errors (of %d scanned)",
			notInDB, lookupErrors, len(books))
		return
	}

	// Inside a tracked op (library.scan, library.import, folder-auto-scan) the
	// change rows go under that op's ID, so a scan-path rename or adopt is
	// recorded (and a rename revertible) like a manual organize. The ID comes
	// from the run context: the registry's run-context decorator
	// (opRunContextDecorator) puts it there for every op, and ctx reaches
	// this hook unbroken through PerformScan -> scanFolder -> AutoOrganizeFn
	// and through folder-auto-scan's direct call. The scanner cannot read
	// this key itself (plugins/maintenance imports scanner), which is why an
	// earlier scanner-side key was never set in production: PerformScan passes
	// "" for its op ID. Outside a tracked op the ID is "" and no rows are
	// written.
	// LockBooksAgainstScan: each book is organized under its lock
	// (internal/booklock), its version group and the organized copy's id with
	// it, as library.organize does. The hook runs after the folder's books are
	// processed (ProcessBooksParallel has returned, so the scan holds none of
	// them), and a scan batch declares the books' keyed rows (metadata_cache,
	// indexes) per item: an organize write, the copy's create and the
	// primary hand-off stage those rows, so they too are written only while
	// the book is held. A book another run holds is skipped for the next
	// organize, as library.organize skips it.
	stats, err := server.organizeService.PerformOrganizeStats(ctx,
		&organizer.Request{BookIDs: ids, OperationID: maintenanceplugin.OpIDFromContext(ctx), RequireReadableAudio: true, KeepPlacedBooks: true, LockBooksAgainstScan: true}, l)
	if stats != nil {
		// Organize runs as a hook inside library.scan, so its adopt / suffix /
		// skip counts reach the operator only through the scan op's result.
		scanner.AddOrganizeTally(ctx, stats.Collisions)
	}
	if err != nil {
		if stats == nil {
			l.Error("Auto-organize could not process %d submitted books: %v", len(ids), err)
		} else if stats.Canceled {
			l.Info("Auto-organize canceled: %s", stats.AutoSummary(len(ids)))
		} else {
			l.Error("Auto-organize: %s; see organize_summary for per-book errors", stats.AutoSummary(len(ids)))
		}
		return
	}
	if stats == nil {
		l.Info("Auto-organize: no work for %d submitted books", len(ids))
		return
	}
	l.Info("Auto-organize complete: %s, %d book_file rows backfilled, %d not in DB, %d lookup errors (of %d scanned)",
		stats.AutoSummary(len(ids)), backfilledFiles, notInDB, lookupErrors, len(books))
}

// ensureSingleFileBookFile gives a single-file book the one book_file row the
// organize filter requires, and reports whether it created one.
//
// It is deliberately narrow: it does nothing when the book already has rows,
// and nothing when FilePath is not a regular file. In particular it does NOT
// go through scanner.createBookFilesForBookWithAudio, which also NORMALIZES
// Book.FilePath to the containing directory -- correct for a multi-file book,
// wrong for a single-file one, and not a side effect the organize hook should
// be triggering.
func (server *Server) ensureSingleFileBookFile(book *database.Book) (bool, error) {
	if book == nil || book.FilePath == "" {
		return false, nil
	}
	existing, err := server.store.GetBookFiles(book.ID)
	if err != nil {
		return false, err
	}
	if len(existing) > 0 {
		return false, nil
	}
	info, statErr := os.Stat(book.FilePath)
	if statErr != nil || info.IsDir() {
		// A directory book with no rows is a different problem and must not be
		// papered over with a single row pointing at the folder.
		return false, nil
	}
	ext := strings.ToLower(filepath.Ext(book.FilePath))
	bf := &database.BookFile{
		ID:               ulid.Make().String(),
		BookID:           book.ID,
		FilePath:         book.FilePath,
		OriginalFilename: filepath.Base(book.FilePath),
		Format:           strings.TrimPrefix(ext, "."),
		FileSize:         info.Size(),
		TrackNumber:      1,
	}
	// The one file IS the book, so book.Duration is this row's duration; with
	// none, a header read. Never a 0 for a readable file: ABS sums row durations.
	known := bookfileaudio.Known{SingleFileBook: true}
	if book.Duration != nil {
		known.BookDurationSec = *book.Duration
	}
	bookfileaudio.EnsureDuration(bf, known, nil)
	if cerr := server.store.CreateBookFile(bf); cerr != nil {
		return false, cerr
	}
	return true, nil
}

// registerAll runs the adapted v2 registrars (op_registrars.go) and returns
// every failure (never just the first). Production appends none since the
// tasks flip (F5-18 step 4b): core runs the native kinds, and HEAD's registry
// forwards an ID with no def to core. This package's HEAD-mode test fixtures
// append them (head_op_registrars_test.go).
// Every one of the RegisterOp call sites returns its error; this loop was once
// the single place that threw them away. The maintenance plugin (UOS-12) used
// to register here first; its HEAD defs left production at the tasks flip
// (F5-18 step 4b), and only this package's HEAD-mode test fixtures register
// them (maintenance_plugin_head_test.go).
//
// The native ops v3 bundle list (opscatalog.All) and
// the startup catalog check that read it were deleted at the F5-18 flip
// (step 4a): no bundle was ever added, and core's task registry validates
// the native kinds.
func registerAll(s *Server, reg *opsregistry.Registry) []error {
	var errs []error
	// The Repairs lane's fixers live in the maintenance plugin. Its HEAD op
	// defs are not registered: under the tasks flip core runs their native
	// kinds (F5-18 step 4b).
	s.repairFixers = maintenanceplugin.New(s).Repairs()
	for _, r := range opRegistrars {
		if err := r(s, reg); err != nil {
			slog.Error("op registrar", "err", err)
			errs = append(errs, err)
		}
	}
	return errs
}

// outcomeLedgerOptions injects the settings the outcome ledger needs: how long
// failures stay as individual rows (zero keeps the package default) and the
// library root whose text must never be stored or served. internal/outcomes
// reads no config itself.
func outcomeLedgerOptions() []outcomes.Option {
	settings := config.Snapshot // the one read of the façade; the root comes from libroot
	return []outcomes.Option{
		outcomes.WithRetentionFunc(func() outcomes.Retention {
			c := settings()
			r := outcomes.DefaultRetention()
			if c.OutcomeRecentDays > 0 {
				r.Window = time.Duration(c.OutcomeRecentDays) * 24 * time.Hour
			}
			if c.OutcomeRecentPerStage > 0 {
				r.MinRecent = c.OutcomeRecentPerStage
			}
			return r
		}),
		outcomes.WithRedactRoots(func() []string { return []string{libroot.Dir()} }),
	}
}

// DedupOnImport runs the dedup check on a newly imported book: books'
// books.book.imported.v1 subscriber calls it (F7-09). A server without a dedup
// engine does nothing.
func (s *Server) DedupOnImport(bookID string) {
	s.dedupEngine.OnBookImported(bookID)
}

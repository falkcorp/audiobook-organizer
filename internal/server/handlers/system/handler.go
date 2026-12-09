// file: internal/server/handlers/system/handler.go
// version: 1.33.1
// guid: 8475f406-df31-4286-95b0-30787397603e
// last-edited: 2026-12-07

// Package system hosts the system-level HTTP handlers extracted from the server
// package: health, status, announcements, storage, logs, activity-log,
// config get/update, the SSE event stream, backup CRUD,
// dashboard, blocked-hash CRUD, user-preference CRUD, policy-tags, and
// quick-queries.
//
// Dependencies that lived on the *Server receiver are reached through narrow
// interfaces (SystemStore, SystemService,
// PluginHealthChecker, EventStreamer, OperationLogsProvider) plus three
// injected funcs (getDiskStats, appVersion, filterReviewedAuthorGroups) that wrap
// server-package helpers / build-tagged functions / mutable package vars that
// stay in package server. As a result package system never imports package
// server.

package system

import (
	"context"
	"errors"
	"fmt"
	"os"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	"github.com/falkcorp/audiobook-organizer/internal/httputil"
	"github.com/falkcorp/audiobook-organizer/internal/policy"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
	"github.com/falkcorp/audiobook-organizer/internal/sysinfo"
	"github.com/falkcorp/mediacore/health"
	"github.com/gin-gonic/gin"
)

// Handler hosts the system-domain HTTP endpoints.
type Handler struct {
	// coreRecent reads core's recent runs as the caller (WithCoreRecentRuns).
	coreRecent func(ctx context.Context, limit int) []database.Operation
	// getStore resolves the database store lazily, at request time. The original
	// handlers read s.Ops() at call time (late binding), and a router
	// integration test (TestBlockedHashes_CRUD) swaps server.store AFTER wiring to
	// inject a mock — so snapshotting the store at wire time would capture the
	// pre-swap store and miss the mock's expectations. The provider closure
	// performs the typed-nil guard. Mirrors the operations handler's getScheduler
	// and this handler's getHub seams.
	getStore  func() SystemStore
	systemSvc SystemService
	plugins   PluginHealthChecker
	// configFacade resolves the config Facade at request time; nil is
	// config.Current. configAtoms is Actor.Can's atom lookup; nil holds no
	// section permission. See WithConfigFacade and WithConfigAtoms.
	configFacade func() config.Facade
	configAtoms  ConfigPermissionAtoms
	// configFirstRun reports the first-run window (no user exists and setup is
	// not complete); nil is never in it. See WithConfigFirstRun.
	configFirstRun func() bool
	opLogs         OperationLogsProvider

	// getHub resolves the SSE event hub lazily, at request time. The original
	// handleEvents read s.hub at call time (late binding), and a test
	// (TestHandleEventsUnavailable) nils s.hub AFTER wiring to exercise the 503
	// guard — so snapshotting the hub at wire time would capture a live hub and
	// invoke HandleSSE instead of returning 503. The provider closure performs
	// the typed-nil guard so a nil *realtime.EventHub is never boxed into a
	// non-nil interface. Mirrors the operations handler's getScheduler seam.
	getHub func() EventStreamer

	// now is the clock HealthCheck stamps its answer with; nil is time.Now.
	// Set by WithClock, so a test can pin the one volatile field of an
	// otherwise static body.
	now func() time.Time

	// getDiskStats wraps the build-tagged server-package getDiskStats
	// (diskstats_unix.go / diskstats_windows.go), which stays in package server.
	getDiskStats func(path string) (total, free uint64, err error)

	// appVersion returns the runtime app version (the mutable server-package
	// `appVersion` var, set at startup). A getter func preserves read-at-call-time
	// semantics rather than snapshotting at wire time.
	appVersion func() string

	// filterReviewedAuthorGroups wraps the server-private
	// *Server.filterReviewedAuthorGroups (in duplicates_handlers.go, also used by
	// the duplicates domain), which stays in package server. The controller
	// passes s.filterReviewedAuthorGroups.
	filterReviewedAuthorGroups func([]dedup.AuthorDedupGroup) []dedup.AuthorDedupGroup

	// getDegraded resolves, at request time, the startup steps that failed
	// without stopping the process (the App's startup table). Lazy because the
	// server stores its startup runner in Start, after the handlers are
	// wired. Nil, or a provider yielding nil, means no step is degraded.
	getDegraded func() DegradedSource

	// postureTokens yields, at request time, the authenticated-only posture
	// tokens raised now with their subjects (the storage_checkpoint_* tokens
	// from R1). Nil, or a provider yielding nil, raises none. See
	// WithPostureTokens.
	postureTokens func() []PostureToken

	// healthSnapshot reads the App's health registry (05-health §5H.3.3:
	// books' /health is served from the registry). ok is false until the App
	// exists. Nil, or ok false, is HEAD's reading: the store ping alone. See
	// WithHealthSnapshot.
	healthSnapshot func() (health.Snapshot, bool)

	// repairsAccess decides which Repairs operations (repairs.plan,
	// repairs.apply) the caller may see in GET /dashboard's recent_operations.
	// Unset (nil) hides every Repairs operation: see WithRepairsOpAccess.
	repairsAccess *opaccess.Repairs
}

// WithRepairsOpAccess installs the check that keeps a Repairs operation out of
// GET /dashboard's recent_operations for callers who do not hold the
// permissions of the operation's fixer, as every other generic operations read
// does (opaccess). A setter rather than a New parameter because New already
// has twelve and many test call sites; omitting it fails closed (every Repairs
// operation is left out), and TestDashboard_RecentOperationsLeaveOutRepairsRuns
// pins the server's wiring.
func (h *Handler) WithRepairsOpAccess(a *opaccess.Repairs) *Handler {
	h.repairsAccess = a
	return h
}

// WithCoreRecentRuns installs the reader of core's most recent task runs the
// caller may view (under the tasks flip, F5-18): the recent-operations panels of
// GET /system/status and the dashboard merge them with the v2 window
// (sysinfo.MergeRecent). Nil: the v2 window alone.
func (h *Handler) WithCoreRecentRuns(f func(ctx context.Context, limit int) []database.Operation) *Handler {
	h.coreRecent = f
	return h
}

// recentWithCore is recent merged with the caller's view of core's runs.
func (h *Handler) recentWithCore(c *gin.Context, recent []database.Operation) []database.Operation {
	if h.coreRecent == nil {
		return recent
	}
	return sysinfo.MergeRecent(recent, h.coreRecent(c.Request.Context(), sysinfo.RecentOperationsShown))
}

// WithClock installs the clock HealthCheck reads its `timestamp` from (nil
// restores time.Now). A setter rather than a New parameter for the same reason
// as WithRepairsOpAccess. Production never calls it; the perimeter parity
// tests pin it so two probes of /health cannot straddle a second boundary.
func (h *Handler) WithClock(now func() time.Time) *Handler {
	h.now = now
	return h
}

// clock is the current time from the installed clock, or time.Now.
func (h *Handler) clock() time.Time {
	if h.now != nil {
		return h.now()
	}
	return time.Now()
}

// PostureToken is one raised posture token with what it is about
// (05-health §5H.3.1): carried only by GET /system/status's authenticated
// `degraded` (its Token) and `degraded_details` (the whole value), never by
// /health. Subject names the checkpoint, scratch entry or path; DeleteAfter
// is when a retained checkpoint goes (storage_checkpoint_retained);
// AgeSeconds is how old an open one is (storage_checkpoint_open).
type PostureToken struct {
	Token       string     `json:"token"`
	Subject     string     `json:"subject,omitempty"`
	DeleteAfter *time.Time `json:"delete_after,omitempty"`
	AgeSeconds  int64      `json:"age_seconds,omitempty"`
}

// WithPostureTokens installs the provider of the posture tokens GET
// /system/status reports (05-health §5H.10 R1: the authenticated degraded
// field grows the storage_checkpoint_* tokens). A setter, as
// WithRepairsOpAccess is, because New already has twelve parameters; unset
// reports none.
func (h *Handler) WithPostureTokens(f func() []PostureToken) *Handler {
	h.postureTokens = f
	return h
}

// WithHealthSnapshot installs the App registry's reader /health answers from
// (05-health §5H.3.3, OPS-27: ABO's shape, served by books from the registry).
// A setter, as WithPostureTokens is. Unset, or a reader answering ok false,
// leaves /health on the store ping alone.
func (h *Handler) WithHealthSnapshot(f func() (health.Snapshot, bool)) *Handler {
	h.healthSnapshot = f
	return h
}

// componentStorage is core's storage component (core/kernel/health.go): Down
// when the engine does not answer, which /health reports as "degraded".
const componentStorage health.ComponentID = "core.storage"

// registryHealth is /health's reading of the App's registry: storageDown when
// core.storage is Down or the heartbeat stalled (the process is serving, the
// store or the kernel is not), notReady while the registry is not ready
// (starting, stopping, or a Readiness component down), and the registry's
// degraded startup tokens. ok is false with no registry yet.
func (h *Handler) registryHealth() (storageDown, notReady bool, startup []string, ok bool) {
	if h.healthSnapshot == nil {
		return false, false, nil, false
	}
	snap, ok := h.healthSnapshot()
	if !ok {
		return false, false, nil, false
	}
	storageDown = !snap.Live
	for _, c := range snap.Components {
		if c.ID == componentStorage && c.Result.Status == health.StatusDown {
			storageDown = true
		}
	}
	return storageDown, !snap.Ready, snap.Startup, true
}

// HealthPostureTokens is the registry's token route into WithPostureTokens
// (05-health §5H.3.1, §5H.10 F2): every component of r whose current
// Result.Reason is non-empty contributes that Reason, with the component's ID
// as its Subject. A provider handed to WithPostureTokens (or to
// Server.SetPostureTokens) appends this to its own tokens, so the registry's
// tokens (F3's storage_quarantine on core.storage, secrets_undecryptable and
// secrets_keyring_not_exported on core.secrets) reach the authenticated
// `degraded` field of GET /system/status through the path R1's
// storage_checkpoint_* tokens take, and never /health: none is in
// unauthenticatedToken's set, and /health reads no posture token. Detail is
// not copied, because it is free text that needs 05-logging's redaction
// first (F8). A nil registry yields none. The caller that holds the registry
// is F2-16's boot; until then no registry exists in the running server and
// nothing calls this.
func HealthPostureTokens(r *health.Registry) []PostureToken {
	if r == nil {
		return nil
	}
	return SnapshotPostureTokens(r.Snapshot())
}

// SnapshotPostureTokens is HealthPostureTokens over a snapshot already taken:
// for a caller that holds the registry's state (core's App.HealthSnapshot) and
// not the registry.
func SnapshotPostureTokens(s health.Snapshot) []PostureToken {
	var out []PostureToken
	for _, c := range s.Components {
		if c.Result.Reason != "" {
			out = append(out, PostureToken{Token: c.Result.Reason, Subject: string(c.ID)})
		}
	}
	return out
}

// DegradedSource reports the fixed tokens of startup steps that failed but
// were classified Degraded in the App's startup table, e.g. "search_index".
// The server implements it over the table's health.Startup; the handler sees
// only this.
type DegradedSource interface {
	Tokens() []string
}

// New constructs a system Handler from its dependencies.
func New(
	getStore func() SystemStore,
	systemSvc SystemService,
	plugins PluginHealthChecker,
	getHub func() EventStreamer,
	opLogs OperationLogsProvider,
	getDiskStats func(path string) (total, free uint64, err error),
	appVersion func() string,
	filterReviewedAuthorGroups func([]dedup.AuthorDedupGroup) []dedup.AuthorDedupGroup,
	getDegraded func() DegradedSource,
) *Handler {
	return &Handler{
		getStore:                   getStore,
		systemSvc:                  systemSvc,
		plugins:                    plugins,
		getHub:                     getHub,
		opLogs:                     opLogs,
		getDiskStats:               getDiskStats,
		appVersion:                 appVersion,
		filterReviewedAuthorGroups: filterReviewedAuthorGroups,
		getDegraded:                getDegraded,
	}
}

// resolveStore returns the live store via the lazy provider, or nil if no
// provider was supplied or the provider yields nil. Returned as the narrow
// SystemStore; callers keep the result in a local for the request.
func (h *Handler) resolveStore() SystemStore {
	if h.getStore == nil {
		return nil
	}
	return h.getStore()
}

// resolveHub returns the live SSE hub via the lazy provider, or nil if no
// provider was supplied (e.g. some unit tests) or the provider yields nil.
func (h *Handler) resolveHub() EventStreamer {
	if h.getHub == nil {
		return nil
	}
	return h.getHub()
}

// readinessSource is implemented by a store that warms an in-memory read layer
// after start. ready: the layer is published. done: warmup finished, either
// published or fallen back to the slow path, so there is nothing left to wait
// for. ms: how long warmup took (meaningful once done).
type readinessSource interface {
	WarmupStatus() (ready, done bool, ms int64)
}

// DegradedMemdbWarming is the machine token reported in /health's `degraded`
// list while the in-memory read layer is still warming.
const DegradedMemdbWarming = "memdb_warming"

// DegradedBasicGateNoPassword is the machine token for an enabled Basic gate
// with no effective password (05-health §5H.3.1). It is core's
// httpapi.BasicGateNoPasswordToken; internal/server asserts they stay equal.
const DegradedBasicGateNoPassword = "basic_gate_no_password"

// DegradedSearchIndex is the token of the server's "searchindex" startup
// step (server.StartupSteps) while it is degraded: search falls back.
const DegradedSearchIndex = "search_index"

// DegradedGapFillStrip is the token of books' "gapFillStrip" startup step
// while it is degraded: config.yaml's gap-fill keys were not stripped.
const DegradedGapFillStrip = "gap_fill_strip"

// startupTokens are the tokens of the startup table's Degraded rows, the
// only startup tokens /health may carry. The rows live above this package
// (internal/server, internal/books) and take their tokens from the constants
// above; internal/books' TestStartupDegradedTokensMatchTheTable pins every
// Degraded row of the table books builds to one of them, and each of them to
// a row.
var startupTokens = []string{DegradedGapFillStrip, DegradedSearchIndex}

// unauthenticatedToken reports whether tok is in 05-health §5H.3.1's fixed
// set, the only tokens /health may carry: memdb_warming, the token of a
// startup step classified Degraded (startupTokens) and
// basic_gate_no_password. Every other token is a posture token, reported on
// GET /system/status only. Pinned by TestHealth_UnauthenticatedTokenSetGolden.
func unauthenticatedToken(tok string) bool {
	return tok == DegradedMemdbWarming || tok == DegradedBasicGateNoPassword || slices.Contains(startupTokens, tok)
}

// readiness is the store's warmup state: ready once the in-memory read
// layer is published or warmup fell back (done); a store with no warmup to
// report on is ready.
func readiness(store SystemStore) (ready, memReady, done bool, ms int64) {
	ready, memReady = true, true
	if store == nil {
		return ready, memReady, false, 0
	}
	// AsCapability sees through decorators (search index, audit).
	if src, ok := database.AsCapability[readinessSource](store); ok {
		memReady, done, ms = src.WarmupStatus()
		ready = done
	}
	return ready, memReady, done, ms
}

// fixedTokens is HEAD's fixed-token source: memdb_warming while the read
// layer warms, and the tokens getDegraded yields (failed Degraded startup
// steps, basic_gate_no_password). R1 splits it in two (05-health §5H.10):
// /health carries the tokens of the unauthenticated set, and GET
// /system/status's degraded carries every token.
func (h *Handler) fixedTokens(ready bool) []string {
	tokens := []string{}
	if !ready {
		tokens = append(tokens, DegradedMemdbWarming)
	}
	if h.getDegraded != nil {
		if src := h.getDegraded(); src != nil {
			tokens = append(tokens, src.Tokens()...)
		}
	}
	return tokens
}

// HealthCheck implements GET /health, books' health route (OPS-27). Its two
// HEAD aliases under /api were deleted by F8-04a (05-health §5H.3.3).
//
// LIVENESS PLUS READINESS — it deliberately says nothing about what this server
// is or what it holds. The only additions to liveness are the readiness flags
// (ready, memdb_ready, warmup_ms) and `degraded`, a list of fixed machine
// tokens; see the body of HealthCheck.
//
// This endpoint is necessarily unauthenticated: it is how a caller decides
// whether the server is up at all, including the SPA's reconnect loop, which
// runs while logged out. It used to answer with the exact build string and the
// library's book/author/series counts, so any host that could reach the port
// learned the precise version to look up advisories against and the size of the
// collection, without presenting a credential. Every consumer in this repo only
// ever checks reachability — web/src/App.tsx tests `response.ok`, the scripts
// under scripts/ discard the body — so nothing needed those fields. They live
// on at GET /api/v1/system/status, behind settings.manage.
//
// It is also now cheap. The old implementation ran CountPrimaryBooks +
// CountAuthors + CountSeries + GetBrokenFileCount on EVERY probe, and the SPA
// polls this every 5 seconds while reconnecting. A single tiny read is enough
// to answer the only question being asked: can the store respond?
func (h *Handler) HealthCheck(c *gin.Context) {
	// Readiness is reported next to liveness, never instead of it. The HTTP status
	// stays 200 while the in-memory read layer warms (a probe or the SPA's
	// reconnect loop must keep treating the process as up); callers that need to
	// know whether reads are on the fast path read `ready`. Every value below is a
	// bool, a number of milliseconds or a fixed machine token -- never an error
	// string, path, version or count.
	resp := gin.H{
		"status":    "ok",
		"timestamp": h.clock().Unix(),
	}
	store := h.resolveStore()
	ready, memReady, warmupDone, warmupMS := readiness(store)
	tokens := h.fixedTokens(ready)
	if storageDown, notReady, startup, ok := h.registryHealth(); ok {
		// Served from the App's registry (05-health §5H.3.3): core.storage's
		// probe replaces the per-request store read, `ready` also waits for
		// the registry (the startup table done, not stopping, every Readiness
		// component up: what /readyz answers), and the registry's degraded
		// startup tokens join the list, still filtered to the
		// unauthenticated set below.
		if storageDown {
			resp["status"] = "degraded"
		}
		ready = ready && !notReady
		tokens = append(tokens, startup...)
	} else if store != nil {
		// CountAuthors is the cheapest of the aggregates and, like the others,
		// fails when the store is unreachable — which is the whole signal. The
		// value is read and discarded on purpose.
		if _, err := store.CountAuthors(); err != nil {
			// Degraded, not dead: the process is serving, the store is not
			// answering. The error string is NOT echoed — it can carry
			// filesystem paths and internal detail to an anonymous caller.
			resp["status"] = "degraded"
		}
	}
	// The unauthenticated set only (05-health §5H.3.1): fixed machine
	// tokens, never error text, sorted so the list is stable across probes.
	// A token outside the set is left out here and reported on GET
	// /system/status, which carries every token.
	degraded := slices.DeleteFunc(tokens, func(tok string) bool { return !unauthenticatedToken(tok) })
	slices.Sort(degraded)
	degraded = slices.Compact(degraded)
	resp["ready"] = ready
	resp["memdb_ready"] = memReady
	if warmupDone {
		resp["warmup_ms"] = warmupMS
	}
	resp["degraded"] = degraded
	httputil.RespondWithOK(c, resp)
}

// DegradedAutoUpdatePaused is the posture token GET /system/status's
// `degraded` field carries while the operator asked for automatic update
// (auto_update.enabled) and the updater only checks (the R0 hotfix: no
// unattended apply). It is a posture token, so it is NEVER reported on
// /health, which is unauthenticated (05-health 5H.3.1); pinned by
// TestHealth_UnauthenticatedTokenSetGolden.
const DegradedAutoUpdatePaused = "auto_update_paused"

// The storage_checkpoint_* posture tokens (05-storage §5S.3.12; 05-health
// §5H.3.1), reported from R1 on GET /system/status only, each with its
// subject in degraded_details: a checkpoint is retained (with its
// delete_after), an open checkpoint or scratch entry exists (with its age),
// a checkpoint directory or file is group- or world-accessible (naming it).
const (
	DegradedStorageCheckpointRetained = "storage_checkpoint_retained"
	DegradedStorageCheckpointOpen     = "storage_checkpoint_open"
	DegradedStorageCheckpointMode     = "storage_checkpoint_mode"
)

// systemStatusResponse is GET /system/status's body: the collected status plus
// `degraded`, the authenticated list of every token raised now. R0 added the
// field with one posture token, auto_update_paused; R1 makes it every token,
// /health's fixed set included, and extends it with the storage_checkpoint_*
// posture tokens, whose subjects travel `degraded_details` (05-health
// 5H.10).
type systemStatusResponse struct {
	*sysinfo.SystemStatus
	Degraded        []string       `json:"degraded"`
	DegradedDetails []PostureToken `json:"degraded_details"`
}

// authenticatedDegraded returns every token raised now, sorted and
// de-duplicated, and the posture tokens' details. Neither is nil, so an
// empty list encodes as [].
func (h *Handler) authenticatedDegraded() ([]string, []PostureToken) {
	ready, _, _, _ := readiness(h.resolveStore())
	degraded := h.fixedTokens(ready)
	if config.Snapshot().AutoUpdate.Enabled {
		degraded = append(degraded, DegradedAutoUpdatePaused)
	}
	details := []PostureToken{}
	if h.postureTokens != nil {
		for _, p := range h.postureTokens() {
			degraded = append(degraded, p.Token)
			details = append(details, p)
		}
	}
	slices.Sort(degraded)
	return slices.Compact(degraded), details
}

// GetSystemStatus implements GET /system/status.
func (h *Handler) GetSystemStatus(c *gin.Context) {
	// The recent-operations panel is judged per caller: a Repairs operation the
	// caller may not read is left out and no operation's result_data is served.
	status, err := h.systemSvc.CollectSystemStatus(h.repairsAccess.For(c).MayRead)
	if err != nil {
		httputil.InternalError(c, "failed to get system status", err)
		return
	}
	if status != nil {
		status.Operations.Recent = h.recentWithCore(c, status.Operations.Recent)
	}

	// Attach plugin health information
	if h.plugins != nil {
		pluginHealth := make(map[string]string)
		for id, err := range h.plugins.HealthCheckAll() {
			if err != nil {
				pluginHealth[id] = err.Error()
			} else {
				pluginHealth[id] = "ok"
			}
		}
		status.PluginHealth = pluginHealth
	}

	// BrokenFileCount is now populated by CollectSystemStatus via LibraryStats.BrokenFiles
	// (cached in the stats:library PebbleDB entry). No per-request scan needed.

	degraded, details := h.authenticatedDegraded()
	httputil.RespondWithOK(c, systemStatusResponse{SystemStatus: status, Degraded: degraded, DegradedDetails: details})
}

// GetSystemAnnouncements implements GET /system/announcements.
func (h *Handler) GetSystemAnnouncements(c *gin.Context) {
	type Announcement struct {
		ID       string `json:"id"`
		Severity string `json:"severity"` // info, warning, error
		Message  string `json:"message"`
		Link     string `json:"link,omitempty"`
	}

	var announcements []Announcement
	store := h.resolveStore()

	// Check for duplicate authors
	authors, err := store.GetAllAuthors()
	if err == nil {
		bookCountFn := func(authorID int) int {
			books, err := store.GetBooksByAuthorIDWithRoleCore(authorID)
			if err != nil {
				return 0
			}
			return len(books)
		}
		groups := h.filterReviewedAuthorGroups(dedup.FindDuplicateAuthors(authors, 0.9, bookCountFn))
		if len(groups) > 0 {
			announcements = append(announcements, Announcement{
				ID:       "duplicate-authors",
				Severity: "warning",
				Message:  fmt.Sprintf("You have %d group(s) of duplicate authors to review", len(groups)),
				Link:     "/review?lane=authors",
			})
		}
	}

	// Check for missing files (sample first 100 books)
	books, err := store.GetAllBooksCore(100, 0)
	if err == nil {
		missingCount := 0
		for _, book := range books {
			if book.FilePath != "" {
				if _, statErr := os.Stat(book.FilePath); os.IsNotExist(statErr) {
					missingCount++
				}
			}
		}
		if missingCount > 0 {
			announcements = append(announcements, Announcement{
				ID:       "missing-files",
				Severity: "warning",
				Message:  fmt.Sprintf("%d book(s) have missing files on disk", missingCount),
				Link:     "/library",
			})
		}
	}

	httputil.RespondWithOK(c, gin.H{"announcements": announcements})
}

// GetSystemStorage implements GET /system/storage.
func (h *Handler) GetSystemStorage(c *gin.Context) {
	rootDir := strings.TrimSpace(config.AppConfig.RootDir)
	if rootDir == "" {
		httputil.RespondWithBadRequest(c, "root_dir is not configured")
		return
	}

	totalBytes, freeBytes, err := h.getDiskStats(rootDir)
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to read filesystem stats")
		return
	}

	usedBytes := totalBytes - freeBytes
	percentUsed := 0.0
	if totalBytes > 0 {
		percentUsed = (float64(usedBytes) / float64(totalBytes)) * 100.0
	}

	httputil.RespondWithOK(c, gin.H{
		"path":                rootDir,
		"total_bytes":         totalBytes,
		"used_bytes":          usedBytes,
		"free_bytes":          freeBytes,
		"percent_used":        percentUsed,
		"quota_enabled":       config.AppConfig.EnableDiskQuota,
		"quota_percent":       config.AppConfig.DiskQuotaPercent,
		"user_quotas_enabled": config.AppConfig.EnableUserQuotas,
	})
}

// GetSystemLogs implements GET /system/logs.
func (h *Handler) GetSystemLogs(c *gin.Context) {
	// For operation-specific logs, redirect to the operations handler.
	if id := c.Query("operation_id"); id != "" {
		h.opLogs.OperationLogsByID(c, id)
		return
	}

	level := c.Query("level")
	params := httputil.ParsePaginationParams(c)

	// A line that names other users' own data (the predicate the activity log,
	// the diagnostics export and /system/activity-log use) is left out unless the
	// caller holds users.manage, and the total counts only what is served.
	mayRead := func(sysinfo.SystemLogEntry) bool { return true }
	if !h.repairsAccess.For(c).MayReadUserData() {
		mayRead = func(e sysinfo.SystemLogEntry) bool {
			if activity.NamesOthersUserLog("", e.Message) {
				return false
			}
			return e.Details == nil || !activity.NamesOthersUserLog("", *e.Details)
		}
	}
	logs, total, err := h.systemSvc.CollectSystemLogs(level, params.Search, params.Limit, params.Offset, mayRead)
	if err != nil {
		httputil.InternalError(c, "failed to get system logs", err)
		return
	}

	httputil.RespondWithOK(c, gin.H{
		"logs":   logs,
		"limit":  params.Limit,
		"offset": params.Offset,
		"total":  total,
	})
}

// GetSystemActivityLog implements GET /system/activity-log.
func (h *Handler) GetSystemActivityLog(c *gin.Context) {
	source := c.Query("source")
	limit := 50
	if l, err := strconv.Atoi(c.Query("limit")); err == nil && l > 0 {
		limit = l
	}
	logs, err := h.resolveStore().GetSystemActivityLogs(source, limit)
	if err != nil {
		httputil.InternalError(c, "failed to get activity log", err)
		return
	}
	// settings.manage reads this route, and the table holds the abs, merge,
	// invite and auth subsystems' lines: other users' listening state and
	// accounts. Without users.manage those lines and the user-id column are left
	// out, by the predicate the diagnostics export and the activity filter use.
	if !h.repairsAccess.For(c).MayReadUserData() {
		readable := make([]database.SystemActivityLog, 0, len(logs))
		for _, l := range logs {
			if activity.NamesOthersUserLog(l.Source, l.Message) {
				continue
			}
			l.UserID = ""
			readable = append(readable, l)
		}
		logs = readable
	}
	httputil.RespondWithOK(c, gin.H{"items": logs, "count": len(logs)})
}

// HandleEvents handles Server-Sent Events (SSE) for real-time updates.
// Implements GET /api/events.
func (h *Handler) HandleEvents(c *gin.Context) {
	hub := h.resolveHub()
	if hub == nil {
		httputil.RespondWithError(c, 503, "event hub not initialized", "SERVICE_UNAVAILABLE")
		return
	}
	hub.HandleSSE(c)
}

// RecentOperationsWindow is how many of the newest operations GET /dashboard
// reads to find the ones it lists (sysinfo.RecentOperations).
const RecentOperationsWindow = sysinfo.RecentOperationsWindow

// GetDashboard returns dashboard statistics. The store handles caching
// internally (PebbleDB: stats:library key with 10-min TTL; SQLite: SQL
// aggregation directly). Implements GET /dashboard.
func (h *Handler) GetDashboard(c *gin.Context) {
	store := h.resolveStore()
	if store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	stats, err := store.GetDashboardStats()
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to retrieve dashboard stats")
		return
	}

	// Same panel as GET /system/status (sysinfo.RecentOperations): a Repairs
	// operation the caller may not read is left out, and result_data is not
	// served. Repointed from the frozen v1 keyspace rather than removed even
	// though no frontend code reads `recent_operations` from this endpoint
	// (grepped 2026-10-25: the Dashboard page reads /system/status): it is a
	// public response field, and serving correct data costs one call.
	recentOps := h.recentWithCore(c, sysinfo.RecentOperations(store, time.Now(), h.repairsAccess.For(c).MayRead))

	// Try to read broken file count from underlying store (PebbleStore)
	brokenFileCount := 0
	if store != nil {
		if gf, ok := database.AsCapability[interface{ GetBrokenFileCount() (int, error) }](store); ok {
			if cnt, err := gf.GetBrokenFileCount(); err == nil {
				brokenFileCount = cnt
			}
		}
	}

	httputil.RespondWithOK(c, gin.H{
		"format_distribution": stats.FormatDistribution,
		"state_distribution":  stats.StateDistribution,
		"recent_operations":   recentOps,
		"total_size":          stats.TotalSize,
		"total_books":         stats.TotalBooks,
		"total_duration":      stats.TotalDuration,
		"organized_books":     stats.OrganizedBooks,
		"unorganized_books":   stats.UnorganizedBooks,
		"broken_file_count":   brokenFileCount,

		"fingerprinted_books":           stats.FingerprintedBooks,
		"partially_fingerprinted_books": stats.PartiallyFingerprintedBooks,
		"unfingerprinted_books":         stats.UnfingerprintedBooks,
		"fingerprint_coverage_percent":  stats.FingerprintCoveragePercent,
	})
}

// ListBlockedHashes returns all blocked hashes. Implements GET /blocked-hashes.
func (h *Handler) ListBlockedHashes(c *gin.Context) {
	store := h.resolveStore()
	if store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	hashes, err := store.GetAllBlockedHashes()
	if err != nil {
		httputil.InternalError(c, "failed to get blocked hashes", err)
		return
	}

	httputil.RespondWithOK(c, gin.H{
		"items": hashes,
		"total": len(hashes),
	})
}

// AddBlockedHash adds a hash to the blocklist. Implements POST /blocked-hashes.
func (h *Handler) AddBlockedHash(c *gin.Context) {
	store := h.resolveStore()
	if store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	var req struct {
		Hash   string `json:"hash" binding:"required"`
		Reason string `json:"reason" binding:"required"`
	}

	if err := c.ShouldBindJSON(&req); err != nil {
		httputil.RespondWithBadRequest(c, err.Error())
		return
	}

	// Validate hash format (should be 64 character hex string for SHA256)
	if len(req.Hash) != 64 {
		httputil.RespondWithBadRequest(c, "hash must be 64 characters (SHA256)")
		return
	}

	err := store.AddBlockedHash(req.Hash, req.Reason)
	if err != nil {
		httputil.InternalError(c, "failed to add blocked hash", err)
		return
	}

	httputil.RespondWithCreated(c, gin.H{
		"message": "hash blocked successfully",
		"hash":    req.Hash,
		"reason":  req.Reason,
	})
}

// RemoveBlockedHash removes a hash from the blocklist. Implements DELETE
// /blocked-hashes/:hash.
func (h *Handler) RemoveBlockedHash(c *gin.Context) {
	store := h.resolveStore()
	if store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	hash := c.Param("hash")
	if hash == "" {
		httputil.RespondWithBadRequest(c, "hash parameter required")
		return
	}

	err := store.RemoveBlockedHash(hash)
	if err != nil {
		httputil.InternalError(c, "failed to remove blocked hash", err)
		return
	}

	httputil.RespondWithOK(c, gin.H{
		"message": "hash unblocked successfully",
		"hash":    hash,
	})
}

// GetUserPreference returns a single user preference by key.
// Unset preferences return 200 with an empty value rather than 404 so that
// browsers don't surface "Failed to load resource" console noise for
// optional client-side prefs (library_column_config, dialog state, etc.)
// that legitimately have no saved value yet. Clients should treat an
// empty `value` as "not set" — matching the existing frontend pattern.
// Implements GET /preferences/:key.
func (h *Handler) GetUserPreference(c *gin.Context) {
	key := c.Param("key")
	if key == "" {
		httputil.RespondWithBadRequest(c, "key is required")
		return
	}
	pref, err := h.resolveStore().GetUserPreference(key)
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to get preference")
		return
	}
	if pref == nil {
		httputil.RespondWithOK(c, gin.H{"key": key, "value": ""})
		return
	}
	httputil.RespondWithOK(c, gin.H{"key": pref.Key, "value": pref.Value})
}

// reservedPreferenceMessage is the 400 body for a PUT or DELETE of a
// reserved preference key (database.IsReservedPreferenceKey): the storage
// format stamp and migration marker, db_version and migration_<n>. A bad
// value in any of them makes the next boot refuse to open the store or
// replay migrations, so no client may write them.
const reservedPreferenceMessage = "preference key is reserved for the application and cannot be changed through this API"

// SetUserPreference creates or updates a user preference. Implements PUT
// /preferences/:key. Reserved keys are rejected with 400.
func (h *Handler) SetUserPreference(c *gin.Context) {
	key := c.Param("key")
	if key == "" {
		httputil.RespondWithBadRequest(c, "key is required")
		return
	}
	if database.IsReservedPreferenceKey(key) {
		httputil.RespondWithBadRequest(c, reservedPreferenceMessage)
		return
	}
	var body struct {
		Value string `json:"value"`
	}
	if err := c.ShouldBindJSON(&body); err != nil {
		httputil.RespondWithBadRequest(c, "invalid request body")
		return
	}
	if err := h.resolveStore().SetUserPreference(key, body.Value); err != nil {
		if errors.Is(err, database.ErrReservedPreferenceKey) {
			httputil.RespondWithBadRequest(c, reservedPreferenceMessage)
			return
		}
		httputil.RespondWithInternalError(c, "failed to save preference")
		return
	}
	httputil.RespondWithOK(c, gin.H{"key": key, "value": body.Value})
}

// DeleteUserPreference removes a user preference. Implements DELETE
// /preferences/:key. It deletes the row rather than writing "" — an empty
// value is a value, and a tombstone is indistinguishable from a preference
// the user really set to blank.
func (h *Handler) DeleteUserPreference(c *gin.Context) {
	key := c.Param("key")
	if key == "" {
		httputil.RespondWithBadRequest(c, "key is required")
		return
	}
	if database.IsReservedPreferenceKey(key) {
		httputil.RespondWithBadRequest(c, reservedPreferenceMessage)
		return
	}
	if err := h.resolveStore().DeleteUserPreference(key); err != nil {
		if errors.Is(err, database.ErrReservedPreferenceKey) {
			httputil.RespondWithBadRequest(c, reservedPreferenceMessage)
			return
		}
		httputil.RespondWithInternalError(c, "failed to delete preference")
		return
	}
	httputil.RespondWithOK(c, gin.H{"message": "preference deleted"})
}

// HandlePolicyTags returns the catalogue of recognised policy tags.
// Implements GET /policy/tags.
func (h *Handler) HandlePolicyTags(c *gin.Context) {
	httputil.RespondWithOK(c, policy.KnownPolicyTags())
}

// GetQuickQueries returns the six preset quick-filter counts for the Library
// header kebab menu. Counts are served from the per-query PebbleDB cache when
// fresh; stale or dirty entries are recomputed inline. broken_files reuses the
// existing stats:library cache so it never incurs an extra scan.
// Implements GET /library/quick-queries.
func (h *Handler) GetQuickQueries(c *gin.Context) {
	store := h.resolveStore()
	if store == nil {
		httputil.RespondWithInternalError(c, "database not initialized")
		return
	}

	type quickQueryGetter interface {
		GetQuickQueryCounts() ([]database.QuickQueryResult, error)
	}

	getter, _ := database.AsCapability[quickQueryGetter](store)

	if getter == nil {
		// Store implementation does not support quick queries (e.g. SQLite in tests).
		httputil.RespondWithOK(c, gin.H{"queries": []any{}})
		return
	}

	results, err := getter.GetQuickQueryCounts()
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to compute quick-query counts")
		return
	}

	httputil.RespondWithOK(c, gin.H{"queries": results})
}

// GetTranscribeStats implements GET /api/v1/maintenance/transcribe-stats. It
// returns the live aggregate counters written by maintenance.transcribe-book-intros
// (stats:transcribe). A monitor polls this single endpoint instead of scanning
// books or scraping op logs. Returns {data: null} when no run has ever written
// stats (so the monitor reports "never run").
func (h *Handler) GetTranscribeStats(c *gin.Context) {
	store := h.resolveStore()
	if store == nil {
		httputil.RespondWithInternalError(c, "store unavailable")
		return
	}

	ts, _ := database.AsCapability[database.TranscribeStatsStore](store)
	if ts == nil {
		// Store does not support transcribe stats (e.g. SQLite in tests).
		httputil.RespondWithOK(c, nil)
		return
	}

	stats, err := ts.GetTranscribeStats()
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to read transcribe stats")
		return
	}
	httputil.RespondWithOK(c, stats)
}

// GetFileIntroStats implements GET /api/v1/maintenance/file-intro-stats: the
// live counters of the most recent maintenance.transcribe-file-intros run
// (stats:transcribe-files), counted per book_file with coverage at that grain.
// It is a separate key and endpoint from GetTranscribeStats because the two ops
// count different things and either can be running while the other's numbers
// are read. Returns {data: null} when no run has ever written stats.
func (h *Handler) GetFileIntroStats(c *gin.Context) {
	store := h.resolveStore()
	if store == nil {
		httputil.RespondWithInternalError(c, "store unavailable")
		return
	}
	fs, _ := database.AsCapability[database.FileIntroStatsStore](store)
	if fs == nil {
		// A typed nil, not a bare nil: SuccessResponse.Data is omitempty, so an
		// untyped nil drops the "data" key while a typed nil pointer serialises
		// as {"data":null}, the same shape the "no run yet" path returns.
		httputil.RespondWithOK(c, (*database.FileIntroStats)(nil))
		return
	}
	stats, err := fs.GetFileIntroStats()
	if err != nil {
		httputil.RespondWithInternalError(c, "failed to read file intro stats")
		return
	}
	httputil.RespondWithOK(c, stats)
}

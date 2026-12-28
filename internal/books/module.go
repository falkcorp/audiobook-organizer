// file: internal/books/module.go
// guid: 1eb7c933-3c90-4be5-a58c-52b621bd1dfe

// Package books is ABO's audiobook module and its composition-root glue (04
// §2.4, 06 §6.11.1 step 2): Module() is the module.Module ABO's main hands
// to app.New, Options is the app.Options of release R1, and Attach
// binds the App's served registry once New has returned. It is computed
// layer 6 and imported only by the main package and cmd (03 §3.5.1 item 1);
// every package below it receives what it needs as values this package
// wires, never mediacore/module or mediacore/app.
//
// In release R1 books wraps HEAD's server over the store core opens (R1-23,
// 05-storage §5S.9.3): Register builds books' store on its LegacyRange, runs
// HEAD's settings boot over it (boot.go), builds today's *server.Server and
// mounts its gin engine with Registrar.MountLegacy (LegacyAuthCore since the
// F4-08 switch, ServesSPA); its repairs hook runs HEAD's open-time writers and closes the
// store last, and its server hook runs HEAD's start up to the listener and
// HEAD's post-drain stop; the listener stack itself is HEAD's, handed to the
// kernel through app.Options.R1Listen until R1-17 builds core's perimeter.
package books

import (
	"context"
	"errors"
	"fmt"
	"github.com/falkcorp/audiobook-organizer/internal/books/taskstart"
	"net/http"
	"os"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync/atomic"

	coreai "github.com/falkcorp/mediacore/integrations/ai"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	"github.com/falkcorp/audiobook-organizer/internal/books/bookres"
	"github.com/falkcorp/audiobook-organizer/internal/books/roots"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/opsmetrics"
	"github.com/falkcorp/audiobook-organizer/internal/plugins/deluge"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	"github.com/falkcorp/audiobook-organizer/internal/server/authbridge"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/startprogress"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/index"
	"github.com/falkcorp/mediacore/tasks"
)

// bootLog logs books' boot (the settings boot and the store's lifecycle).
var bootLog = logger.New("books")

// newServer builds the server Register hands the kernel. A variable so a test
// can make it refuse: with a real store no server refusal is reachable
// through Register (ValidateABSConfig answers the ABS ones first), and the
// unwind of a refused server needs a boot that gets there.
var newServer = server.NewServer

// ID is books' module ID.
const ID module.ID = "books"

// minCoreVersion is the lowest core version books needs (MOD-12): the core
// this release was built against.
const minCoreVersion = "0.1.0"

// moduleVersion is books' Manifest.Version (reported by the modules API).
// The module ships inside ABO's binary, whose build version is not semver
// ("dev" on a local build), so the module carries its own.
const moduleVersion = "1.0.0"

// taskResourceKinds are the resource kinds books declares with
// Registrar.Resources (G8, 05-tasks 5T.3.4): a task definition's Effects may
// name only these, and the kernel refuses a registration whose kind reads or
// writes a books resource missing here ("writes resource kind ... which module
// books did not declare"). It is the whole bookres resource vocabulary
// (bookres.All): every native kind names its resources as string(bookres.X)
// (the converted maintenance groups, the legacy jobs and the repairs fixers),
// so declaring all of them covers the kinds registered now and the ones later
// rows add, and books.operations.revert writes all of them.
// TestRegister_DeclaresEveryResourceKind keeps it equal to internal/books/bookres/bookres.go,
// so a constant added there and missing from bookres.All fails. A fresh slice
// every call.
func taskResourceKinds() []string {
	rs := bookres.All()
	out := make([]string, len(rs))
	for i, r := range rs {
		out[i] = string(r)
	}
	return out
}

// absAuthMethod is the compat auth method books registers for its ABS
// routes (05-authn §3.3); the legacy manifest's OwnAuth rows name it
// (internal/server legacy_manifest.go), and the kernel's admission refuses a
// boot where they differ.
const absAuthMethod auth.Method = "books.abs"

// errNotBooks is what Options and Attach return for a module.Module that
// Module did not build.
var errNotBooks = errors.New("books: not the module books.Module returned")

// Module returns books for the composition root (03 §3.5.1 item 1): core
// opens the store at P2 and books reaches it through its claims (R1-23).
// Module does no work: it reads whether the ABS surface is on, which decides
// the legacy prefixes the manifest declares. The kernel reads the manifest
// before the store opens, so that is the value from the environment
// (ABO_BOOKS_ABS_API_ENABLED, modules.books.abs.api_enabled), and Register
// refuses a boot whose settings, once the store is open, turn it the other
// way (errABSFlagDrift).
func Module() module.Module {
	return &booksModule{abs: absSurfaceFromEnv()}
}

// absEnabledEnv is the environment name of modules.books.abs.api_enabled (the
// layered store's <APP>_<PATH> grammar, the leading "modules." dropped).
const absEnabledEnv = "ABO_BOOKS_ABS_API_ENABLED"

// absSurfaceFromEnv is whether the environment turns the ABS surface on. An
// unset or unparsable value is off: core's config boot reports the unparsable
// one (it fails boot, naming the variable) before Register runs.
func absSurfaceFromEnv() bool {
	on, err := strconv.ParseBool(strings.TrimSpace(os.Getenv(absEnabledEnv)))
	return err == nil && on
}

// booksModule is books' module.Module.
type booksModule struct {
	abs bool

	// classIRestore puts back the class-i readers installClassISources
	// installed (classi_sources.go); rootsReader is books' import-root reader
	// over the library scope, nil without one.
	classIRestore atomic.Pointer[func()]
	rootsReader   *roots.Reader
	// secret reads a core secret's value by name ("" when unset or
	// unreadable; nil with no core config). Set at Register; the cutover
	// oracle reads the metadata credentials M6 bound through it, since the
	// instances' secrets are core's and no books reader carries them.
	secret func(name string) string

	// startup is the App's startup table (Deps.Startup), which Register
	// takes and the start hooks run books' later steps through; stateDir is
	// the secure state directory Options resolved before app.New, whose
	// Register reads it on the same goroutine.
	startup  *health.Startup
	stateDir string
	// swapVoid is why this boot must not trust the HNSW clean-stop marker
	// because of the swap slot, "" when it may (swapVoidReason, read by
	// Options before app.New runs P0a), and migrated is set by the first of
	// books' migration steps inside New (beforeMigration). Register takes
	// the marker for the store it builds and voids it for either.
	swapVoid string
	migrated atomic.Bool
	// dbPath is core.storage.path and version serve's Options.Version,
	// both set by Options: Attach builds the restore stager from them.
	dbPath, version string
	// requestRestart is the kernel's Lifecycle.RequestRestart, set by
	// Register: the restore stager asks for the restart (exit 75) with it.
	requestRestart func(reason string)
	// beforeSettings, when set (tests), runs on the store Register built,
	// before the settings boot: a stored settings blob, the seeded roles.
	beforeSettings func(*database.PebbleStore)
	// cloudflareHTTP, when set (tests), is the HTTP client the server's
	// Cloudflare API clients send through (server.WithCloudflareHTTPClient):
	// the Cloudflare fake rides in its transport, so no test swaps
	// http.DefaultTransport. nil is production's default clients.
	cloudflareHTTP *http.Client
	// wrapTasks, when set (tests), wraps the client the server starts jobs
	// through, so a test sees what a request handed to core.
	wrapTasks atomic.Pointer[func(tasks.Client) tasks.Client]

	// idw is the identity boot's late handles, built by Options when the
	// identity predicate is on and finished by Register; nil otherwise.
	idw *identityWiring
	// store is the store Register built over books' LegacyRange.
	store atomic.Pointer[database.PebbleStore]
	// repairsBegan is set when the repairs hook starts; from then the
	// kernel's stop order (or the hook's own failure path) closes the store,
	// and Release leaves it alone.
	repairsBegan atomic.Bool

	// cfg is serve's listener flags, set by Options before app.New; the hook
	// and R1Listen read it.
	cfg atomic.Pointer[server.ServerConfig]
	// srv is the server Register built.
	srv atomic.Pointer[server.Server]
	// aiCaps are books' AI capability handles, bound by registerIntegrations
	// when the kernel hands a router (ai_flip.go); nil otherwise.
	aiCaps *aicall.Caps
	// aiRouter is the kernel's router the handles are bound on (Deps.AI),
	// set with aiCaps.
	aiRouter *coreai.Router
	// bookIndex is the full-text index Register opened (derived_flip.go), nil
	// without the engine. The engine closes it.
	bookIndex index.Index
	// registered counts Register calls (TestBooksDisabledInert).
	registered atomic.Int32
	// appConfigInstalled is set when Register bound the config Facade
	// (config_wire.go); closeStore unbinds it.
	appConfigInstalled atomic.Bool
	// boundConfig is the config access the Facade was bound over, set by
	// Register when installAppConfig bound it.
	boundConfig atomic.Pointer[configBinding]
	// nextSteps stand for the steps the next books release adds after the
	// last one this build declares (tests only, set before app.New). Every
	// store past the upgrade floor has applied every declared step, so
	// without them no test boot migrates, and the paths only a migrating boot
	// takes (the pre-migration checkpoint, the clean-stop marker voided by
	// beforeMigration) go unexercised. storageSpec appends them observed.
	nextSteps []storage.Migration
}

// Manifest is books' static declaration. It is pure: the legacy prefixes
// (server.LegacyPrefixes: every route's subtree, every top segment and
// "login") follow from the ABS flag Module captured.
func (m *booksModule) Manifest() module.Manifest {
	mf := module.Manifest{
		ID:             ID,
		Version:        moduleVersion,
		DisplayName:    "Audiobooks",
		MinCoreVersion: minCoreVersion,
		DefaultEnabled: true,
		// The books web module's pages and slot items (ui_manifest.go).
		UI:             booksUI(),
		LegacyPrefixes: server.LegacyPrefixes(m.abs),
		// Books' claims on HEAD's key families, its legacy migrations and
		// its versioned ones, and the projection HEAD's guard reads
		// (05-storage §5S.3.4, §5S.9.3; internal/books/store booksspec.go).
		// The first step discards the HNSW clean-stop marker and marks this
		// boot migrated (beforeMigration).
		Storage: m.storageSpec(),
		// HEAD's factory-reset file effects (the Open Library dumps and,
		// only on request, the library folder's contents), run at the boot
		// that applies a ResetFactory swap (reset_hook.go).
		ResetHook: m.resetHook(),
		// Books' config sections (config.go), registered by the kernel at P3
		// when the config boot is on (F3-07 b); a boot without it never
		// reads them.
		Settings: booksSettings(),
		// The App's configuration surface: Deps.Config and the secrets the
		// rename table maps (config_wire.go).
		AppConfig: appConfigSpec(),
		Rewrite:   m.rewriteStep(),
		// The side-records step behind books.level-5 (TASK-08i, flip.go).
		Cutover: m.cutoverSteps,
		// The legacy-auth bridge re-derives the principal stage 12 bound
		// (after a password reset or a role change), so books receives
		// Deps.AuthRefresh on an identity boot; the kernel hands it to no
		// other module, and none else declares it (TestAuthRefresh_...).
		AuthRefresh: true,
		// The Cloudflare Access guest policy and the guest's phone-app key follow
		// core's account events (account_lifecycle_wire.go): books receives
		// Deps.AuthLifecycle on an identity boot and registers the one hook from
		// Register. Declared statically like AuthRefresh; the kernel hands it to
		// no other module (TestAuthLifecycle_...).
		AuthLifecycle: true,
		// No native route yet, so no public one (the gin mount's public
		// routes are the legacy manifest's Public rows).
	}
	// Every kind the task lists carry, under the tasks flip (task_ledger.go).
	mf.TaskLedger = append(append(taskLedgerForManifest(), derivedTaskLedger()...), aiTaskLedger()...)
	if identityOn() {
		// The scopes the atom table, the seed sets and the ambient list name,
		// and books' one seed role (identity_declarations.go): declared only
		// when the flip is, so a boot without it declares nothing to rbac.
		mf.Permissions, mf.Roles, mf.ImportedRoleIDs = booksPermissions(), booksRoles(), booksImportedRoleIDs()
	}
	if integrationsFlipOn() {
		// The integration kinds books uses and the library roles it asks for
		// (integrations_flip.go): none fails a boot.
		mf.Requires, mf.Library = booksRequires(), booksLibraryRoles()
	}
	if relocationFollowUpOn() {
		// The outbox consumers books registers (Register's OutboxHandler), listed
		// so the kernel declares them for a disabled books too and keeps the
		// messages staged for them (TestDisabledModuleOutboxRetained).
		mf.OutboxConsumers = []string{deluge.RelocationConsumerName}
	}
	return mf
}

// beforeMigration is the observer the manifest passes database.BooksSpec:
// it runs before each of books' migration steps inside app.New. The first
// marks this boot migrated and discards the HNSW clean-stop marker beside
// the store durably, before the step writes the rows the snapshot projects
// through a step store no verdict watch counts, so a step that crashes
// cannot leave the marker vouching (R1-15 follow-up review, MINOR-1).
// Register takes what is left. A marker that may still vouch fails the
// step, and with it the boot. Without Options (dbPath "") there is no
// marker to discard.
func (m *booksModule) beforeMigration() error {
	if m.migrated.Swap(true) || m.dbPath == "" {
		return nil
	}
	return database.DiscardHNSWCleanStop(m.dbPath)
}

// cleanStopVoid is why Register's HNSW clean-stop claim must not vouch for
// this boot, "" when it may: the pre-boot swap may have replaced the store
// (swapVoid), or a books migration step wrote it (migrated).
func (m *booksModule) cleanStopVoid() string {
	switch {
	case m.swapVoid != "":
		return m.swapVoid
	case m.migrated.Load():
		return database.HNSWCleanStopVoidMigrated
	}
	return ""
}

// errABSFlagDrift is Register's refusal when the stored settings turn the ABS
// surface the other way from the environment Module read: the manifest's
// legacy prefixes were fixed from the environment before the store opened.
// errABSMisconfigured is the boot refusal for an enabled ABS surface whose settings
// cannot build it (see server.ValidateABSConfig).
var errABSMisconfigured = errors.New("books: modules.books.abs.api_enabled is on but the Audiobookshelf API is misconfigured")

var errABSFlagDrift = errors.New("books: the stored settings set abs_api_enabled differently from the environment; " +
	"set " + absEnabledEnv + " in the environment (it is environment-authoritative), so the legacy prefixes fixed before the store opened match the server")

// reservedAPINamespaces are the second segments under /api of ABO's
// unversioned surfaces (the ABS protocol's /api/me, /api/items, ...), which
// the kernel adds to the reserved module IDs (03 §3.6): every one the ABS
// surface can register, whether or not it is on, so no module takes a name
// enabling ABS would need. The versioned v<N> segments are reserved already.
func reservedAPINamespaces() []string {
	set := map[string]bool{}
	for _, lr := range server.LegacyRoutes(true) {
		segs := strings.Split(strings.TrimPrefix(lr.GinPath, "/"), "/")
		if segs[0] != "api" || len(segs) < 2 || versionSegment(segs[1]) {
			continue
		}
		set[segs[1]] = true
	}
	out := make([]string, 0, len(set))
	for s := range set {
		out = append(out, s)
	}
	sort.Strings(out)
	return out
}

// versionSegment reports a "v<digits>" segment.
func versionSegment(s string) bool {
	if len(s) < 2 || s[0] != 'v' {
		return false
	}
	for _, c := range s[1:] {
		if c < '0' || c > '9' {
			return false
		}
	}
	return true
}

// Register builds books' store over its LegacyRange, runs HEAD's settings
// boot over it, builds HEAD's server and records books' mount, auth method
// and hooks (06 §6.11.1 step 2). It keeps 06 §6.4.1's side-effect rule: it
// reads through the handles in Deps and builds in memory, but writes nothing
// through the store, touches no file and starts no goroutine
// (TestRegisterDoesNoIO). NewServer builds HEAD's services and gin engine in
// memory, because the task definitions registered here at P6 are built over
// those services; what they do on disk, on the network or on a goroutine
// starts in books' start hooks: the HNSW clean-stop claim (hnswClaimHook),
// the managed binaries, the rate-limiter sweepers, the file I/O pool and the
// ops activity mirror (Server.StartHook, or the first job). Under Describe
// (no store: P2 to P4 skipped) books declares nothing beyond its manifest and
// the declarations that need no store (TestDescribeOverBooksDoesNoIO).
func (m *booksModule) Register(r *module.Registrar) error {
	m.registered.Add(1)
	m.requestRestart = r.Deps().RequestRestart
	// Books' rows of the startup table, and the table it runs every step
	// through: the App's (Deps.Startup), or a standalone one when the
	// kernel hands none. The kernel adds these rows at P7, before the start
	// hooks that run them; the core rows Register runs are in it already.
	r.StartupSteps(startupSteps()...)
	m.startup = r.Deps().Startup
	if m.startup == nil {
		st, err := standaloneStartup()
		if err != nil {
			return fmt.Errorf("books: startup table: %w", err)
		}
		m.startup = st
	}
	// The resource kinds task definitions may name in their Effects. Nothing
	// registers a task yet (F5-18 passes the kind lists to Registrar.Tasks), and
	// the kernel checks a declaration only against registered tasks, so this
	// changes no behaviour until then. It comes before the no-storage return:
	// the declaration does not depend on a store.
	r.Resources(taskResourceKinds()...)
	if identityOn() {
		// The events flip (F6-03): books' two catalog topics and the durable
		// relocation follow-up. The consumer starts a task run, so it is the one
		// kind of handler a module may register (ConsumeIntoTask).
		r.Topics(database.BookChangedTopicSpec(), database.BookRelocatedTopicSpec())
	}
	if relocationFollowUpOn() {
		r.OutboxHandler(deluge.RelocationConsumer())
	}
	if integrationsFlipOn() {
		// Books' adapters and AI capabilities (integrations_flip.go), before the
		// no-storage return like the topics: they depend on no store.
		if err := m.registerIntegrations(r); err != nil {
			return err
		}
		// Books' twelve notifiable book-event topics (events_flip.go, R10),
		// and dedup's on-import check over them.
		r.Topics(topics.Specs()...)
		r.Subscribe(dedupOnImport(m.srv.Load))
	}
	if derivedIndexesOn() {
		// Books' derived indexes (derived_flip.go), before the no-storage
		// return: P7 checks every declared index against a registration.
		m.registerDerived(r)
	}
	legacy := r.Deps().Storage.Legacy
	if legacy == (storage.LegacyRange{}) {
		return nil
	}
	// The compat method, before anything reads Deps: the kernel binds
	// Deps.AuthCompat when the module registers its method (Registrar.AuthMethod),
	// so the identity the server is built under (below) reads the handle from
	// r.Deps() after this call, never from a copy taken before it.
	r.AuthMethod(auth.MethodSpec{Method: absAuthMethod})
	if tasksFlipOn() {
		// Core's executor serves the audiobook_organizer_ops_* families under the
		// <ns>.ops scope, so HEAD's recorder must not claim them: before the server
		// below builds the registry that reads opsmetrics.Default. Late is a boot
		// error, not a quiet half-owned set of families.
		if err := opsmetrics.Retire(); err != nil {
			return fmt.Errorf("books: retire HEAD's ops metrics for the tasks flip: %w", err)
		}
		registerTaskFlip(r, m)
	}
	// The memdb sort indexes and the counts-cache interval are read once, as
	// the store opens. cmd's initConfig set them from the operator layers;
	// the booted store's effective values (a stored one included) win here.
	if acc := r.Deps().Config; acc != nil {
		idx, interval, err := storeTunablesFrom(acc)
		if err != nil {
			return err
		}
		ApplyStoreTunables(idx, interval)
	}
	store, err := database.NewBooksStore(legacy, r.Deps().ExtendStart)
	if err != nil {
		return fmt.Errorf("books: %w", err)
	}
	// Under core identity the accounts are core's and M3 drained u:, so the
	// store's account list must never answer from that family. The store
	// marks itself in its constructor when its spec retires u: (the identity
	// flip's), and refuses (ErrNoUserDirectory) until the directory over
	// core's Identities is installed below. Every per-user fan-out (a merge
	// carrying progress, a "keep the book if anyone has state" gate before a
	// hard delete) lists users through it, and an empty list there deletes
	// progress (store/user_directory.go). A flip that is on over a store that
	// did not mark itself would read the drained family as "no users", so the
	// boot stops instead.
	if err := refuseUnmarkedStore(identityOn(), store); err != nil {
		return errors.Join(err, store.Close())
	}
	// The store is kept first, so Release closes it when a later step
	// refuses. The HNSW clean-stop marker beside it is taken by the first of
	// books' start hooks (hnswClaimHook), not here: Register touches no file
	// (06 §6.4.1) and writes nothing through the store.
	m.store.Store(store)
	if derivedIndexesOn() {
		// The memdb warmup is the derived memdb build's (derived_flip.go), not
		// the repairs hook's.
		store.DeferMemWarmupToBuild()
	}
	database.SetGlobalStore(store)
	// The class-i readers (the library root, protected paths, mappings and the
	// integration instances HEAD's clients still read), before the settings
	// boot and the server read any of them (classi_sources.go).
	restoreClassI, rootsReader := installClassISources(classISources{
		scope: r.Deps().Library, legacy: legacy, config: configLookup(r.Deps().Config), registry: r.Deps().Integrations,
		rootsConfig: rootsConfigOf(r.Deps().Config), gate: r.Deps().HTTP,
	})
	m.secret = secretReader(r.Deps().Config)
	m.classIRestore.Store(&restoreClassI)
	m.rootsReader = rootsReader
	// Before anything writes through the store (installRelocationOutbox).
	installRelocationOutbox(store, r.Deps().Outbox)
	// Every committed book write publishes books.book.changed.v1 (the zero
	// Deps.Events of a boot without the identity flip publishes nothing).
	database.PublishBookChanges(r.Deps().Events)
	// With the core config boot on, the Facade is bound before the settings
	// boot and the server read AppConfig (config_wire.go); without it Deps.Config
	// is nil and HEAD's loaders below stay the source.
	bound, err := m.installAppConfig(context.Background(), r, store)
	if err != nil {
		return err
	}
	if bound {
		m.boundConfig.Store(&configBinding{acc: r.Deps().Config})
	}
	if m.beforeSettings != nil {
		m.beforeSettings(store)
	}
	// The start-timeout extension (05-health §5H.3.4): Deps.ExtendStart
	// reaches the service manager and, while a hook of this module's Start
	// is running, that hook's own start window. Each startup step asks for
	// time through it on the goroutine that runs the step, never from a
	// timer: Startup.Run before every step books runs (stepCtx carries it,
	// health.WithStepExtender), NewServer before every service's build and
	// PostInit and StartHook before services.Start, the repairs hook before
	// each repair.
	extendStart := r.Deps().ExtendStart
	stepCtx := health.WithStepExtender(context.Background(), extendStart)
	if err := bootSettings(stepCtx, m.startup); err != nil {
		return err
	}
	if config.AppConfig.ABSAPIEnabled != m.abs {
		return errABSFlagDrift
	}
	// The ABS surface's own settings, checked here before the server is built:
	// NewServer checks them again and returns the same error, but this reads the
	// effective config at the one place that names it errABSMisconfigured, and
	// builds nothing first. Release still tears the store down.
	if err := server.ValidateABSConfig(config.Snapshot()); err != nil {
		return fmt.Errorf("%w: %w", errABSMisconfigured, err)
	}
	// The registry's and the flight recorder's logger is the module logger: it
	// reaches the journal, the log file and the per-op log store, but its
	// records are not Process, so the registry's per-run info lines (enqueued,
	// dispatched, started, finished) do not each become a system Activity row.
	// The op's own rows come from the registry's activity mirror. Passing nil
	// would capture slog.Default(), the process logger the Activity tap feeds.
	deps := r.Deps()
	srvOpts := []server.ServerOption{server.WithLogger(deps.Log), server.WithStartExtender(extendStart)}
	if tasksFlipOn() {
		// HEAD's launch routes and subscribers still call EnqueueOp: under the
		// flip each one starts the native kind on core (tasks_on_core.go).
		client := func() tasks.Client {
			if wrap := m.wrapTasks.Load(); wrap != nil {
				return (*wrap)(r.Deps().Tasks)
			}
			return r.Deps().Tasks
		}
		srvOpts = append(srvOpts, server.WithTasksOnCore(startOnCore(client)), server.WithTaskClient(client),
			server.WithTaskRows(func() server.TaskRows { return r.Deps().TaskRows }))
	}
	if m.cloudflareHTTP != nil {
		srvOpts = append(srvOpts, server.WithCloudflareHTTPClient(m.cloudflareHTTP))
	}
	if integrationsFlipOn() {
		srvOpts = append(srvOpts, server.WithBookEvents(bookEventsPublisher(r)))
	}
	if ais := m.aiServices(deps); ais.Layer != nil {
		srvOpts = append(srvOpts, server.WithAI(ais))
	}
	if derivedIndexesOn() {
		// The full-text index over the store, and the index stager on it
		// (derived_flip.go); the vector store's hydrate is the derived build's.
		idx, err := openBooksIndex(context.Background(), deps, store, func(id string) {
			m.srv.Load().RecordSearchChange(id)
		})
		if err != nil {
			return err
		}
		m.bookIndex = idx
		srvOpts = append(srvOpts, server.WithDerivedBuilds())
		if idx != nil {
			srvOpts = append(srvOpts, server.WithBookIndex(idx),
				server.WithBookIndexMarks(bookIndexMarks(store, idx)))
		}
	}
	identity, err := m.identityFor(deps)
	if err != nil {
		return err
	}
	if identity != nil {
		// The account list of every holder of this store, from core's directory
		// (store/user_directory.go). newLegacyIdentity has already refused a
		// boot without deps.Auth.
		store.SetUserDirectory(authbridge.UserDirectory(deps.Auth))
		srvOpts = append(srvOpts, server.WithIdentity(identity), server.WithAccessVerifier(m.idw.verifier),
			// The guest policy's keep rule reads the same key the admission policy
			// does, with the same semantics (identityPolicyFrom).
			server.WithAccessAllowList(func() (string, error) { return cfaccessAllowedEmails(deps.Config) }))
	}
	// The one store the server is built over is database.NewBooksStore's concrete
	// *PebbleStore, handed to NewServer unwrapped (no cache, metrics or tx wrapper
	// sits between them). The single-book organize copy needs its
	// CreateBookWithRelocation, which database.Store does not carry, so a store
	// that lost it stops the boot here rather than every Deluge move silently.
	if err := audiobooks.RequireRelocatingCopyCreator(store); err != nil {
		return err
	}
	// And with the follow-up wired, a store that stages nothing (no outbox was
	// installed: the boot has no core outbox, or the install above was skipped)
	// would copy the book and never move its torrents: refuse the boot.
	if err := requireRelocationWiring(store); err != nil {
		return err
	}
	// A refusal comes back as an error, and NewServer has released whatever it
	// had begun to build, so there is no server for Release to tear down: the
	// error returns to the kernel's caller, and Release closes the store.
	srv, err := newServer(store, srvOpts...)
	if err != nil {
		return fmt.Errorf("books: %w", err)
	}
	// Stored before any check can fail, so Release tears it down when New
	// then refuses.
	m.srv.Store(srv)
	// Books' sections of core's diagnostics bundle: HEAD's whole export zip,
	// narrowed per bundle to what its viewer may read (F8-04a).
	r.Diagnostics(m.diagnosticsSections()...)
	if tasksFlipOn() {
		// The task definitions, over the server just built: the services their
		// inputs read exist from NewServer on, and Register is still P6, so the
		// kernel checks the kinds against Manifest.TaskLedger at P7. Books'
		// AI batch apply tasks, over the server's sinks (ai_flip.go), ride the
		// same call.
		if err := registerTaskLists(r, srv, m.aiBatchTasks(srv)...); err != nil {
			return err
		}
	}
	// The Activity Log's copy of core runs' log lines (05-events §5E.13): what
	// HEAD's registry mirror wrote before the flip deleted it. Its drain runs
	// from the server hook's start to before the server's stop, which closes
	// the activity store.
	mirror := taskLogMirror(r, srv)
	if identity != nil {
		if err := registerAccountLifecycle(deps, srv); err != nil {
			return err
		}
	}
	// The drift check: the reviewed manifest must describe this engine
	// exactly, and its routes must lie inside the prefixes Manifest declared
	// (the router refuses a route outside them at P7).
	routes, err := srv.LegacyManifest()
	if err != nil {
		return fmt.Errorf("books: %w", err)
	}
	// Each s.perm(atom) route records the atom table's requirement.
	if routes, err = resolveRoutes(routes); err != nil {
		return fmt.Errorf("books: legacy manifest: %w", err)
	}

	// The HNSW clean-stop claim, the first of books' start hooks, before
	// anything this run does writes through the store.
	r.Hook(m.hnswClaimHook(store))
	// legacy-file-cleanup (R3-03), before the repairs and server hooks: HEAD's
	// settings key and search index, which nothing reads since R3, deleted
	// through the labelled state filesystem.
	r.Hook(legacyCleanupHook(legacyCleanup{
		state: deps.State, keyringExported: deps.SecretsKeyringExported,
		stateDir: m.stateDir, dbPath: m.dbPath, log: deps.Log,
	}))
	// The repairs hook is registered first, so it starts before the server
	// hook and stops after it (the kernel stops hooks in reverse): the
	// store closes once HEAD's stop has drained, and before the kernel
	// closes the core DB.
	r.Hook(module.Hook{
		Name: string(ID) + ".repairs",
		// HEAD's open-time writers and the opv3 reconcile (05-storage §5S.9.3; 06 §6.5.2 step 2),
		// then the memdb warmup, before the server's start resumes
		// operations. A failure closes the store here: the kernel calls no
		// Stop for a hook whose Start failed.
		Start: func(ctx context.Context) error {
			m.repairsBegan.Store(true)
			return m.startRepairs(ctx, store, extendStart)
		},
		Stop: func(context.Context) error { return m.closeStore() },
	})
	// Since the F9 shell flip the mount serves no web UI: the kernel's
	// ui.Handler owns "/" (app.Options.UI), with its own CSP, build ID and
	// Basic-gate asset exemption, so the mount's responses get core's default
	// stage 5 policy. TopSegments reach the router's NonSPA, so a probe
	// variant of a mount path never answers HTML.
	mount := httpapi.LegacyMount{
		Handler:     srv.LegacyHandler(),
		Auth:        httpapi.LegacyAuthCore,
		Routes:      slices.Values(routes),
		Redirects:   srv.LegacyRedirects(),
		TopSegments: server.LegacyTopSegments(),
		SPAShared:   server.LegacySPAShared(),
		// Stage 8: the Basic gate that was gin's middleware (F3-07 e4). The
		// asset exemption is the "/" owner's (ui.BasicExemptAssets, the same
		// predicate); the engine's own routes no longer take it, so a gin
		// route ending in ".png" is gated like any other (05-http-api §12,
		// TestBasicGate_ExemptsHEADStaticAssets "Router.SPA owns the root").
		BasicGate: server.LegacyBasicGate(),
	}
	// The mount's authentication is the literal's, LegacyAuthCore, and nothing
	// writes it after: reachMountAuth (internal/books/cutover) accepts the
	// literal and fails closed on any other write to .Auth. identityTies still
	// refuses a boot whose predicate, server and mount disagree (until B10h).
	if err := identityTies(identityOn(), identity != nil, mount.Auth); err != nil {
		return err
	}
	r.MountLegacy(mount)
	cfg := m.serveConfig()
	r.Hook(module.Hook{
		Name: string(ID) + ".server",
		// HEAD's start up to the listener (the op gates, the sweepers and
		// managed binaries, the services, the search index, the warmers);
		// the kernel opens the
		// listener after it (start step 7).
		Start: func(ctx context.Context) error {
			// HEAD ran this start under the unit's TimeoutStartSec (300 s),
			// and the kernel's own window is core.lifecycle.start_timeout
			// (60 s): ask for the step budget up front so the whole hook,
			// the op gates and the services' start included, is not cut
			// off sooner than HEAD's was. Later steps extend again.
			extendStart("books server start")
			// The steps of the server's start ask for time through
			// ctx's extender; the listener's "http" step runs after this
			// hook returned and the start window closed, on a context
			// without one, where there is nothing to extend.
			ctx = health.WithStepExtender(ctx, extendStart)
			if mirror == nil {
				return srv.StartHook(ctx, cfg)
			}
			// Before the server's start, which resumes runs whose lines the
			// mirror copies; a failed start stops it, since the kernel then
			// stops no later hook.
			mirror.Start()
			if err := srv.StartHook(ctx, cfg); err != nil {
				mirror.Stop()
				return err
			}
			return nil
		},
		// HEAD's stop after the listener drained, within the budget left.
		Stop: srv.StopHook,
	})
	if mirror != nil {
		// After the server hook, so it stops first: the server's stop closes
		// the activity store the mirror writes to.
		r.Hook(module.Hook{
			Name:  string(ID) + ".activity-mirror",
			Start: func(context.Context) error { return nil },
			Stop:  func(context.Context) error { mirror.Stop(); return nil },
		})
	}
	return nil
}

// hnswClaimHook takes the HNSW clean-stop marker beside the store, as the
// first of books' start hooks: before anything writes through the store (the
// later hooks; Register writes nothing, TestRegisterDoesNoIO), and before the
// server's snapshot import asks the store for it (books' derived hnsw index's
// Load, Run step (3a)). Not in Options, and not before the kernel's open: the
// kernel has opened the store and holds its lock, so no other process writes
// the rows or the marker between this take and this run's own writes (R1-15
// round-9 review); a take before the open could miss the marker the store's
// last holder wrote as it let go, and leave it vouching on disk through this
// whole run. Prepare wrote only core's own keys; a books step that ran
// discarded the marker before it wrote (beforeMigration). A marker that may
// still vouch fails the start, as it fails books' first migration step (R1-25
// review S-1); the kernel then stops nothing of books', and Release closes
// the store. Not in Register, which touches no file (06 §6.4.1).
func (m *booksModule) hnswClaimHook(store *database.PebbleStore) module.Hook {
	return module.Hook{
		Name: string(ID) + ".hnsw-claim",
		Start: func(context.Context) error {
			if m.dbPath == "" {
				return nil
			}
			if err := store.ClaimHNSWCleanStop(m.dbPath, m.cleanStopVoid()); err != nil {
				return fmt.Errorf("books: %w", err)
			}
			return nil
		},
		Stop: func(context.Context) error { return nil },
	}
}

// taskLogMirror subscribes the Activity Log's mirror of core run log lines
// (core.task.log-appended.v1) under the tasks flip, over srv's activity
// service, or returns nil when there is no flip or no service. The kind of
// each run comes from books' task client.
func taskLogMirror(r *module.Registrar, srv *server.Server) *activity.TaskLogMirror {
	svc := srv.ActivityService()
	if !tasksFlipOn() || svc == nil {
		return nil
	}
	kinds := func(ctx context.Context, run tasks.RunID) (tasks.Kind, error) {
		c := r.Deps().Tasks
		if c == nil {
			return "", taskstart.ErrNoClient
		}
		v, err := c.Get(ctx, run)
		return v.Kind, err
	}
	mirror := activity.NewTaskLogMirror(svc, kinds, r.Deps().Log)
	r.Subscribe(mirror.Subscription())
	return mirror
}

// serveConfig is the ServerConfig Options recorded, or HEAD's defaults.
func (m *booksModule) serveConfig() server.ServerConfig {
	cfg := server.GetDefaultServerConfig()
	if c := m.cfg.Load(); c != nil {
		cfg = *c
	}
	// The App's startup table, so the server's steps and /health's degraded
	// list are the process's (ServerConfig.StartupSteps).
	cfg.StartupSteps = m.startup
	return cfg
}

// asBooks returns the books module behind mod.
func asBooks(mod module.Module) (*booksModule, error) {
	m, ok := mod.(*booksModule)
	if !ok || m == nil {
		return nil, errNotBooks
	}
	return m, nil
}

// closeStore closes the store Register built and clears the process-global
// reference to it. Close is idempotent.
// startRepairs is the repairs hook's Start once it has marked the hook
// begun: the boot repairs, whose failure closes the store (the kernel calls
// no Stop for a hook whose Start failed).
func (m *booksModule) startRepairs(ctx context.Context, store *database.PebbleStore, extend func(step string)) error {
	// The repairs scan the ops tables page by page on parallel workers: they
	// raise a progress unit per page and batch, and the request for start
	// time is made here, on the hook's goroutine (startprogress.Run).
	if err := startprogress.Run(ctx, "books boot repairs", extend, store.RunBootRepairs); err != nil {
		return errors.Join(fmt.Errorf("books: boot repairs: %w", err), m.closeStore())
	}
	return nil
}

func (m *booksModule) closeStore() error {
	store := m.store.Load()
	if store == nil {
		return nil
	}
	database.SetGlobalStore(nil)
	database.SetBookChangeObserver(nil)
	m.releaseAppConfig()
	if restore := m.classIRestore.Swap(nil); restore != nil {
		(*restore)()
	}
	if err := store.Close(); err != nil {
		return fmt.Errorf("books: close the store: %w", err)
	}
	return nil
}

// Release tears down what Register built when the App never started it:
// boot failed after Register (app.New refusing at P7, the process defaults
// or Attach failing), or Run failed before the start hooks, so no hook will
// stop it. The server is released (server.ReleaseUnstarted, a no-op once its
// start hook has begun, which closes Stopped), then the store closed unless
// the repairs hook has begun, whose failure path or Stop closes it instead.
// When app.New failed the kernel has closed the core DB already; the store's
// Close then only drains books' own readers.
func Release(mod module.Module) {
	m, err := asBooks(mod)
	if err != nil {
		return
	}
	if srv := m.srv.Load(); srv != nil {
		srv.ReleaseUnstarted()
	}
	if !m.repairsBegan.Load() {
		if err := m.closeStore(); err != nil {
			bootLog.Warn("releasing the store of an unstarted boot: %v", err)
		}
	}
}

// Stopped is closed once books' server has stopped: its stop hook returned,
// its start hook failed (the kernel then calls no stop), or Release tore it
// down unstarted. It is closed at
// once when the server was never built (Register never ran: boot failed
// earlier, or books is disabled). The kernel abandons a stop hook at the
// budget, so serve waits on it before closing the store.
func Stopped(mod module.Module) <-chan struct{} {
	if m, err := asBooks(mod); err == nil {
		if srv := m.srv.Load(); srv != nil {
			return srv.Stopped()
		}
	}
	closed := make(chan struct{})
	close(closed)
	return closed
}

// configBinding is the config access Register bound the Facade over.
type configBinding struct{ acc module.ConfigAccess }

// file: core/kernel/kernel.go
// guid: 2f2f54dc-093c-4cea-9ec3-7078e672dc38

// Package kernel is core's boot machinery (06 §6.4.6): the boot-phase runner
// of 06 §6.5.1, the Registrar and Deps of each module, the collision checks
// across modules and core, and the supervisor of 06 §6.5.2. Apps never import
// it; package app is its only caller.
//
// The phases whose members exist at release R1 run: P1 (manifest validation
// and enablement), P2, P4a and P4b (storage open, checkpoint or fresh
// install, migrations; storage.go) when core.storage.path is set, P5
// (metrics and the router), P6 (Register), P7 (consumption of registrations)
// and P8 (the root handler). P0a, P0 and P3 arrive with config and the swap;
// their members are absent, not stubbed, and those phases are skipped (06
// §6.4.10). 06 §6.4.6 sketches kernel/catalog, kernel/services and
// kernel/supervisor packages; here they are files of this one package
// (kernel.go, boot.go, storage.go, supervisor.go) until the phases that fill
// them land.
package kernel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"iter"
	"log/slog"
	"net/http"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/auth/oidc"
	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/internal/bleveindex"
	"github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/ui"
	"github.com/falkcorp/mediacore/updater"
	"github.com/falkcorp/mediacore/version"

	"go.opentelemetry.io/otel/metric"
)

// Config is what app.New hands the kernel: the app.Options fields the kernel
// consumes, plus the kernel-only seams its tests inject.
type Config struct {
	AppID                 string // [a-z][a-z0-9]{1,15} (03 §3.6), checked in P1
	MetricNamespace       string // "" = metrics.DefaultNamespace
	ServiceName           string // "" = AppID
	Version               string // the app's release version: the resource's service.version
	ReservedAPINamespaces []string
	// TasksBoot is the F5 tasks switch (app.Options.TasksBoot): core registers
	// its own task kinds and the interim backends' kinds, and the start rule
	// (tasksNeeded) then starts the executor and the scheduler over them. false,
	// the default, registers none of core's kinds, so a boot whose modules
	// register no kind and find no stored run builds and starts nothing, exactly
	// as before the flip. Requires an open store (StoragePath).
	TasksBoot bool
	// lateOwners are a test's bodies for the two late-owner kinds, read only
	// with TasksBoot and without IntegrationsBoot (core_kinds.go).
	lateOwners lateOwnerBodies
	// IntegrationLegacyRoutes is app.Options.IntegrationLegacyRoutes: per
	// integration kind, the app's route that serves a health or test probe
	// core's integration routes do not answer yet. Read by no boot phase until
	// F7-09's flip mounts those routes.
	IntegrationLegacyRoutes IntegrationLegacyRoutes
	// DiagnosticsRoots are the app's library roots (app.Options), which the
	// diagnostics bundle and the health route's detail text write as
	// "<root:NAME>" (diagnostics.PathRoot). Called once when the identity
	// boot mounts the health routes and once when it builds the exporter. nil:
	// none, so every location is written "<path>".
	DiagnosticsRoots func() []diagnostics.PathRoot
	// BackupBoot is the F8 backup switch (app.Options.BackupBoot): the kernel
	// builds core backup over the identity boot's handles (backup_wire.go),
	// hands it to every module as Deps.RestorePoints, registers the four
	// core.backup.* kinds, mounts /api/core/v1/backups* and builds P0a's
	// swapper with the archive recheck. It requires IdentityBoot and
	// TasksBoot; a boot that sets it without both fails (fail closed).
	BackupBoot bool
	// IntegrationsBoot is the F7 integrations switch (app.Options
	// .IntegrationsBoot, integrations_boot.go): the kernel claims the
	// integrations owners and the index owner, builds the integrations
	// services at P5, hands them to the modules' Deps at P6, registers the
	// modules' adapters and AI capabilities, mounts the integration and
	// library-browse routes and registers the integration core kinds. It
	// requires IdentityBoot and TasksBoot; a boot that sets it without both
	// fails (fail closed).
	IntegrationsBoot bool
	// Adapters, OperatorInstances and LibraryExcludePaths are app.Options'
	// (read only with IntegrationsBoot).
	Adapters            []integrations.Descriptor
	OperatorInstances   map[integrations.Ref]integrations.AdapterID
	LibraryExcludePaths []string
	// LibraryExclusionMarkers is app.Options.LibraryExclusionMarkers (read
	// only with IntegrationsBoot).
	LibraryExclusionMarkers []string
	// CutoverCatalogs are app.Options.CutoverCatalogs: what P4b's validation
	// Registry is built from (read only with IntegrationsBoot).
	CutoverCatalogs []CutoverCatalog
	// BackupBeforeStage is the app's step before a restore's intent is
	// written (app.Options.BackupBeforeStage): it runs after the swapper's
	// own refusals and before its create, for every restore the service
	// stages, so a refused restore never runs it. nil runs nothing. Read only
	// with BackupBoot.
	BackupBeforeStage backup.BeforeStageFunc
	// Updater is app.Options.Updater: the app's release source, binary name and
	// asset namer for core's updater (05-updater §5U.3). The kernel claims
	// c/updater/ when it is set and the identity boot is declared, and with
	// the tasks switch also on builds the updater, registers the three
	// core.updater.* kinds, the core.updater component and the four
	// /api/core/v1/updater routes (updater.go, updaterDeclared). nil = no
	// updater; an offline command carries it for `updater fetch-release`.
	Updater *updater.Options
	// Logger replaces the log.Logging the kernel would build (tests).
	Logger *slog.Logger
	// LogOutput is where the kernel's log.Logging writes; nil = the stream of
	// core.log.output (os.Stderr by default). With Log.Output "file" it is
	// instead the stream that also receives each line while
	// Log.File.TeeStderr is true (nil = os.Stderr). Ignored when Logger is
	// set.
	LogOutput io.Writer
	// Log is the core.log section until config lands (F3), which supplies it
	// from the layers: nil = log.DefaultSettings(); a non-nil value is the
	// whole section (build it from log.DefaultSettings()), and an invalid
	// level, format or output fails boot (05-logging §6). An empty File.Path
	// defaults to logs/<AppID>.log. Ignored when Logger is set. Release R1
	// only: F3 deletes it.
	Log *log.Settings
	// LogDir is the directory the file output of Log (output "file") lives
	// under, opened as an *os.Root: core.paths.state_dir, resolved by the app
	// (05-logging §4 step 1). Required when Log.Output is "file"; unused
	// otherwise. It is not Config.StateDir, whose presence turns on P0a (the
	// pre-boot swap), which needs a store the log file does not.
	LogDir string
	// Notifier receives the readiness signals; nil = systemd's notify
	// protocol over NOTIFY_SOCKET (a no-op while that is unset).
	Notifier ReadinessNotifier
	// ExtendStart replaces the request every module's Deps.ExtendStart makes
	// to the service manager (tests); nil = EXTEND_TIMEOUT_USEC over
	// NOTIFY_SOCKET.
	ExtendStart func(step string)
	// Listen opens the listener of start step (7); nil = httpapi.Listen.
	Listen func(httpapi.ListenOptions, http.Handler, *slog.Logger) (Server, error)
	// Exit ends the process after a restart request's stop order; nil =
	// os.Exit. It is called with restartExitCode only, never 0.
	Exit func(code int)
	// BeforeTelemetry runs once in P5, after logging is built and before the
	// metrics Provider (and with it the resource and any OTLP exporter), with
	// core's "otel" logger. app.New sets it for Options.ProcessDefaults to
	// install the OTel SDK's value-dropping logger and error handler before
	// the SDK reads OTEL_* from the environment. An error fails boot.
	// Describe never calls it.
	BeforeTelemetry func(log *slog.Logger) error
	// ProcessLogging runs once in P5, right after BeforeTelemetry and so
	// before any module's Register, with the App's root logger and the
	// handler for the standard library log bridge. app.New sets it for
	// Options.ProcessDefaults to make the pipeline the process default
	// before module code builds its loggers: a service constructed during
	// Register that captures slog.Default() must capture the pipeline, not
	// the stock handler InstallProcessDefaults replaces afterwards. An error
	// fails boot. Describe never calls it.
	ProcessLogging func(root *slog.Logger, stdlib slog.Handler) error
	// Telemetry is app.Options.Telemetry, converted: the part of the
	// Provider's metrics.Options that the core.metrics and core.tracing
	// sections describe; from F3 core config fills it. nil = the Prometheus
	// scrape only. Describe ignores it (an offline generator builds no
	// exporter).
	Telemetry *Telemetry
	// Modules are the modules compiled into the app, enabled or not.
	Modules []module.Module
	// StoragePath is core.storage.path, absolute (05-storage §5S.4 step 1).
	// Set, the kernel runs P2, P4a and P4b over it with core/storage and
	// every module that declares storage as owners. "" = no store: boot is
	// refused when an enabled module declares storage. Describe never opens
	// the store.
	StoragePath string
	// StorageFS is the filesystem P2 opens the store on; the zero value is
	// the OS's. Tests only: coretest's harness passes storage.MemFS().
	StorageFS storage.FS
	// StorageClaimsShadow is core.storage.claims.mode=shadow, the emergency
	// dial (05-storage §5S.0 D-S2): out-of-claim point accesses (Get, Set,
	// Delete, a batch's ops) are logged, counted and allowed instead of
	// refused. It does not rescue a scan: iterators stay clipped to the
	// owner's claims in either mode, so a family the claims miss is invisible
	// to every listing even under shadow. The Warn is rate-limited per series
	// (powers of two). false = strict, the default.
	StorageClaimsShadow bool
	// StorageStateFiles is the state-file table the pre-migration checkpoint
	// copies (05-config §2.4; storage.OpenOptions.StateFiles).
	StorageStateFiles []storage.StateFile
	// FromRelease is the tag the pre-migration checkpoint records as
	// from_release (storage.OpenOptions.FromRelease); "" = none embedded.
	FromRelease string
	// StateDir is core.paths.state_dir, absolute, resolved once from
	// pre-boot inputs (06 §6.4.5 StateDir). Set, the kernel runs P0a, the
	// pre-boot swap, over <StateDir>/restore/ before the store opens, and
	// New refuses it without StoragePath. "" = no swap. Describe never runs
	// P0a.
	StateDir string
	// BeforeSwap runs in the offline restore and the offline reset after
	// every check passed and before the first write that stages or moves
	// anything, with core.storage.path. ABO's books removes its HNSW
	// clean-stop marker there, so the boot after the swap rebuilds the
	// vector graph instead of trusting one of the store being replaced. An
	// error stops the command with nothing staged or moved. Never called for
	// an --into copy, which replaces nothing. nil = none. Release R1 only:
	// the vector index becomes a derived index with the store's generation.
	BeforeSwap func(dbPath string) error
	// ArchiveExtract extracts an archive's store into storeDir, an empty
	// directory, for storage restore-offline --archive, and returns the
	// archive's ID for the intent (ABO: HEAD's backup format). nil refuses
	// --archive. Release R1 only: F8's backup extractor replaces it.
	ArchiveExtract func(ctx context.Context, archive, storeDir string) (string, error)
	// ResetHookTimeout bounds the reset hook's Run (05-storage §5S.3.15,
	// core.storage.swap.reset_hook_timeout); 0 = defaultResetHookTimeout.
	// Tests only until config lands (F3).
	ResetHookTimeout time.Duration
	// UI is app.Options.UI, the embedded shell bundle (07 §7.6). A non-zero
	// Bundle makes ui.Handler the "/" owner in P8; with a ServesSPA legacy
	// mount it is a P7 ProblemSPAOwner (FE-1). The zero Bundle mounts
	// nothing yet: a ServesSPA mount or nobody owns "/" (F9-01 wires the
	// non-zero case only; the placeholder for the zero Bundle is F9-03's).
	UI ui.Bundle
	// UIOptions is app.Options.UIOptions, merged into the ui.Options P8
	// builds (FE3-4). Ignored with a zero UI.
	UIOptions ui.AppOptions
	// UIPlaceholder is app.Options.UIPlaceholder: with a zero UI and no
	// ServesSPA mount, P8 mounts ui.Handler's placeholder page at "/".
	UIPlaceholder bool
	// ConfigOptions are the operator layers of the config boot: the app's
	// Environ, FilePath, Flags, Passthrough, EnvBindings and Retired
	// (app.Options.configOptions); the kernel adds AppID, the logger, the
	// clock, the boot-record root and the secrets. A boot that is not a
	// Describe builds core's layered config store from them at P0 (06
	// section 6.5.1), the secrets store at the start of P4b, and claims both
	// owners in the store.
	ConfigOptions config.Options
	// StateDirDefault is app.Options.StateDir: the compiled default of
	// core.paths.state_dir.
	StateDirDefault string
	// CoreDefaults are the app's compiled defaults of the core keys whose
	// default is the app's to name (app.Options.CoreDefaults).
	CoreDefaults CoreDefaults
	// IdentityBoot is app.Options.IdentityBoot: the app declares the identity
	// flip, so boot builds rbac, auth, audit serving and the events bus and runs
	// P4d steps 2-4 (identity_boot.go). false, the default, builds none of it:
	// the app boots as it did before F4-08. Temporary, as the F3 config gate
	// was: B10 deletes it with the flip that makes identity unconditional.
	IdentityBoot bool
	// ResolveAtom is the app's atom table for stage 13: it resolves the
	// rbac.LegacyAtom and rbac.LegacyCheck requirements of its legacy-mounted
	// routes (httpapi.Stage13Options.ResolveAtom). nil refuses every such
	// requirement. Read only when IdentityBoot is true. app.Options.ResolveAtom.
	ResolveAtom httpapi.AtomResolver
	// RouteCoRequirements is app.Options.RouteCoRequirements: requirements the
	// router ANDs onto a core route's own, for the whole route or for one
	// value of a path wildcard (httpapi.Options.CoRequirements). Boot is
	// refused, by Router.Build, for an entry it cannot prove narrows. nil or
	// empty changes nothing. Read by an identity boot (and Describe, which
	// builds the same router): without auth wiring a non-empty list is
	// refused.
	RouteCoRequirements []httpapi.CoRequirement
	// TaskStartCoRequirements is app.Options.TaskStartCoRequirements: one row
	// per task kind, a floor or a reviewed None. P7 judges it
	// (startCoRequirementProblems), completeness included, whenever a kind is
	// registered; constructTasks hands the floors to the executor and the task
	// routes.
	TaskStartCoRequirements []tasks.StartCoRequirement
	// DisplayName is the app's human name (app.Options.DisplayName), reported
	// by GET /api/core/v1/modules. Read only when IdentityBoot is true.
	DisplayName string
	// ArchivePrefix is app.Options.ArchivePrefix: the prefix of the app's
	// backup archives and of its revocation journal's file name and header
	// (<prefix>revocations.journal). "" is <AppID>_.
	ArchivePrefix string
	// AuthOptions and Authenticators are app.Options.Auth and
	// app.Options.Authenticators, read only by the identity boot (P5 builds the
	// auth service with them; P7 hands it each enabled module's Registrar.
	// AuthMethod specs).
	AuthOptions    auth.Options
	Authenticators []auth.Extension

	// AccountResolver is app.Options.AccountResolver: the late handle of the
	// OIDC account resolver. Read only by the identity boot: P5 builds an
	// oidc.Resolver over the identity stores and the auth service (its
	// AccountLock is that service, so a sign-in takes the one e-mail lock every
	// account creator holds), binds it here, and closeCore unbinds it. nil
	// builds no resolver.
	AccountResolver *oidc.LateResolver

	// beforeP5 is called once with the kernel after P4d and before P5, the
	// last point at which Importers still reach an rbac catalog that is not
	// frozen (P5 builds and freezes it). Unexported: only this package's
	// tests set it, to exercise what a Cutover step sees at P4b through a real
	// boot. nil, the production value, does nothing.
	beforeP5 func(k *Kernel) error
}

// Telemetry mirrors app.Telemetry field for field, so app converts one into
// the other without copying fields by hand (the kernel cannot import app):
// the OTLP metric push, the OTLP span exporter and the resource attributes
// of the kernel's Provider. The propagator needs no option: the Provider's
// is always W3C trace context plus baggage.
type Telemetry struct {
	OTLP        *metrics.OTLPMetrics
	Tracing     *metrics.OTLPTracing
	Environment string
	InstanceID  string
}

// ModuleState mirrors app.ModuleState (06 §6.4.5): one module's resolved
// state.
type ModuleState struct {
	ID              module.ID
	Version         string
	Enabled         bool
	Disabled        string
	RestartRequired bool
}

// Description mirrors app.Description's R1 fields: core's OpenAPI document and
// each module's.
type Description struct {
	Core    []byte
	OpenAPI map[string][]byte
}

// disabledByDefault is ModuleState.Disabled for a module whose manifest says
// DefaultEnabled: false. Until config lands (F3) no layer can set
// core.modules.<id>.enabled, so the default is the only reason.
const disabledByDefault = "default"

// Kernel is one booted app: the catalog of modules, the services P5 built, the
// registrations P6 recorded and the handler P8 assembled. Run supervises it.
type Kernel struct {
	// legacySPA is a ServesSPA legacy mount owning "/" (consume); without
	// one and without a UI bundle, P8 mounts the placeholder.
	legacySPA bool
	cfg       Config
	notifier  ReadinessNotifier
	exit      func(int)
	listen    func(httpapi.ListenOptions, http.Handler, *slog.Logger) (Server, error)

	// startWin is the running hook Start's window, which Deps.ExtendStart
	// extends (supervisor.go).
	startWin startWindow

	entries []*entry // every module, in ID order (P1)
	timings []phaseTiming

	log       *slog.Logger   // core's kernel logger
	logging   *log.Logging   // nil when Config.Logger is set
	journal   *kernelJournal // the system-log journal; nil unless the tasks switch is on (journal.go)
	redactor  *log.Redactor
	provider  *metrics.Provider
	uiScope   *metrics.Scope // uiMetricsScope; P8 only, single goroutine
	scope     *metrics.Scope // "<namespace>.kernel"
	logScope  *metrics.Scope // "<namespace>.log" (logmetrics.go); nil without a pipeline
	bootPhase metric.Float64Gauge
	router    *httpapi.Router
	handler   http.Handler

	store *kernelStore // P2 on; nil when no store was opened (storage.go)
	// docs is modulehttp's view of the built OpenAPI documents (identity boot
	// only; identity_mount.go), filled after Router.Build.
	docs *documents

	// The F2 foundation's boot products (F2-16). Each is built where the
	// phases of 06 §6.5.1 put it, and each is nil until then: rbacCat at P5
	// (declareCoreCatalog), coreCfg at P7 and only when tasks need it (the
	// defaults-only core config, taskconfig.go, Kernel.coreConfig), audit
	// after P4a and before P4b (buildAudit), healthReg and reporters at P4c
	// (buildHealth), tasks at P4c (stores) and P7 (the start rule), dataMig
	// when a manifest declares data migrations (storageOptions).
	rbacCat *rbac.Catalog
	coreCfg *coreConfig
	// perimeterStop ends the core.http subscription followPerimeter made; nil
	// before start step 7.
	perimeterStop func()
	// sectionCache is the section cache a test handed the boot in its
	// bootseam.Seams (read at the start of the boot), for the layered store
	// P0 builds and the core config built at P7; nil in every production boot.
	sectionCache *config.SectionCache
	// stageSvcs are the core services that stage module runs
	// (stageServices): the ones a test's bootseam.Seams.StageServices
	// declared; none in a production boot on a branch that wires no service.
	stageSvcs []stageService
	// configStoreSeen is bootseam.Seams.ConfigStore (newConfigStore); nil in
	// every production boot.
	configStoreSeen func(any)
	audit           *audit.Store
	auditSc         *metrics.Scope // "<namespace>.audit"
	healthReg       *health.Registry
	reporters       kernelReporters
	// healthSup is the supervisor Run step (3a) built (health_wire.go):
	// the heartbeat's watchdog ping and the stop's STOPPING=1. healthStop
	// ends the checks and the heartbeat; healthMu guards it, because
	// closeCore may run on another goroutine than Run.
	healthSup  *health.Supervisor
	healthMu   sync.Mutex
	healthStop func()
	// startup is the startup table (startup_table.go), built before P0 with
	// the core rows, attached to healthReg at P4c, handed to modules as
	// Deps.Startup at P6 and given their rows at P7; nil in Describe.
	startup *startupTable
	// integ is the integrations services (integrations_boot.go), built at P5
	// under Config.IntegrationsBoot; nil otherwise and in Describe. integStager
	// is the AI router's late-bound stager, bound after constructTasks. index
	// is the full-text index engine built beside them, indexRun its reconciler
	// once Run started it.
	integ       *integrationsServices
	integStager *lateStager
	// derivedStager is step (3a)'s boot stager (executor.BootStager, service
	// "derived"), bound by bindDerivedStager right after constructTasks built
	// the executor; nil when no derived index or core index is registered.
	derivedStager tasks.Stager
	index         *bleveindex.Engine
	indexRun      *indexRunner
	// backup is core backup (backup_wire.go), built at P6 before the modules
	// register when Config.BackupBoot holds; nil otherwise.
	backup *backup.Svc
	// updater is core's updater (updater.go), built at P6 by registerCoreKinds
	// when updaterDeclared holds; nil otherwise.
	updater *updater.Updater
	// diag is core.diagnostics (diagnostics_wire.go): the directory the
	// identity boot opens at P5 for the health routes, and the exporter
	// registerCoreKinds builds at P6; nil until then and in every other boot.
	diag *kernelDiagnostics
	// healthMx is the health series attachHealthMetrics registered, which
	// the diagnostics bundle counts into; nil without a registry.
	healthMx *health.Metrics
	tasks    *kernelTasks
	// core is core's own task registration (core_kinds.go), set at the end of P6
	// when the tasks switch is on; nil otherwise.
	core    *entry
	dataMig *DataMigrations
	// imp are the importers Manifest.Cutover receives, bound at the start of
	// P4b once the stores they write through are open (cutover_importers.go).
	// importerCfg and importerSec are what P4b binds: nil until the config
	// boot and the secrets store are wired (F3-07), so every Cutover step
	// still refuses with module.ErrImporterNotBound.
	imp         *lateImporters
	importerCfg config.Importer
	importerSec secrets.Importer
	// importerAllowRegen is core.secrets.allow_key_regen as bindCoreStores read
	// it; false until then. P4b binds it, with the Legacy reader, into the
	// Importers a Cutover func holds (Importers.AllowKeyRegen).
	importerAllowRegen bool
	// ident is the identity boot's state (identity_boot.go): nil unless the app
	// declared Config.IdentityBoot and the boot got to P4b.
	ident *identityBoot
	// events is the App's one events bus (events.go), built at P5 for an app
	// that declared the identity flip; nil otherwise.
	events *kernelEvents
	// cfgBoot is the layered config store: built at P0, loaded at P3, bound to
	// the DB layer at P4b and attached at P4d. nil for Describe, which does no
	// I/O and so has no boot.
	cfgBoot *configBoot
	// sec is the open secret store (a store open): opened
	// at the start of P4b, closed before the store (storage.go closeStorage).
	sec *kernelSecrets
	// settingHandles are the live handles of the enabled modules' declared
	// sections, by path, registered at P3 (RegistrarConfig.Settings).
	settingHandles map[config.Path]any
	swap           *kernelSwap // P0a on; nil when P0a did not run (swap.go)
	build          string      // the binary ID, once computed (swap.go)
	// swapLock is the swap lock this kernel holds (exclusive through P0a
	// and shared from its end, storage.LockSwapShared for an offline open,
	// storage.LockSwapExclusive for an offline swap), released by closeCore
	// after the store closed; nil when none.
	swapLock io.Closer
	// logClosers close the file output and its os.Root, after logging.
	logClosers []io.Closer

	hooks     []moduleHook
	workers   []moduleWorker
	lifecycle *Lifecycle

	lateMu    sync.Mutex
	lateStops []chan struct{} // closed when each stopInBackground goroutine ends (supervisor.go)

	ran       atomic.Bool
	closeOnce sync.Once
	closeErr  error
}

// entry is one module as the catalog sees it.
type entry struct {
	mod     module.Module
	man     module.Manifest
	enabled bool
	held    string // ModuleState.Disabled when storage holds an enabled module (storage.go)
	// disabledBy is ModuleState.Disabled for a module a config layer turned off
	// (config_boot.go applyBootEnabled); "" = the manifest default.
	disabledBy string
	rec        module.Registrations // P6, enabled modules only
	// tasksDep and healthDep are the forwarders behind the module's Deps.Tasks
	// and Deps.Health, built at P6 and bound at P7 (module_tasks.go); nil for
	// a disabled module, which never ran Register.
	tasksDep  *moduleTasks
	rowsDep   *moduleTaskRows
	healthDep *moduleHealth
}

// New runs the boot phases that exist (P1, P5, P6, P7, P8). It starts no
// module code that runs on its own (hooks, workers) and no listener. On any
// error everything P5 built is closed in reverse and nil is returned
// (COR-24).
func New(ctx context.Context, c Config) (*Kernel, error) {
	return boot(ctx, c, false)
}

// Describe runs P1, P5, P6 and P7 with every module enabled and its logging
// discarded, then Router.Build without serving (06 §6.4.5 Describe, COR2-13),
// and returns core's OpenAPI document and each module's. Nothing is left
// running. It skips P2 to P4 whatever Config.StoragePath says, so it opens no
// store, touches no state directory and does no I/O beyond what Register
// itself is forbidden to do (§6.4.1); a module's Deps.Storage handles are
// zero values there.
func Describe(ctx context.Context, c Config) (Description, error) {
	k, err := boot(ctx, c, true)
	if err != nil {
		return Description{}, err
	}
	d, err := k.describe()
	if cerr := k.closeCore(ctx, time.Now().Add(defaultShutdownBudget)); cerr != nil && err == nil {
		err = cerr
	}
	if err != nil {
		return Description{}, err
	}
	return d, nil
}

// Handler is the root handler P8 built. Serving it without Run marks no
// checkpoint record served (Run's start step (0), markServed); App.Handler
// says what that means for an embedder.
func (k *Kernel) Handler() http.Handler { return k.handler }

// Routes is the router's Routes(): every route P8 built, for coretest's R6
// gate (06 §6.4.8 AssertRoutesHavePermissions; R1-37's seam).
func (k *Kernel) Routes() iter.Seq[httpapi.RouteInfo] { return k.router.Routes() }

// Provider is the metrics Provider P5 built: the App's private registry,
// MeterProvider, TracerProvider and propagator. package app reads it for
// InstallProcessDefaults and for the composition root's R1 handle on the
// served registry (05-metrics §6 R1 row).
func (k *Kernel) Provider() *metrics.Provider { return k.provider }

// RootLogger is the App's process default logger: Logging.Root(), which
// carries no module attribute (core's own loggers, CoreLogger, carry
// module=core), or Config.Logger when the kernel adopted one.
// InstallProcessDefaults makes it slog's default.
func (k *Kernel) RootLogger() *slog.Logger {
	if k.logging != nil {
		return k.logging.Root()
	}
	if k.cfg.Logger != nil {
		return k.cfg.Logger
	}
	return slog.New(slog.DiscardHandler)
}

// StdlibLogHandler is the handler the standard library log bridge writes to:
// the pipeline's adapter handler (Logging.Handler()), whose records are not
// Record.Process, so a third-party library's log.Print line is never an
// Activity row. With an adopted Config.Logger it is that logger's handler. The
// one place this choice is made: boot's ProcessLogging hook and
// app.InstallProcessDefaults both take it from here.
func (k *Kernel) StdlibLogHandler() slog.Handler {
	if k.logging != nil {
		return k.logging.Handler()
	}
	return k.RootLogger().Handler()
}

// Logging is the App's log pipeline, for the taps and the process defaults
// of the composition root. nil when the kernel adopted Config.Logger (tests);
// the caller must not Close it, closeCore does.
func (k *Kernel) Logging() *log.Logging { return k.logging }

// CoreLogger is core's logger for one subsystem (module=core).
func (k *Kernel) CoreLogger(subsystem string) *slog.Logger { return k.coreLog(subsystem) }

// familyTaken is the boot error for a second owner of a Prometheus family
// refused while the app was booting (05-metrics §8: fail-closed during boot;
// after it the second owner stays a no-op and the token is raised). The
// Provider logged the family and both owners when it refused.
func (k *Kernel) familyTaken(when string) error {
	if k.provider == nil || !slices.Contains(k.provider.Degraded(), metrics.DegradedFamilyTaken) {
		return nil
	}
	return fmt.Errorf("kernel: %w %s (the %s log line names the family and both owners)",
		metrics.ErrFamilyTaken, when, metrics.DegradedFamilyTaken)
}

// Modules reports every module compiled into the app, in ID order.
func (k *Kernel) Modules() []ModuleState {
	out := make([]ModuleState, 0, len(k.entries))
	for _, e := range k.entries {
		s := ModuleState{ID: e.man.ID, Version: e.man.Version, Enabled: e.enabled}
		if !e.enabled {
			s.Disabled = disabledByDefault
			if e.disabledBy != "" {
				s.Disabled = e.disabledBy
			}
			if e.held != "" {
				s.Disabled = e.held
			}
		}
		out = append(out, s)
	}
	return out
}

// describe builds the OpenAPI documents of core and of every enabled module.
func (k *Kernel) describe() (Description, error) {
	core, err := k.document("core", version.Version)
	if err != nil {
		return Description{}, err
	}
	d := Description{Core: core, OpenAPI: make(map[string][]byte)}
	for _, e := range k.entries {
		if !e.enabled {
			continue
		}
		b, err := k.document(string(e.man.ID), e.man.Version)
		if err != nil {
			return Description{}, err
		}
		d.OpenAPI[string(e.man.ID)] = b
	}
	return d, nil
}

// document is one owner's OpenAPI document with info.version set: the
// module's Manifest.Version, version.Version for core (05-http-api §7).
func (k *Kernel) document(owner, ver string) ([]byte, error) {
	doc, err := k.router.OpenAPI(owner)
	if err != nil {
		return nil, fmt.Errorf("kernel: OpenAPI of %s: %w", owner, err)
	}
	doc.Info.Version = ver
	return doc.JSON()
}

// importers returns the kernel's late-bound Cutover importers, built on
// first use.
func (k *Kernel) importers() *lateImporters {
	if k.imp == nil {
		k.imp = &lateImporters{}
	}
	return k.imp
}

// catalog is P1: every manifest, enabled or not; IDs against the reserved
// names; MinCoreVersion against version.Version; enablement (06 §6.5.1 P1).
// Static checks only. The legacy-claims collision check of 06 §6.4.6 is
// httpapi's one rule (Router.Claim, 05-http-api §4.9); the kernel hands every
// manifest's claims to the router in P7, where a collision is reported. At
// R1 nothing between P1 and P7 opens or writes anything, so the later check
// fails boot at the same point of no consequence.
func (k *Kernel) catalog(describe bool) error {
	var probs []module.Problem
	if !validName(k.cfg.AppID) {
		probs = append(probs, module.Problem{Kind: module.ProblemInvalidID,
			Detail: fmt.Sprintf("app ID %q is not [a-z][a-z0-9]{1,15} (app.Options.AppID, 03 §3.6)", k.cfg.AppID)})
	}
	// The first segment of every manifest's LegacyPrefixes is a reserved ID
	// for every other module (FE2-11).
	legacy := make(map[string][]module.ID)
	for _, m := range k.cfg.Modules {
		if m == nil {
			continue
		}
		man := m.Manifest()
		for _, p := range man.LegacyPrefixes {
			if s := firstSegment(p); s != "" && !slices.Contains(legacy[s], man.ID) {
				legacy[s] = append(legacy[s], man.ID)
			}
		}
	}
	core := module.ReservedIDs()
	seen := make(map[module.ID]bool)
	for i, m := range k.cfg.Modules {
		if m == nil {
			probs = append(probs, module.Problem{Kind: module.ProblemInvalidID,
				Detail: fmt.Sprintf("module %d of app.New is nil", i)})
			continue
		}
		man := m.Manifest()
		id := man.ID
		switch {
		case !validName(string(id)):
			probs = append(probs, module.Problem{Module: id, Kind: module.ProblemInvalidID,
				Detail: fmt.Sprintf("ID %q is not ^[a-z][a-z0-9]{1,15}$ (03 §3.6)", id)})
		case module.IsReserved(id, core):
			probs = append(probs, module.Problem{Module: id, Kind: module.ProblemReservedID,
				Detail: fmt.Sprintf("ID %q is a path segment or namespace core owns (module.ReservedIDs)", id)})
		case slices.Contains(k.cfg.ReservedAPINamespaces, string(id)):
			probs = append(probs, module.Problem{Module: id, Kind: module.ProblemReservedID,
				Detail: fmt.Sprintf("ID %q is reserved by app.Options.ReservedAPINamespaces", id)})
		default:
			if owners := slices.DeleteFunc(slices.Clone(legacy[string(id)]), func(o module.ID) bool { return o == id }); len(owners) > 0 {
				probs = append(probs, module.Problem{Module: id, Kind: module.ProblemReservedID,
					Detail: fmt.Sprintf("ID %q is the first segment of a LegacyPrefixes entry of module %s", id, owners[0])})
			}
		}
		if seen[id] {
			probs = append(probs, module.Problem{Module: id, Kind: module.ProblemDuplicateID,
				Detail: fmt.Sprintf("two modules declare ID %q", id)})
			continue
		}
		seen[id] = true
		if p, ok := coreTooOld(id, man.MinCoreVersion); ok {
			probs = append(probs, p)
		}
		k.entries = append(k.entries, &entry{mod: m, man: man, enabled: describe || man.DefaultEnabled})
	}
	slices.SortFunc(k.entries, func(a, b *entry) int { return strings.Compare(string(a.man.ID), string(b.man.ID)) })
	probs = append(probs, resetHookProblems(k.entries)...)
	probs = append(probs, importedRoleProblems(k.entries)...)
	// Every manifest's TaskLedger and DataMigrations, enabled or not: they stay
	// known while the module is disabled (06 §6.4.2).
	probs = append(probs, ledgerProblems(k.entries)...)
	probs = append(probs, dataMigrationProblems(k.entries, k.importers())...)
	probs = append(probs, settingsProblems(k.entries)...)
	probs = append(probs, requirementProblems(k.entries)...)
	probs = append(probs, rewriteProblems(k.entries)...)
	return joined(probs)
}

// resetHookProblems is P1's one-hook rule (05-storage §5S.3.15: at most one
// module of an App declares a reset hook, so a reset boot never orders two
// file wipes): every declaring module after the first, in ID order, is a
// ProblemResetHook; so is a declared hook without Plan or Run. A disabled
// module's hook counts: the manifest stays known while the module is off.
func resetHookProblems(entries []*entry) []module.Problem {
	var probs []module.Problem
	var first module.ID
	for _, e := range entries {
		h := e.man.ResetHook
		if h == nil {
			continue
		}
		if h.Plan == nil || h.Run == nil {
			probs = append(probs, module.Problem{Module: e.man.ID, Kind: module.ProblemResetHook,
				Detail: "ResetHook declares no Plan or no Run"})
		}
		if first != "" {
			probs = append(probs, module.Problem{Module: e.man.ID, Kind: module.ProblemResetHook,
				Detail: fmt.Sprintf("module %s already declares the App's one ResetHook", first)})
			continue
		}
		first = e.man.ID
	}
	return probs
}

// register is P6: for each enabled module in ID order, its Registrar and
// Deps, Register, Err, Close. The Registrar's Context is cancelled when New
// returns or New's ctx is cancelled (06 §6.4.3, COR-24).
func (k *Kernel) register(ctx context.Context) error {
	regCtx, cancel := context.WithCancel(ctx)
	defer cancel()
	var probs []module.Problem
	var errs []error
	for _, e := range k.entries {
		if !e.enabled {
			continue
		}
		id := e.man.ID
		scope, err := k.provider.Module(string(id))
		if err != nil {
			errs = append(errs, fmt.Errorf("kernel: metrics scope of module %s: %w", id, err))
			continue
		}
		e.tasksDep, e.healthDep, e.rowsDep = &moduleTasks{}, &moduleHealth{}, &moduleTaskRows{}
		deps := module.Deps{Module: id, Log: k.moduleLog(id), Metrics: scope, ExtendStart: k.extendStart(id),
			RequestRestart: k.lifecycle.RequestRestart, Storage: k.storageHandles(id), Secrets: k.secretsScope(id),
			State: k.moduleState(ctx), SecretsKeyringExported: k.keyringExported(),
			Config: k.configAccess(e.man), Tasks: e.tasksDep, Health: e.healthDep, TaskRows: e.rowsDep,
			RestorePoints: k.restorePoints(), Startup: k.startup.table()}
		k.applyIdentityDeps(&deps, e.man)
		k.applyIntegrationsDeps(&deps, e.man)
		r := module.NewRegistrar(module.RegistrarConfig{
			AI:       k.registrarAI(),
			Context:  regCtx,
			Deps:     deps,
			HTTP:     k.router.ModuleGroup(string(id)),
			Settings: declaredSettings(e.man, k.settingHandles),
			Compat:   k.compatFor(id),
			// Err is read once, below: a call after Close (from a goroutine
			// Register started, against 06 §6.4.1) would otherwise vanish.
			AfterClose: func(p module.Problem) {
				k.log.Error("kernel: registrar call after Register returned; ignored", "module", p.Module, "problem", p.Error())
			},
		})
		err = callRegister(e.mod, r)
		e.rec = r.Close()
		recorded, hasRecorded := errors.AsType[*module.ValidationError](r.Err())
		if hasRecorded {
			probs = append(probs, recorded.Problems...)
		}
		// Register commonly ends with "return r.Err()" (06 §6.12.1): that
		// error is the registrar's own problems, already collected above.
		if _, isOwn := errors.AsType[*module.ValidationError](err); err != nil && !(isOwn && hasRecorded) {
			errs = append(errs, fmt.Errorf("kernel: module %s: Register: %w", id, err))
		}
	}
	return errors.Join(append(errs, joined(probs))...)
}

// callRegister calls Register, turning a panic into an error: a module that
// panics while registering fails boot like one that returns an error.
func callRegister(m module.Module, r *module.Registrar) (err error) {
	defer func() {
		if p := recover(); p != nil {
			err = fmt.Errorf("panic: %v", p)
		}
	}()
	return m.Register(r)
}

// consume is P7 at R1: every manifest's claims (a disabled module's stay
// reserved), each enabled module's public route names, its legacy mounts with
// the one "/" owner (ProblemSPAOwner), the mount post-checks of 03 §3.6, and
// the hooks and workers the supervisor runs, and the router's legacy-mount
// admission (the module's auth method names).
// AuthMethods' specs, LogPathRules and LogOtherUserData stay recorded
// otherwise: their consumers (auth, the redactor's live rules, the journal)
// land later.
func (k *Kernel) consume() error {
	// The registrations of Registrar.Tasks and Registrar.Resources are checked
	// with the claims: every problem of P7 is reported together (tasks_checks.go).
	probs := k.taskProblems()
	// The integrations switch's P7 (integrations_boot.go): the router's
	// catalog freezes, the derived-index registrations and the Required kinds.
	probs = append(probs, k.consumeIntegrations()...)
	// The router records each refusal for Build as well; P7 fails on the
	// first report, so Build never repeats one.
	//
	// A disabled module's names and claims stay reserved (06 §6.5.1 P1;
	// 05-http-api §4.9): its /api/<id>/ is claimed like an enabled module's
	// (ModuleGroup claimed those at P6), and core's /api/core/ was claimed at
	// P5, so a legacy prefix over either collides now, not on the day the
	// module is enabled. They are claimed before any legacy prefix, so the
	// collision is the prefix owner's.
	for _, e := range k.entries {
		if !e.enabled {
			id := string(e.man.ID)
			probs = append(probs, problemsFrom(e.man.ID, k.router.Claim(id, "/api/"+id+"/"))...)
		}
	}
	for _, e := range k.entries {
		for _, p := range e.man.LegacyPrefixes {
			probs = append(probs, problemsFrom(e.man.ID, k.router.Claim(string(e.man.ID), p))...)
		}
	}
	spaOwner := module.ID("")
	defer func() { k.legacySPA = spaOwner != "" }()
	for _, e := range k.entries {
		if !e.enabled {
			continue
		}
		id := e.man.ID
		k.router.AllowPublic(string(id), e.man.PublicRoutes...)
		declared := make([]string, 0, len(e.man.LegacyPrefixes))
		for _, p := range e.man.LegacyPrefixes {
			declared = append(declared, firstSegment(p))
		}
		for _, m := range e.rec.Mounts {
			if m.ServesSPA {
				if !k.cfg.UI.IsZero() {
					probs = append(probs, module.Problem{Module: id, Kind: module.ProblemSPAOwner,
						Detail: "a ServesSPA legacy mount and a non-zero app.Options.UI both claim \"/\" (FE-1)"})
					continue
				}
				if spaOwner != "" {
					probs = append(probs, module.Problem{Module: id, Kind: module.ProblemSPAOwner,
						Detail: fmt.Sprintf("a second ServesSPA legacy mount; module %s already owns \"/\" (FE-1)", spaOwner)})
					continue
				}
				spaOwner = id
			}
			probs = append(probs, k.checkMountSegments(id, declared, m)...)
			probs = append(probs, problemsFrom(id, k.router.MountLegacy(m))...)
		}
		// The admission Build applies to the mounts' manifests (05-http-api
		// §8.2, SEC2-17): an OwnAuth route names a method this module
		// registered. Legacy authentication mode is the Registrar's check (P6).
		methods := make([]string, 0, len(e.rec.AuthMethods))
		for _, spec := range e.rec.AuthMethods {
			methods = append(methods, string(spec.Method))
		}
		k.router.AllowAuthMethods(string(id), methods...)
		for _, h := range e.rec.Hooks {
			k.hooks = append(k.hooks, moduleHook{module: id, hook: h})
		}
		for _, w := range e.rec.Workers {
			k.workers = append(k.workers, moduleWorker{module: id, worker: w})
		}
	}
	return joined(probs)
}

// checkMountSegments is P7's post-check of one mount (06 §6.5.1 P7, 03 §3.6):
// every TopSegments and SPAShared entry is the first segment of one of its
// module's declared LegacyPrefixes, and no other module's ID equals one.
func (k *Kernel) checkMountSegments(owner module.ID, declared []string, m httpapi.LegacyMount) []module.Problem {
	var probs []module.Problem
	for _, seg := range slices.Concat(m.TopSegments, m.SPAShared) {
		if !slices.Contains(declared, seg) {
			probs = append(probs, module.Problem{Module: owner, Kind: module.ProblemRouteOutsidePrefix,
				Detail: fmt.Sprintf("legacy mount segment %q is not the first segment of a Manifest.LegacyPrefixes entry", seg)})
		}
		for _, e := range k.entries {
			if e.man.ID != owner && string(e.man.ID) == seg {
				probs = append(probs, module.Problem{Module: e.man.ID, Kind: module.ProblemReservedID,
					Detail: fmt.Sprintf("ID %q is a top-level segment of module %s's legacy mount", seg, owner)})
			}
		}
	}
	return probs
}

// handlerPhase is P8: the "/" owner, Router.Build, its errors mapped to
// problems, and the shell-segment check (06 §6.5.1 P8). A non-zero
// Config.UI makes ui.Handler the owner, mounted with Router.SPA and HEAD's
// Basic-gate asset exemption (FE5-10); otherwise a ServesSPA mount or nothing
// owns "/".
func (k *Kernel) handlerPhase() error {
	var probs []module.Problem
	if !k.cfg.UI.IsZero() && k.cfg.UI.AppID() != k.cfg.AppID {
		probs = append(probs, module.Problem{Kind: module.ProblemUIAppIDMismatch, Detail: fmt.Sprintf("bundle app ID %q differs from configured app ID %q", k.cfg.UI.AppID(), k.cfg.AppID)})
	}
	var spaPred func(*http.Request) bool
	// An app that asked for it (UIPlaceholder) with no bundle and no ServesSPA
	// mount still gets ui.Handler at "/": over the zero Bundle it is the
	// API-only placeholder page (FE2-10, I1).
	if !k.cfg.UI.IsZero() || (k.cfg.UIPlaceholder && !k.legacySPA) {
		// The predicate is taken after Build, so it holds every claim, mount
		// and infra route; no request reaches the handler before then.
		probs = append(probs, problemsFrom("", k.mountUI(func(r *http.Request) bool { return spaPred(r) }))...)
	}
	h, err := k.router.Build()
	spaPred = k.router.NonSPA()
	probs = append(probs, problemsFrom("", err)...)
	nonSPA := k.router.NonSPASegments()
	for _, seg := range ui.ReservedSegments() {
		if slices.Contains(nonSPA, seg) {
			probs = append(probs, module.Problem{Kind: module.ProblemSPASegmentCollision,
				Detail: fmt.Sprintf("shell route segment %q is a legacy mount's TopSegments entry and not in its SPAShared, so a page load could never reach the shell (FE2-7)", seg)})
		}
	}
	if err := joined(probs); err != nil {
		return err
	}
	k.handler = h
	return k.fillDocuments()
}

// mountUI builds ui.Handler over Config.UI with Config.UIOptions merged in
// (FE3-4) and mounts it as the "/" owner. nonSPA is the router's predicate
// (handlerPhase binds it after Build). The handler's two metric
// families go to the core "ui" scope (07 §7.16). core.ui.* is not bound yet,
// so the handler runs on ui.DefaultSettings until the config flip hands it
// the section's Handle.
func (k *Kernel) mountUI(nonSPA func(*http.Request) bool) error {
	opts := ui.Options{AppOptions: k.cfg.UIOptions, NonSPA: nonSPA, Logger: k.log}
	sc, err := k.uiMetricsScope()
	if err != nil {
		return err
	}
	opts.Metrics = sc
	return k.router.SPA(ui.Handler(k.cfg.UI, opts), httpapi.SPAOptions{
		BasicExemptAssets: ui.BasicExemptAssets,
		BuildID:           k.cfg.UI.BuildID(),
	})
}

// uiMetricsScope returns the core "ui" metrics scope, created on first use.
// A Provider hands each scope out once (metrics.ErrScopeTaken), and three
// packages record on it: ui.Handler, internal/modulehttp and internal/uihttp
// (07 §7.16). So the kernel owns the one scope and its label keys, the union
// of the three, and every mount that needs it calls here. nil without a
// Provider (Describe, tests).
func (k *Kernel) uiMetricsScope() (*metrics.Scope, error) {
	if k.provider == nil {
		return nil, nil
	}
	if k.uiScope == nil {
		sc, err := k.provider.Core("ui", "outcome", "kind", "module", "directive", "build_id", "status")
		if err != nil {
			return nil, fmt.Errorf("kernel: ui metrics scope: %w", err)
		}
		k.uiScope = sc
	}
	return k.uiScope, nil
}

// routerKinds maps the registration errors of httpapi's Router to the
// ProblemKind that names the same rule (06 §6.4.7). Anything else is a
// registration httpapi refuses for its shape: ProblemInvalidRegistration.
func routerKinds() []struct {
	err  error
	kind module.ProblemKind
} {
	return []struct {
		err  error
		kind module.ProblemKind
	}{
		{httpapi.ErrNoPermission, module.ProblemRouteWithoutPermission},
		{httpapi.ErrOutsideClaim, module.ProblemRouteOutsidePrefix},
		{httpapi.ErrPrefixCollision, module.ProblemLegacyPrefixCollision},
		{httpapi.ErrForeignScope, module.ProblemPermissionNamespace},
		{httpapi.ErrUnknownScope, module.ProblemUndeclaredPermission},
		{httpapi.ErrOwnAuthMethod, module.ProblemLegacyAuth},
	}
}

// problemsFrom turns a Router error (errors.Join of several, from Build) into
// one Problem per leaf, each keeping its httpapi error for errors.Is. Build's
// errors name their owner in the text only, so their Problem.Module is "".
func problemsFrom(owner module.ID, err error) []module.Problem {
	var probs []module.Problem
	for _, leaf := range leaves(err) {
		kind := module.ProblemInvalidRegistration
		for _, bk := range routerKinds() {
			if errors.Is(leaf, bk.err) {
				kind = bk.kind
				break
			}
		}
		probs = append(probs, module.NewProblem(owner, kind, leaf))
	}
	return probs
}

// leaves flattens a tree of errors.Join values into its leaves.
func leaves(err error) []error {
	if err == nil {
		return nil
	}
	j, ok := err.(interface{ Unwrap() []error })
	if !ok {
		return []error{err}
	}
	var out []error
	for _, e := range j.Unwrap() {
		out = append(out, leaves(e)...)
	}
	return out
}

// joined is a *module.ValidationError of probs, or nil.
func joined(probs []module.Problem) error {
	if len(probs) == 0 {
		return nil
	}
	return &module.ValidationError{Problems: probs}
}

// coreTooOld compares MinCoreVersion with version.Version. An empty value is
// no check; a value that is not MAJOR.MINOR.PATCH cannot be shown to be met,
// so it fails closed with the same kind.
func coreTooOld(id module.ID, min string) (module.Problem, bool) {
	if min == "" {
		return module.Problem{}, false
	}
	need, ok := parseVersion(min)
	if !ok {
		return module.Problem{Module: id, Kind: module.ProblemCoreTooOld,
			Detail: fmt.Sprintf("MinCoreVersion %q is not MAJOR.MINOR.PATCH", min)}, true
	}
	have, ok := parseVersion(version.Version)
	if !ok || slices.Compare(have[:], need[:]) < 0 {
		return module.Problem{Module: id, Kind: module.ProblemCoreTooOld,
			Detail: fmt.Sprintf("needs core %s, this is core %s", min, version.Version)}, true
	}
	return module.Problem{}, false
}

// parseVersion reads "MAJOR.MINOR.PATCH" with decimal parts and no prefix or
// suffix.
func parseVersion(s string) ([3]int, bool) {
	var v [3]int
	parts := strings.Split(s, ".")
	if len(parts) != 3 {
		return v, false
	}
	for i, p := range parts {
		if p == "" || len(p) > 9 {
			return v, false
		}
		for _, c := range p {
			if c < '0' || c > '9' {
				return v, false
			}
			v[i] = v[i]*10 + int(c-'0')
		}
	}
	return v, true
}

// validName reports [a-z][a-z0-9]{1,15}, the module ID and app ID pattern
// (03 §3.6).
func validName(s string) bool {
	if len(s) < 2 || len(s) > 16 || s[0] < 'a' || s[0] > 'z' {
		return false
	}
	for _, c := range s[1:] {
		if (c < 'a' || c > 'z') && (c < '0' || c > '9') {
			return false
		}
	}
	return true
}

// firstSegment is the first path segment of a claim: "api" of "/api/v1/",
// "ping" of "/ping"; "" for "/" or a value that is not a path.
func firstSegment(p string) string {
	rest, ok := strings.CutPrefix(p, "/")
	if !ok {
		return ""
	}
	seg, _, _ := strings.Cut(rest, "/")
	return seg
}

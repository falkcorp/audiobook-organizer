// file: internal/books/options.go
// guid: 3c47c7cc-6394-498f-977b-0d0fb19df982

package books

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/cockroachdb/pebble/v2/vfs"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/server"
	system "github.com/falkcorp/audiobook-organizer/internal/server/handlers/system"
	"github.com/falkcorp/audiobook-organizer/internal/telemetry"
	"github.com/falkcorp/mediacore/app"
	coreauth "github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/storage/restorejournal"
	"github.com/falkcorp/mediacore/ui"
)

// ABO's identity on core (03 §3.6, 05-metrics §2): the app ID, the metric
// namespace every served family carries and the OTel service name. They are
// the values HEAD's telemetry used, so no series changes name.
const (
	// AppID is Options.AppID. main's --version-json prints it as "app", the
	// value the updater's self-test compares with its own app ID (06 §6.4.5),
	// so both read this one constant.
	AppID           = "abo"
	metricNamespace = "audiobook_organizer"
	serviceName     = "audiobook-organizer"
	displayName     = "Audiobook Organizer"

	// archivePrefix is Options.ArchivePrefix: the prefix HEAD's backup writer gives
	// every archive it names, "audiobooks_<database type>_<YYYYMMDD_HHMMSS><ext>"
	// (internal/backup/backup.go CreateBackup, with the database type "pebble" the
	// only one a core-storage boot opens), and so the prefix core's backup
	// catalogue lists and prunes by and its revocation journal's file name and
	// header carry (<backup dir>/<prefix>revocations.journal). Core's default is
	// "<AppID>_", which would leave every archive an install already holds
	// unrecognised by restore and retention. Serve and the offline commands read
	// the one value, so a journal one writes is the file the other finds.
	archivePrefix = "audiobooks_pebble_"
)

// ServeInputs are the values of serve books needs.
type ServeInputs struct {
	// Server is HEAD's listener flags (--host, --port, the timeouts, the TLS
	// pair, --http3-port, --external-url). Its StartupSteps is ignored:
	// Register hands the server the App's startup table (Deps.Startup), so
	// /health reports every degraded step.
	Server server.ServerConfig
	// Telemetry is the config snapshot HEAD's InitOTEL read: before the
	// stored settings and env overrides apply (books' settings boot, in
	// Register), so the OTLP endpoints, interval and environment come from
	// where they always did.
	Telemetry config.Config
	// Boot is the command line's contribution to core's config boot: the flags
	// the operator set and the --config file (BootInputs). The zero value is
	// the environment and the compiled defaults alone.
	Boot BootInputs
	// FromRelease is the pre-freeze release's tag main embeds (09 §9.2.1), the
	// from_release the pre-migration checkpoint records. "" = none embedded.
	FromRelease string
	// LogOut is the stream the log pipeline prints to, beside the file when
	// there is one; nil is os.Stdout, where HEAD's lines went.
	LogOut io.Writer
	// UI is the embedded web UI (main's UIBundle, 07 §7.6.3): the kernel's
	// ui.Handler serves it as the "/" owner. The zero Bundle (a build without
	// embed_frontend) mounts nothing unless UIPlaceholder is set.
	UI ui.Bundle
	// UIPlaceholder asks core for its API-only placeholder page at "/" when
	// UI is zero (app.Options.UIPlaceholder): serve sets it for a binary
	// built without the embedded frontend, so "/" is not a 404 there.
	UIPlaceholder bool
}

// Options is ABO's app.Options for release R1 (06 §6.4.10, 05-config
// §1.12.1), for mod, the value Module returned:
//
//   - ABO's identity and build version;
//   - the store core opens: the one core's step 0 resolves from the layers
//     (ResolveBootPaths; no compiled database path is handed over). StateDir is
//     the state directory it chose, which core's ResolveStateDir must agree
//     with; StorageStateFiles is the state-file table the first-boot
//     checkpoint copies (StateFiles);
//   - CoreDefaults: ABO's compiled defaults of core.http.listen and
//     core.http.client_ip_header (coreDefaults); the listener, perimeter and
//     shutdown budget are core config keys, read by the kernel at start step
//     7 from the layered store (serve's flags are flag layers, BootInputs);
//   - R1Listen: HEAD's listener stack behind the perimeter shim
//     (internal/server R1Listener);
//   - Telemetry: HEAD's OTLP tracing and metric push and its environment;
//   - ReservedAPINamespaces: the ABS protocol's /api/<seg> names;
//   - LogOutput, R1Log and StateDir: the log pipeline's stream, its level
//     (log_level, --log-level) and its file under the state directory
//     (logSettings); the activity feed is a tap on the pipeline, registered
//     by Attach;
//   - ProcessDefaults: serve calls app.InstallProcessDefaults, so New
//     installs the OTel SDK's value-dropping logger and error handler before
//     it builds the Provider and the OTLP exporters, which read OTEL_* from
//     the environment (HEAD's InitOTEL installed its sink first for the same
//     reason).
func Options(mod module.Module, in ServeInputs) (app.Options, error) {
	m, err := asBooks(mod)
	if err != nil {
		return app.Options{}, err
	}
	cfg := in.Server
	m.cfg.Store(&cfg)

	// One resolver owns the store path and the state directory: core's step
	// 0 over the environment, the flags and the operator file. Books asks it
	// here, before app.New, because its state-file table, its swap check and
	// its Manifest need both; the boot resolves the same layers again and
	// must agree. The kernel's P0 runs that resolution as the
	// EnsureSecureStateDir row of the startup table; this read precedes the
	// kernel, so it is no step, and a failure here stops serve the same way.
	dbPath, stateDir, err := ResolveBootPaths(context.Background(), mod, in.Boot)
	if err != nil {
		return app.Options{}, fmt.Errorf("failed to resolve the store and the state directory: %w", err)
	}
	m.stateDir = stateDir
	m.dbPath, m.version = dbPath, telemetry.Version()
	snap := config.Snapshot()
	// ABO's log file lives under the state directory (core.log.file.path,
	// 05-logging section 11 item 1).
	logCfg, warn := logSettings(snap.LogLevel, m.stateDir)
	if warn != "" {
		fmt.Fprintln(os.Stderr, "Warning: "+warn)
	}
	// Before app.New runs P0a: whether it may swap the store, which voids
	// the HNSW clean-stop marker Register takes (swapVoidReason).
	m.swapVoid = swapVoidReason(m.stateDir)
	// The store is whatever the layers named, which core's step 0 resolves
	// again to the path ResolveBootPaths returned. StateDir is that step's
	// result, so the log directory (app.ResolveStateDir, environment only)
	// agrees with it when the default could not be created and the state sits
	// beside a store named by a flag.
	o := bootOptions(in.Boot)
	ao := app.Options{
		RetiredConfigNames:    o.RetiredConfigNames,
		ConfigEnvBindings:     o.ConfigEnvBindings,
		ConfigPassthrough:     o.ConfigPassthrough,
		ConfigFile:            o.ConfigFile,
		ConfigFlags:           o.ConfigFlags,
		AppID:                 AppID,
		MetricNamespace:       metricNamespace,
		ServiceName:           serviceName,
		DisplayName:           displayName,
		Version:               m.version,
		ReservedAPINamespaces: reservedAPINamespaces(),
		CoreDefaults:          coreDefaults,
		R1Listen:              m.r1Listen,
		Telemetry:             telemetryFromConfig(in.Telemetry),
		LogOutput:             logStream(in.LogOut),
		R1Log:                 &logCfg,
		ProcessDefaults:       true,
		StateDir:              m.stateDir,
		StorageStateFiles:     StateFiles(dbPath),
		FromRelease:           in.FromRelease,
		ArchivePrefix:         archivePrefix,
		UI:                    in.UI,
		UIPlaceholder:         in.UIPlaceholder,
		UIOptions:             m.uiOptions(),
	}
	// The kernel's tasks switch rides books' one predicate, so core's kinds and
	// books' registrations cannot be on apart (tasks_flip.go).
	ao.TasksBoot = tasksFlipOn()
	// Set whatever the flip says (design task-start-app-corequirement 3.3):
	// every row names a known kind either way, and P7 refuses a boot that
	// registers a kind with no row.
	ao.TaskStartCoRequirements = taskStartCoRequirements()
	if tasksFlipOn() {
		// core.diagnostics.export is native: books contributes its sections
		// (Register, diagnostics_sections.go). The two late-owner kinds,
		// release-holds and batch-poll, run on their native bodies under the
		// integrations switch (integrations_flip.go).
		ao.DiagnosticsRoots = diagnosticsRoots
	}
	// The backup switch rides books' one predicate (backup_flip.go): core
	// backup, its routes and kinds, and books' step before a restore's intent.
	if backupFlipOn() {
		ao.BackupBoot = true
		ao.BackupBeforeStage = m.beforeRestoreStage
	}
	if identityOn() {
		if err := m.identityOptions(&ao); err != nil {
			return app.Options{}, err
		}
	}
	// Core's updater (F8-04b): this app's release source and the asset name
	// its releases publish (CoreOptions). The kernel registers the three
	// core.updater.* kinds, the core.updater health component and the
	// /api/core/v1/updater routes over it only on a boot with the identity
	// flip and the tasks switch both on (kernel.updaterDeclared); HEAD's gin
	// update routes and their scheduler are gone.
	coreOpts := CoreOptions()
	ao.Updater = &coreOpts
	// The integrations switch (integrations_flip.go): the store's directory and
	// the state directory are the app's own, skipped by the library walkers.
	if integrationsFlipOn() {
		if err := declareIntegrations(&ao, m.liveOLStore, filepath.Dir(dbPath), m.stateDir); err != nil {
			return app.Options{}, err
		}
	}
	return ao, nil
}

// declareIdentity is the identity declaration serve and every offline command
// share, and the ONE place that makes it. Options and OfflineOptions both
// reach it under identityOn, so the two cannot disagree again (F4-08: the
// offline options did not declare it, and users reset-password and storage
// journal-queue refused with kernel.ErrIdentityNotDeclared after the flip).
//
// It sets:
//   - Options.IdentityBoot. Offline it is what the identity commands check
//     before they open anything, and what puts core's identity owners (c/auth,
//     c/rbac, c/backup) in the owner list and the app's store in
//     Config.WantsStore for EVERY offline open, as it does for serve's, so an
//     offline open of a flipped store reads the keyspaces the flip moved
//     instead of refusing them as foreign.
//   - ConfigFlags with the identity pins (the session cookie's name, at the
//     flag layer, the highest operator layer), so the effective core.auth.*
//     configuration an offline command reads (reset-password reads the password
//     policy through it) is the one a serve boot resolves.
//
// It leaves out what only the serve boot reads, on purpose: ResolveAtom (stage
// 13's atom table, the HTTP mount), AccountResolver and Authenticators (the
// Access extension and its resolver handle, bound at P5, which need
// identityWiring and its verifier) and Auth (the bootstrap token's file name,
// read by P4d's BootWrites; the OIDC callback base, read by the HTTP mount;
// the imported key prefixes and the invite session's lifetime, read by P5). An
// offline open runs none of P4d's BootWrites, P5 or the mount:
// kernel.openOfflineIdentity runs its own subset (the config, secret and audit
// stores and the revocation journal component), and reset-password's hash and
// policy come from the config's core.auth.* settings and core's default hasher,
// neither of which an Options field changes.
func declareIdentity(ao *app.Options) {
	ao.IdentityBoot = true
	ao.ConfigFlags = identityConfigFlags(ao.ConfigFlags)
}

// identityOptions adds the identity boot's inputs to ao (identityOn only): the
// shared declaration (declareIdentity), then what only serve reads: stage 13's
// atom table, the Access extension and the account resolver handle it holds,
// and the auth options (the bootstrap token's file name and the rest). The
// declaration core would refuse a piece of (a catalog that does not build, a
// seed role with nothing) fails here, before anything opens, not at P2.
func (m *booksModule) identityOptions(ao *app.Options) error {
	w, err := newIdentityWiring(configOwnerEmail)
	if err != nil {
		return err
	}
	m.idw = w
	declareIdentity(ao)
	ao.ResolveAtom = atomsForStage13()
	ao.AccountResolver = w.resolver
	ao.Authenticators = []coreauth.Extension{w.ext}
	// ProtectOwner keys are owner-only once an owner is set; the kernel derives
	// whether one is from the extension's own OwnerSet (the registered
	// Authenticators), so config and the owner gate read one fact. Until an owner
	// is set they are operator-only, as before the flip (appconfig/ownerroot.go):
	// the owner is set on the server, never by whichever admin signs in first.
	ao.OwnerKeysOperatorOnlyUntilOwnerSet = true
	ao.Auth = identityAuthOptions()
	return nil
}

// OfflineOptions is ABO's app.Options for core's offline commands
// (app.OfflineCommands, 06 §6.4.5), which cmd wraps as cobra commands: the
// identity, the store and state directory serve's Options names, so an
// offline command and serve always reach the same database, serve's
// state-file table and the HNSW marker removal before a swap
// (database.DiscardHNSWCleanStop). It sets no archive extractor:
// storage restore-offline --archive reads through core's backup.ExtractStore,
// which takes both formats (mediacore-backup/1, what core.backup.create
// writes since F8-04a, and HEAD's legacy-abo/0). HEAD's internal/backup
// extractor read only legacy-abo/0, so setting it here refused every archive
// the running build makes (F6/F8 rehearsal 1, 2026-12-09). It reads the loaded config (the root command's
// PersistentPreRun loads it) and builds no server, logging pipeline or
// telemetry. readOnly is the command's own declaration for its arguments
// (app.Command.ReadOnly): a read-only command's resolve creates no state
// directory and refuses where none exists, as its open will.
func OfflineOptions(boot BootInputs, readOnly bool) (app.Options, error) {
	dbPath, stateDir, err := resolveBootPaths(context.Background(), Module(), boot, readOnly)
	if err != nil {
		return app.Options{}, err
	}
	// The offline commands that read the loaded config (scan, diagnostics,
	// the CLI's own prints) get the store the layers named, as HEAD's
	// InitConfig gave them the database_path it resolved.
	config.Mutate(func(c *config.Config) { c.DatabasePath, c.DatabaseType = dbPath, "pebble" })
	coreOpts := CoreOptions()
	o := bootOptions(boot)
	ao := app.Options{
		RetiredConfigNames: o.RetiredConfigNames,
		ConfigEnvBindings:  o.ConfigEnvBindings,
		ConfigPassthrough:  o.ConfigPassthrough,
		ConfigFile:         o.ConfigFile,
		ConfigFlags:        o.ConfigFlags,
		CoreDefaults:       coreDefaults,
		AppID:              AppID,
		ArchivePrefix:      archivePrefix,
		// serve's Version: the binary ID a staged swap records hashes it, so
		// a reset or restore staged offline must carry the one the serve
		// boot computes, or its P0a rejects the intent as another binary's.
		Version:  telemetry.Version(),
		StateDir: stateDir,
		// The state files serve's checkpoints copy (the encryption key):
		// storage restore-offline puts a checkpoint's copies back over them,
		// and the offline open reads the same table serve's open does.
		StorageStateFiles: StateFiles(dbPath),
		// Before storage restore-offline or storage reset stages or moves
		// anything, with every check passed: the HNSW clean-stop marker
		// vouches that the snapshot beside the store is the graph of its
		// rows, and the swap replaces those rows, so the marker goes and the
		// boot after the swap reconciles the snapshot instead of trusting it
		// (seams.d/R1-15.md, the cross-seam row on the P0a swap). A marker
		// that may still vouch stops the command with nothing staged or
		// moved. The commands run with the service stopped (the swap lock,
		// taken exclusively), so no live HNSW store writes it again.
		R1BeforeSwap: database.DiscardHNSWCleanStop,
		// The process logger, through internal/logger (the slog guard):
		// prune-checkpoints logs each deletion beside its stdout report.
		Logger: logger.FromContext(context.Background()).With("subsystem", "offline"),
		// updater fetch-release: the release source of this app's own
		// releases, with the asset name they publish (CoreOptions); F8-04
		// hands the kernel the same.
		Updater: &coreOpts,
	}
	// The identity commands (users reset-password, storage journal-queue) run
	// only for an app that declared the identity boot: the same declaration
	// serve makes, from the same helper (see declareIdentity for what is and is
	// not carried offline).
	if identityOn() {
		declareIdentity(&ao)
	}
	// The integrations switch, as serve declares it, so the offline open
	// claims the same owners (integrations_flip.go).
	if integrationsFlipOn() {
		if err := declareIntegrations(&ao, nil, filepath.Dir(dbPath), stateDir); err != nil {
			return app.Options{}, err
		}
	}
	return ao, nil
}

// OfflineModule is the books module core's offline commands run over
// (app.OfflineCommands' mods): Module() with the database and state directory
// opts names (OfflineOptions' StateDir and Version, and the store its layers
// resolve to). An offline command reads the module's Manifest to plan the same
// migration list serve boots with, and the flip's steps (the level step, M2,
// M8, the retired claims) are declared only for a module that knows its
// database (declaresFlip), so a module built without it would plan none of them
// and `storage migrate --dry-run` would report a list serve does not run. With
// opts that name no state directory (the help listing's identity-only Options)
// it is Module(), and no I/O happens. If the store cannot be resolved here
// (OfflineStorePath) the module names no database, and the command's own open
// reports the failure.
func OfflineModule(opts app.Options) module.Module {
	m := Module().(*booksModule)
	if opts.StateDir == "" {
		return m
	}
	dbPath, err := OfflineStorePath(opts)
	if err != nil {
		return m
	}
	m.dbPath, m.stateDir, m.version = dbPath, opts.StateDir, opts.Version
	return m
}

// OfflineStorePath is the store path an offline command over opts (the value
// OfflineOptions returned) opens: core's step 0 over the layers opts carries,
// the resolution OfflineOptions asked for and an offline open repeats, so they
// agree by construction. It creates nothing (app.LookupStorage): OfflineOptions
// already created or required the state directory, and config check, whose
// Options never resolved one, must not create it. It is "" when opts name no
// state directory (the help listing's identity-only Options).
func OfflineStorePath(opts app.Options) (string, error) {
	if opts.StateDir == "" {
		return "", nil
	}
	dbPath, _, err := app.LookupStorage(context.Background(), opts, []module.Module{Module()})
	return dbPath, err
}

// swapVoidReason is why a boot must not trust the HNSW clean-stop marker
// because of the swap slot under stateDir, "" when it may. A staged or
// in-flight swap is applied by this boot's pre-boot swap (P0a, inside
// app.New), which replaces the store and leaves hnsw/ beside it alone, so a
// marker on disk describes the rows from before the swap. Every stager
// discards the marker before it writes the intent (OfflineOptions'
// R1BeforeSwap, the live restore's BeforeStage); this covers a marker
// written after that, by a build from before the swap slot run between the
// stage and this boot, say. A slot that cannot be read voids too (fail
// closed).
//
// Read in Options because P0a empties the slot whatever it does, and core
// tells modules nothing of what P0a did. A swap staged after this read and
// before P0a takes the swap lock exclusively is covered by its stager's own
// discard: the stager holds the lock exclusively (offline) or marks the
// running store diverged (live), so nothing writes a marker between its
// discard and this boot's P0a.
func swapVoidReason(stateDir string) string {
	st, err := restorejournal.ReadSlot(vfs.Default, stateDir)
	switch {
	case err != nil:
		return fmt.Sprintf("the swap slot under %s could not be read, so this boot's pre-boot swap may replace the store: %v", stateDir, err)
	case st.Busy():
		return fmt.Sprintf("this boot's pre-boot swap may replace the store (%v)", st.Err())
	}
	return ""
}

// errNoDatabasePath is Options' refusal of an empty database_path: core
// would open a new, empty store at its own default path, and books would
// serve an empty library looking healthy.
var errNoDatabasePath = errors.New("books: database_path is empty; set DATABASE_PATH or --db to the Pebble store")

// storagePath is HEAD's database path as core.storage.path: absolute, as
// HEAD's open resolved a relative one against the working directory.
func storagePath(dbPath string) (string, error) {
	if strings.TrimSpace(dbPath) == "" {
		return "", errNoDatabasePath
	}
	abs, err := filepath.Abs(dbPath)
	if err != nil {
		return "", fmt.Errorf("books: database_path %q: %w", dbPath, err)
	}
	return abs, nil
}

// StateFiles is ABO's state-file table (05-config §2.4): the files the
// pre-migration checkpoint copies beside the store. gap_fill is HEAD's
// config.yaml beside the database. HEAD's .encryption_key left the table in
// R3: nothing reads it (R3-03), and legacy-file-cleanup deletes it. A file that
// does not exist is skipped by the checkpoint.
func StateFiles(dbPath string) []storage.StateFile {
	return []storage.StateFile{
		{Label: "gap_fill", Path: gapFillPath(dbPath)},
	}
}

// gapFillPath is HEAD's config.yaml beside the database (config.ConfigFilePath):
// the file the checkpoint copies and M2 imports the gap-fill values of.
func gapFillPath(dbPath string) string { return filepath.Join(filepath.Dir(dbPath), "config.yaml") }

// coreDefaults is ABO's compiled defaults of the core keys whose default the
// specs leave to the app (05-http-api section 10). core.http.listen defaults
// to one interface, as --host always did ("localhost"), and
// core.http.client_ip_header to the header the tunnel connectors set
// (CF-Connecting-IP, client_trust.go): core's own defaults, all interfaces and
// the peer's address, would widen a bare install and blind the trusted-proxy
// list. An operator value, a flag or a stored value beats both.
//
// core.index.max_term_searchers is raised from core's 1024 to 1<<20 because
// HEAD's bleve index ran with no term-searcher cap: a wildcard or prefix that
// matches more than 1024 distinct terms answers at HEAD and would be
// index.ErrTooBroad on core's default (05-storage §5S.3.8). PROVISIONAL: the
// value only keeps HEAD's behaviour for any query a real library can produce;
// it is to be replaced by one measured on a copy of the production library
// (the largest expansion its users' queries reach, with headroom) before or at
// the F7-09 flip, which is when the engine first reads it.
//
// core.updater.channel_manifest_url names the release-channels branch this
// repository's release-channels.yml keeps (releaseChannelsURL), so serve's
// updater follows the bleeding-edge, nightly and stable manifests and checks
// each download's SHA-256 against them (05-updater 5U.13 item 8). The key is
// operator-only (config file, env or flag; never Settings). An operator who
// sets it to "" in the config file or with a flag goes back to the GitHub
// releases source; an empty ABO_CORE_UPDATER_CHANNEL_MANIFEST_URL counts as
// unset (core config's empty-is-unset rule) and keeps this default.
var coreDefaults = app.CoreDefaults{
	HTTPListen:                "localhost:8484",
	HTTPClientIPHeader:        "CF-Connecting-IP",
	IndexMaxTermSearchers:     indexMaxTermSearchers,
	UpdaterChannelManifestURL: releaseChannelsURL,
}

// indexMaxTermSearchers is ABO's provisional core.index.max_term_searchers
// (see coreDefaults).
const indexMaxTermSearchers = 1 << 20

// telemetryFromConfig is HEAD's InitOTEL configuration as app.Telemetry:
// tracing when a trace collector is set (OTEL_EXPORTER_OTLP_ENDPOINT), the
// metric push when its own collector is set (never derived from the trace
// one), and the deployment environment. Core config fills app.Telemetry from
// F3, and this mapping goes with ABO's telemetry.Config (05-metrics §6). The instance ID is left to core, which draws one
// per Provider: ABO has one Provider, so metrics and traces share it.
func telemetryFromConfig(c config.Config) *app.Telemetry {
	t := &app.Telemetry{Environment: c.TelemetryEnvironment}
	if c.OTelExporterOTLPEndpoint != "" {
		t.Tracing = &metrics.OTLPTracing{Endpoint: c.OTelExporterOTLPEndpoint}
	}
	if c.OTelMetricsOTLPEndpoint != "" {
		t.OTLP = &metrics.OTLPMetrics{
			Endpoint: c.OTelMetricsOTLPEndpoint,
			Insecure: c.OTelMetricsOTLPInsecure,
			Interval: telemetry.ParseMetricsInterval(c.OTelMetricsOTLPInterval),
		}
	}
	return t
}

// r1Listen is books' app.Options.R1Listen: HEAD's listener stack for the
// server Register built, with serve's flags. With no server built (books
// disabled, so Register never ran) there is no HEAD stack to open, and the
// App gets core's own listener, what a nil R1Listen would have given it.
func (m *booksModule) r1Listen(o httpapi.ListenOptions, h http.Handler, log *slog.Logger) (app.R1Server, error) {
	srv := m.srv.Load()
	if srv == nil {
		ln, err := httpapi.Listen(o, h, log)
		if err != nil {
			return nil, err
		}
		return ln, nil
	}
	ln, err := srv.R1Listen(m.serveConfig())(o, h, log)
	if err != nil {
		return nil, err
	}
	return ln, nil
}

// Attach binds what needs the App once New has returned, before Run: the
// store gets core's admin surface (checkpoint, compaction, flush, size
// estimates, the collector's sample) and becomes the provider throttle
// registry's process-scoped store; the legacy client_golang families
// register on the App's Provider registry, which the gin /metrics route then
// serves (05-metrics §6, §13 item 2), the activity feed becomes a tap on
// the App's log pipeline, and GET /system/status's posture tokens read the
// App's checkpoint health (the storage_checkpoint_* tokens, 05-health
// §5H.10 R1). A disabled books (no store or server built) has nothing to
// attach. Restores are core backup's (backup_flip.go).
func Attach(mod module.Module, a *app.App) error {
	m, err := asBooks(mod)
	if err != nil {
		return err
	}
	if store := m.store.Load(); store != nil {
		store.AttachStorageAdmin(a.StorageAdmin())
	}
	srv := m.srv.Load()
	if srv == nil {
		return nil
	}
	if identityOn() {
		var admin migrationReader // an interface holding a nil *storage.Admin would read as non-nil
		if sa := a.StorageAdmin(); sa != nil {
			admin = sa
		}
		if err := identityStoreReady(context.Background(), srv.UnderCoreIdentity(), admin); err != nil {
			return err
		}
	}
	p := a.Metrics()
	if err := srv.AttachMetrics(p.Registerer(), p.Gatherer()); err != nil {
		return fmt.Errorf("books: attach the served registry: %w", err)
	}
	tapActivity(a, srv.ActivityLogWriter())
	srv.SetConfigAtoms(atomsWithScope)
	srv.SetPostureTokens(func() []system.PostureToken { return postureTokens(a, time.Now()) })
	// Books' /health is served from the App's registry (05-health §5H.3.3,
	// OPS-27): its readiness and core.storage's probe.
	srv.SetHealthSnapshot(a.HealthSnapshot)
	return nil
}

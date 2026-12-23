// file: core/app/options.go
// guid: 55e09ad5-34c8-4d0f-b8d5-117718ebf0ed

package app

import (
	"context"
	"io"
	"log/slog"
	"net"
	"net/http"

	"github.com/falkcorp/mediacore/auth"
	"github.com/falkcorp/mediacore/auth/oidc"
	"github.com/falkcorp/mediacore/backup"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/health/diagnostics"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/kernel"
	"github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
	"github.com/falkcorp/mediacore/ui"
	"github.com/falkcorp/mediacore/updater"
)

// Options configure one process (06 §6.4.5). Zero values are valid defaults
// unless noted. These are the R1 fields that need no storage (06 §6.4.10)
// and F3's config lists, plus the shell's UI and UIOptions (F9-01) and the
// identity flip's Authenticators and Auth (recorded here, read by no boot
// phase until F4-08's wiring), and the integrations flip's Adapters and the
// fields beside IntegrationsBoot (F7-09).
type Options struct {
	AppID string // app identifier, [a-z][a-z0-9]{1,15} (03 §3.6), e.g. "abo"
	// MetricNamespace is the namespace of every series the App emits: core's
	// own, <MetricNamespace>_<subsystem>_<what>, and the modules',
	// <MetricNamespace>_<what> while the app ships one module and
	// <MetricNamespace>_<ID>_<what> with two or more ([a-z][a-z0-9_]*;
	// default "mediacore"). ABO passes "audiobook_organizer".
	MetricNamespace string
	// ServiceName is the OTel resource's service.name, and the fixed
	// server.address of the HTTP instruments core's stage 2 records (never the
	// request's Host header). The kernel passes this one value as
	// metrics.Options.ServiceName and as httpapi.Options.ServerName. Default
	// AppID; ABO passes "audiobook-organizer".
	ServiceName string
	// ReservedAPINamespaces are the second segments under /api that the app's
	// unprefixed surfaces occupy (ABO: the ABS unversioned /api/<seg> names);
	// the kernel adds them to the reserved IDs in P1 so no module can take
	// them (03 §3.6). Unprefixed top-level segments come from
	// Manifest.LegacyPrefixes instead (FE2-11).
	ReservedAPINamespaces []string
	// DisplayName is the app's human name, e.g. "Audiobook Organizer". The
	// kernel reports it as the app's name in GET /api/core/v1/modules; read
	// only by an identity boot (IdentityBoot).
	DisplayName string
	Version     string // the app's release version (the resource's service.version)

	// EnvPrefix is the prefix of every env name (05-config §1.3,
	// [A-Z][A-Z0-9]{1,15}); default strings.ToUpper(AppID) (ABO: "ABO").
	EnvPrefix string
	// StateDir is the compiled default of core.paths.state_dir, a pre-boot
	// key resolved once per process by ResolveStateDir (05-config §1.7). At
	// R1's skeleton no phase reads the state directory (P0a and storage land
	// later); an app that touches state files before or outside New calls
	// ResolveStateDir.
	StateDir string
	// CoreDefaults are the app's compiled defaults of the core keys whose
	// default the specs leave to the app (05-http-api §10). A zero field is
	// core's own default. Like StateDir they are defaults: an operator value,
	// a flag or a stored value beats them, and they lock nothing.
	CoreDefaults CoreDefaults
	// ConfigFile is optional; layered under env/flags/DB overrides
	// (05-config). Read once config lands (F3).
	ConfigFile string

	// RetiredConfigNames are the app's retired env names and file keys (ABO:
	// generated from its rename table, 05-config §1.12.3), handed to
	// config.Options.Retired. A retired name is never read: one set for a
	// ProtectAdmin+ or secret key refuses boot naming the canonical name,
	// any other is ignored with a warning, and `<app> config check` lists
	// them (05-config §1.3.6); core holds no app name (03 R1). From F3; ABO
	// passes it from F3-07 (options_config.go).
	RetiredConfigNames []config.RetiredName
	// ConfigEnvBindings are the app's ecosystem env names for passthrough
	// paths (ABO: OPENAI_API_KEY and OPENAI_BASE_URL onto
	// integrations.ai.openai.{api_key, url}), handed to
	// config.Options.EnvBindings; core and module keys declare theirs with
	// config.EnvBinding (05-config §1.3.1). From F3; ABO passes it from F3-07.
	ConfigEnvBindings []config.EnvName
	// ConfigPassthrough reports the operator-layer paths config reads raw and
	// owns no section for (ABO: the integrations.<kind>.<instance>.<field>
	// paths its rename table stages, 05-metadata M1), handed to
	// config.Options.Passthrough. Core places an env binding only onto a path
	// a registered section owns or this accepts, so an app that lists a
	// ConfigEnvBindings entry for an integrations path must set it too: with
	// the binding's env name set and no predicate, boot fails "which no
	// registered section owns". nil accepts no path. From F3-07.
	ConfigPassthrough func(config.Path) bool
	// ConfigFlags are the flags the operator set on the command line, by the
	// config path each one sets (05-config §1.3.3): the app builds them with
	// config.FromFlagSet's rule (only a flag the operator explicitly set, never
	// a default, so a default never locks a key) and its own table of flag name
	// to path. They are the highest operator layer, handed to
	// config.Options.Flags. A flag that names a secret key is refused when the
	// config loads (it would show in the process list). Copied, so the
	// caller's map stays its own. From F3-07.
	ConfigFlags map[config.Path]string
	// OwnerKeysOperatorOnlyUntilOwnerSet, handed to
	// config.Options.OwnerKeysOperatorOnlyUntilOwnerSet, makes every ProtectOwner
	// key unwritable through the API while no owner is set, for every actor, so
	// the keys that decide who the owner is can be set only on the operator
	// layers (environment, file, flag) until an owner exists. false keeps the
	// admin-writable rule: an interactive admin may write them while no owner
	// is set. Whether an owner is set is not the app's to pass: the kernel derives
	// it from Authenticators (an extension with Spec.OwnerVerifier whose
	// OwnerSet reports true), the rule core.auth.owner.required follows, so
	// config and the owner gate cannot disagree. true therefore needs such an
	// extension: the kernel refuses to boot without one.
	OwnerKeysOperatorOnlyUntilOwnerSet bool
	// Args/Env feed the flag and env layers; nil means
	// os.Args[1:]/os.Environ(). At R1's skeleton only ResolveStateDir reads
	// Env; the flag layer arrives with config (F3).
	Args []string
	Env  []string

	// Authenticators are the app's identity extensions (05-authn §3.3; ABO:
	// internal/cfaccess), wired by the kernel with auth's extension
	// registration. This compile-time list is the ONLY place a MethodSpec may
	// be Interactive or set MayChangeCredentials, and the only place an
	// OwnerVerifier may come from; modules register their methods with
	// Registrar.AuthMethod, which refuses all three (SEC2-16). nil = none.
	// Not read until F4-08's boot wiring.
	Authenticators []auth.Extension // {Authenticator, Spec auth.MethodSpec, Order}

	// AccountResolver is the late handle of the OIDC account resolver, for an
	// identity extension that resolves a verified claim to a local user (ABO:
	// internal/cfaccess). The app builds it with oidc.NewLateResolver, gives
	// the same handle to the extension it puts in Authenticators and to this
	// field. Read only by an identity boot (IdentityBoot): P5 builds the
	// resolver over core's identity stores with the auth service as its
	// account lock, so a sign-in creates and links accounts under the one
	// e-mail lock auth's own creators hold, and binds it; close unbinds it.
	// Until it is bound the handle refuses every claim
	// (oidc.ErrResolverUnbound), so an extension that holds it admits nobody
	// before the boot or on a boot that never declared IdentityBoot. nil
	// builds no resolver (hello and new apps).
	AccountResolver *oidc.LateResolver

	// Auth is the app's compile-time auth configuration (05-authn §3.2
	// auth.Options): accepted API-key prefixes and the defaults of the app's
	// auth keys. ABO sets ImportedKeyPrefixes ["abk_"], because existing abk_
	// keys survive R2's identity step and keep verifying by their SHA-256 hash
	// beside new mck_ keys (D12 (b)), DefaultDisabledAllowRemote true (SEC4-8:
	// every Docker install listens on a non-loopback address, so auth-off
	// installs would otherwise refuse to boot from R2) and OIDCCallbackBase
	// "/api/v1/auth/oauth", HEAD's callback path, which core serves from F4
	// (05-authn §4.13). The zero value is what hello and new apps pass. Not
	// read until F4-08's boot wiring.
	Auth auth.Options

	// IdentityBoot declares the identity flip (F4-08): boot builds rbac and
	// auth over core's own identity stores, serves audit, opens the events bus
	// and runs P4d steps 2-4 (the revocation re-apply, the restore hooks,
	// auth.BootWrites). It is the one signal, and nothing else stands in for
	// it: Auth's zero value is what hello and new apps pass, and ABO sets Auth
	// (and Authenticators) before the flip, so neither field says "the app
	// wants core identity". false, the default, boots exactly as before the
	// flip. Temporary like the F3 config gate it follows: B10 (the ABO switch)
	// makes identity unconditional and deletes the field.
	IdentityBoot bool

	// TasksBoot declares the F5 tasks switch (F5-18): the kernel registers
	// core's own task kinds (core.storage.*, core.tasks.prune,
	// core.log.journal.prune, one core.window.<name> per core.tasks.windows
	// entry; with IntegrationsBoot the integration kinds too), and the start rule then
	// builds and starts the executor and the scheduler over them. Requires an
	// open store (core.storage.path): with the switch on and none, boot fails
	// instead of running nothing. false, the default, registers no core kind, so
	// an app whose modules register no kind boots exactly as before the flip
	// (hello, and ABO until its switch). Temporary like IdentityBoot: the ABO
	// switch makes it unconditional and deletes the field.
	TasksBoot bool

	// IntegrationsBoot declares the F7 integrations switch (F7-09): the
	// kernel claims core's integrations, ai, notify, library, providerhttp and
	// index keyspaces, builds the integrations Registry, the ai Router, the
	// library, the download pool and notify at P5, hands them to every module
	// as module.Deps (Library, HTTP, Integrations, Downloads, AI, Notify,
	// Storage.Indexes and Storage.Derived), registers the modules' adapters
	// and AI capabilities, mounts /api/core/v1/integrations* and
	// /api/core/v1/library/browse, and registers core.integrations.health,
	// core.library.transfer-recover, core.index.rebuild and the native bodies
	// of core.integrations.release-holds and core.ai.batch-poll. Requires
	// IdentityBoot and TasksBoot. false, the default, builds none of it.
	// Temporary like BackupBoot.
	IntegrationsBoot bool

	// Adapters are the core adapters the app enables (05-metadata M1.3):
	// core.deluge, core.email, core.webhook, core.openai_compat, ... Each
	// comes from its package's Descriptor(); a module's own adapters go
	// through Registrar.Adapter instead. Read only with IntegrationsBoot.
	Adapters []integrations.Descriptor

	// OperatorInstances is the app's M1.10 table: the instances an operator
	// layer may configure by Ref, with the adapter each one runs. Read only
	// with IntegrationsBoot; nil names none.
	OperatorInstances map[integrations.Ref]integrations.AdapterID

	// LibraryExcludePaths are the app's own directories (the store's parent,
	// the state directory): one inside a library root is warned about and
	// skipped by the root walkers. Read only with IntegrationsBoot.
	LibraryExcludePaths []string

	// LibraryExclusionMarkers are file names whose presence in a directory
	// marks it excluded from the app's scans (books: ".jabexclude"). The
	// library browse route reports a listed directory that holds one as
	// excluded, so the picker can mark it and offer to include it again.
	// Each must be a single file name. Read only with IntegrationsBoot.
	LibraryExclusionMarkers []string

	// CutoverCatalogs are what the cutover's validation Registry (F7-09
	// ruling R3) is built from at P4b, before any module's Register: for each
	// module whose cutover imports integration instances, AI jobs or notify
	// rules, the adapters, AI capabilities and topics its Register will
	// declare. They must be the same values Register declares; an importer
	// judges a migrated row against them. Read only with IntegrationsBoot.
	CutoverCatalogs []CutoverCatalog

	// IntegrationLegacyRoutes names, per integration kind, the app's own route
	// that still serves a health or test probe core's integration routes do not
	// answer for that kind yet (ABO: /ai/test-connection, /deluge/status,
	// /deluge/test-connection). The 404 of such a probe and its documentation
	// point the client at it. Core names no route of any app, so the app
	// passes them. New refuses an entry with an unknown kind or a malformed
	// route. Read by no boot phase until F7-09's flip mounts the integration
	// routes.
	IntegrationLegacyRoutes IntegrationLegacyRoutes

	// DiagnosticsRoots returns the app's library roots: the diagnostics bundle
	// and the health route's component detail write a location under one as
	// "<root:NAME>" and any other as "<path>" (05-health 5H.3.5). It is called
	// once when the identity boot mounts the health routes and once when it
	// builds the exporter, so a root added later is not named until the next
	// start (it is written "<path>", which is the safe side). nil names none.
	DiagnosticsRoots func() []diagnostics.PathRoot

	// BackupBoot declares the F8 backup switch (F8-04a): the kernel builds
	// core backup, hands it to modules as module.Deps.Backup, registers the
	// core.backup.* kinds and mounts /api/core/v1/backups*. Requires
	// IdentityBoot and TasksBoot. false, the default, builds none of it.
	// Temporary like TasksBoot.
	BackupBoot bool

	// BackupBeforeStage runs, for every restore the backup service stages,
	// after the swapper's refusals and before the intent is written (ABO:
	// books marks its vector index diverged and discards the index's
	// clean-stop marker). Read only with BackupBoot; nil runs nothing.
	BackupBeforeStage backup.BeforeStageFunc

	// ResolveAtom is the app's atom table for stage 13: it resolves the
	// rbac.LegacyAtom and rbac.LegacyCheck requirements of the routes it
	// mounts through a legacy mount (ABO: books.AtomTable().Route, and its
	// .ReadSide for the read-side entries). It is kernel.Config.ResolveAtom,
	// read only by an identity boot (IdentityBoot); nil, the default, makes
	// stage 13 refuse every such requirement, so an app that mounts no legacy
	// atom route sets nothing.
	ResolveAtom httpapi.AtomResolver

	// RouteCoRequirements are requirements the router ANDs onto a core route's
	// own, for the whole route or, when an entry names a path wildcard and a
	// value of it, only for the requests that carry that value (a route that
	// serves one operation per kind: the app gates the download kind and not
	// the others). A request is admitted only when the route's own requirement
	// admits it and then every entry that applies to it does, each judged on
	// its own, so it can only narrow access, never widen or replace it. It is
	// how an app asks of a core route a scope of its own namespace, which
	// core's R6 does not let a core route name (ABO: books:integrations.manage
	// on the integrations manage routes, 05-rbac §6.1). Boot is refused, with
	// an httpapi.ErrCoRequirement* error, for an entry that names no core
	// route, is not AllOf or Need, names Public, AnyAuthenticated, core:admin
	// or a core-namespace scope, names a scope the catalog flags Sensitive or
	// Confining or the rbac catalog has not registered, has a Param that is
	// not a single-segment wildcard of the route or a bad Value, or repeats
	// another entry's (Route, Param, Value). Read by an identity boot
	// (IdentityBoot) and by Describe; nil, the default, changes nothing.
	RouteCoRequirements []httpapi.CoRequirement

	// TaskStartCoRequirements is the app's task-start co-requirement table:
	// one row per task kind, either a floor (Need, an AllOf of app scopes a
	// fresh start must hold on top of the kind's Perms.Start, judged on its own)
	// or None with a reviewed reason. It is how an app asks of a start a scope
	// of its own namespace that the kind's Start cannot name (a core kind) or
	// that its HEAD start route asked on top of the def's own permissions. The
	// floor is never part of Perms, so cancel, decide and a module system
	// actor's grants never see it. Starts whose origin the executor minted (the
	// schedule, the outbox, a system run's child, a declared service stage)
	// skip it. P7 refuses a row that names no known kind or a core.window kind,
	// repeats a kind, sets both or neither of Need and None, has a Need that is
	// not AllOf over registered, non-Sensitive, non-Confining app scopes, or
	// floors a kind with a Schedule; and refuses the boot when any registered
	// kind (other than core.window.<name>) has no row. A nil table is an empty
	// one: an app that registers task kinds must declare it (design
	// task-start-app-corequirement v1.5.1, option (c)).
	TaskStartCoRequirements []tasks.StartCoRequirement

	// ArchivePrefix is the prefix of the app's backup archive names and of the
	// revocation journal's file name and header (05-backup §5B.3.6 row "Where":
	// <backup dir>/<prefix>revocations.journal), so two apps sharing a backup
	// directory never share a journal. "" is <AppID>_. ABO sets
	// "audiobooks_pebble_", the prefix its archives have always had (B10).
	ArchivePrefix string

	// Logger overrides the default slog handler construction (tests); nil =
	// from config (05-logging §4).
	Logger *slog.Logger

	// StorageStateFiles is the state-file table (05-config §2.4): the files
	// the pre-migration checkpoint copies beside the store, each by its label
	// and resolved absolute path; one that does not exist is skipped. The app
	// resolves them at R1 (ABO: HEAD's .encryption_key and the gap-fill
	// config.yaml); from F3 core config builds the table.
	StorageStateFiles []storage.StateFile
	// FromRelease is the pre-freeze release's tag the build embeds (09 §9.2.1;
	// ABO: the one tag line of ci/prefreeze_release.txt). The pre-migration
	// checkpoint records it as from_release, because HEAD's store records no
	// app version, and `make rollback-restore` names it. "" = the build embeds
	// none (a build without cutover steps).
	FromRelease string
	// R1BeforeSwap runs in storage restore-offline (in place) and storage
	// reset after every check passed and before the first write that stages
	// or moves anything, with core.storage.path (kernel.Config.BeforeSwap).
	// ABO removes its HNSW clean-stop marker there, so the boot after the
	// swap rebuilds the vector graph rather than trust one of the replaced
	// store. An error stops the command with nothing staged or moved. nil =
	// none. Release R1 only.
	R1BeforeSwap func(dbPath string) error
	// R1ArchiveExtract extracts an archive's store into storeDir, an empty
	// directory, for storage restore-offline --archive, and returns the
	// archive's ID (ABO: HEAD's backup format). nil = core's own extractor,
	// backup.ExtractStore (mediacore-backup/1 and legacy-abo/0 archives).
	// Release R1 only: an app that stores its backups in core's format sets
	// nothing, and ABO's R2 flip deletes the field.
	R1ArchiveExtract func(ctx context.Context, archive, storeDir string) (string, error)
	// StorageFS is the filesystem core storage opens the store on; the zero
	// value is the OS's. Tests only: coretest's harness passes
	// storage.MemFS(), so a harness boot leaves no store on disk (06 §6.4.8).
	// A store on any other filesystem is not durable.
	StorageFS storage.FS
	// LogOutput is where the App's log pipeline writes its primary output;
	// nil = core.log.output's stream (stderr until config lands). With
	// R1Log's output "file" it is the stream that also receives each line
	// (R1Log.File.TeeStderr), stderr when nil. Ignored when Logger is set.
	// ABO sets it to stdout, where HEAD's lines went, and feeds its
	// Activity page from a Logging tap, not from this stream.
	LogOutput io.Writer
	// R1Log is the core.log section (05-logging §8) in release R1, when core
	// config has no layers to read it from: the level, the per-module levels
	// and the file output. nil = log.DefaultSettings(); a non-nil value is the
	// whole section, so build it from log.DefaultSettings(). With output
	// "file", File.Path is relative to the state directory (StateDir, or
	// ResolveStateDir's other rules), which New resolves and creates, and an
	// open failure fails boot. An invalid level, format or output fails boot.
	// Ignored when Logger is set. Release R1 only: F3 deletes the field.
	R1Log *log.Settings
	// ProcessDefaults says the composition root will call
	// InstallProcessDefaults for this App (05-logging §3). New then installs
	// the OTel SDK's logger and error handler, the value-dropping sink and
	// the rate-limited handler InstallProcessDefaults lists, before it builds
	// the metrics Provider: building the resource and any OTLP exporter makes
	// the SDK read OTEL_* from the environment and report bad input, raw,
	// through those two globals, and OTEL_EXPORTER_OTLP_HEADERS can carry a
	// credential. New fails with ErrProcessDefaultsTaken when another App
	// holds them and puts them back when it fails. false = the two are
	// installed by InstallProcessDefaults, after the Provider exists (tests,
	// and apps that never install the defaults). Describe ignores it.
	ProcessDefaults bool

	// R1Listen opens the listener of 06 §6.5.2 start step (7) in release R1,
	// in place of httpapi.Listen: the kernel still decides when it opens
	// (after the hooks and the workers) and drains it first in the
	// stop order, within min(core.shutdown.http_drain, remaining). ABO keeps
	// HEAD's listener stack behind it (HTTP/3, the port-80 redirect, the TLS
	// fallback, its timeouts, Alt-Svc and the peer allow-list) until core's
	// listener carries those (R1-17). nil = httpapi.Listen. Release R1 only.
	R1Listen func(httpapi.ListenOptions, http.Handler, *slog.Logger) (R1Server, error)

	// R1ExtendStart replaces the request the kernel, core's storage steps
	// and every module's Deps.ExtendStart make to the service manager
	// (EXTEND_TIMEOUT_USEC over NOTIFY_SOCKET): tests record them to prove
	// every blocking step of a boot asked for time first (05-health
	// §5H.3.4). nil = the systemd request.
	R1ExtendStart func(step string)

	// Telemetry is the part of the App's metrics.Options that the
	// core.metrics and core.tracing config sections describe (05-metrics §7):
	// the OTLP metric push, the OTLP span exporter and the resource's
	// deployment environment and instance ID. nil = the Prometheus scrape
	// only, no tracing. Core config has no such sections until F3, so the app
	// fills it (ABO from its effective config: OTEL_EXPORTER_OTLP_ENDPOINT and
	// friends, so production tracing survives the move to the App's
	// Provider); from F3 core config fills it. An OTLP push or span exporter
	// that cannot be built degrades the Provider and New goes on (05-metrics
	// §8, as ABO's InitOTEL did).
	Telemetry *Telemetry

	// UI is the app's embedded SPA (07 §7.6), from its UIBundle(): ui_embed.go
	// (embed_frontend) returns ui.MustFromFS over the built dist, ui_nonembed.go
	// the zero Bundle. A non-zero UI makes ui.Handler the "/" owner, mounted
	// by the kernel in P8; together with a ServesSPA legacy mount it is a boot
	// error (FE-1). The zero Bundle mounts nothing unless UIPlaceholder asks
	// for the placeholder page: a ServesSPA mount or nobody owns "/".
	UI ui.Bundle

	// UIOptions carries the app's own contributions into the ui.Handler the
	// kernel builds in P8 (FE3-4): page-load middleware, extra connect-src
	// hosts and extra CSP directives (ui.AppOptions, 07 §7.6.1). A
	// compile-time value built in main before New, so a func whose inputs
	// exist only after boot reads an atomic.Pointer the module fills in its
	// Start hook and is a no-op until then (FE4-5). The zero value adds
	// nothing; it is ignored with a zero UI.
	UIOptions ui.AppOptions

	// UIPlaceholder asks for ui.Handler's API-only placeholder page at "/"
	// when UI is the zero Bundle and no ServesSPA mount owns "/" (FE2-10,
	// I1): an app's build without its embedded frontend sets it, so "/" says
	// what the binary is instead of answering 404. Ignored with a non-zero UI.
	UIPlaceholder bool

	// Updater is the app's release source and binary name for core's updater
	// (05-updater §5U.3): nil = no updater, no routes and no tasks. The
	// kernel claims c/updater/ for it under the identity boot and, with the
	// tasks switch also on, registers the three core.updater.* tasks, the
	// core.updater health component and the four /api/core/v1/updater routes
	// (F8-04b); `updater fetch-release` reads it offline (F8-02). The Options' Source names the repository and its
	// AssetName the release asset, so core names no app.
	Updater *updater.Options
}

// CutoverCatalog is one module's entry of Options.CutoverCatalogs. It mirrors
// kernel.CutoverCatalog field for field.
type CutoverCatalog struct {
	Module         string                    // the module ID: the adapters' origin and the capabilities' owner
	Adapters       []integrations.Descriptor // what Register passes to Registrar.Adapter
	AICapabilities []ai.CapabilitySpec       // what Register passes to Registrar.AICapability
	Topics         []events.TopicSpec        // the notifiable topics a migrated notify rule may name
	// Repair, when set, runs at the end of P4b, after the data steps and
	// before the Registry is built: the module's idempotent fix-up of rows an
	// earlier build of its cutover wrote (kernel.CutoverCatalog.Repair). An
	// error fails the boot.
	Repair func(ctx context.Context, in CutoverRepair) error
}

// CutoverRepair is what CutoverCatalog.Repair works over. It mirrors
// kernel.CutoverRepair field for field.
type CutoverRepair struct {
	Instances integrations.InstanceStore // core's instance store over c/integrations/
	NewBatch  func() *storage.Batch      // a batch over c/integrations/, which a repaired row commits in
	Secrets   secrets.Importer           // the secrets importer the cutover steps stage with
	// SecretValue reads an integration secret (Importers.SecretValue).
	SecretValue func(ctx context.Context, n secrets.Name) (value string, found bool, err error)
	Audit       integrations.AuditRecorder // the audit store a rewritten row's record is staged with
}

// IntegrationLegacyRoutes is the value of Options.IntegrationLegacyRoutes. It
// mirrors kernel.IntegrationLegacyRoutes, so New converts one into the other.
type IntegrationLegacyRoutes map[integrations.Kind]IntegrationKindLegacy

// IntegrationKindLegacy is one kind's legacy route for each probe.
type IntegrationKindLegacy struct{ Health, Test IntegrationLegacyRoute }

// IntegrationLegacyRoute is one legacy route: Route is the method and path as
// a client writes them ("POST /api/v1/ai/test-connection"), "" for none; Until
// says what core is waiting for, "" for nothing, and needs a Route.
type IntegrationLegacyRoute struct {
	Route string
	Until string
}

// kernel is r as the kernel's type: nil for an empty map.
func (r IntegrationLegacyRoutes) kernel() kernel.IntegrationLegacyRoutes {
	if len(r) == 0 {
		return nil
	}
	out := make(kernel.IntegrationLegacyRoutes, len(r))
	for k, kl := range r {
		out[k] = kernel.IntegrationKindLegacy{
			Health: kernel.IntegrationLegacyRoute(kl.Health),
			Test:   kernel.IntegrationLegacyRoute(kl.Test),
		}
	}
	return out
}

// CoreDefaults is the value of Options.CoreDefaults. It mirrors
// kernel.CoreDefaults field for field, so New converts one into the other.
type CoreDefaults struct {
	// HTTPListen is core.http.listen's default (core: ":8484"). ABO names one
	// interface, "localhost:8484", as its --host flag always defaulted: a
	// bare install must not start listening on every interface.
	HTTPListen string
	// HTTPClientIPHeader is core.http.client_ip_header's default (core: "",
	// the peer's own address). ABO's tunnel connectors name the client in
	// "CF-Connecting-IP".
	HTTPClientIPHeader string
	// IndexMaxTermSearchers is core.index.max_term_searchers' default (core:
	// 1024), the most leaf term searchers one full-text search may create
	// before it fails as too broad.
	IndexMaxTermSearchers int
	// UpdaterChannelManifestURL is core.updater.channel_manifest_url's default
	// (core: "", which keeps Options.Updater.Source): the base URL of the app's
	// release channel manifests. When the key holds a URL the kernel's updater
	// reads <url>/<channel>.json and checks every download's SHA-256 against
	// it (05-updater 5U.13 item 8).
	UpdaterChannelManifestURL string
}

// R1Server is one listener R1Listen opens: what the supervisor drives.
// Serve blocks until the listener stops (nil after Shutdown); Shutdown
// drains within ctx and closes what is left when ctx ends.
type R1Server interface {
	Addr() net.Addr
	Serve() error
	Shutdown(ctx context.Context) error
}

// Telemetry is the value of Options.Telemetry. The propagator needs no
// field: the App's is W3C trace context plus baggage.
type Telemetry struct {
	OTLP        *metrics.OTLPMetrics // nil = no OTLP metric push
	Tracing     *metrics.OTLPTracing // nil = the no-op TracerProvider
	Environment string               // deployment.environment; "" = metrics.DefaultEnvironment
	InstanceID  string               // service.instance.id; "" = a random one per Provider
}

// CoreTaskKinds names every task kind core itself can register (kernel.CoreTaskKinds):
// an app's TaskStartCoRequirements gives each a row, as it gives its modules'
// kinds, and may name one whether or not this boot registers it.
func CoreTaskKinds() []tasks.Kind { return kernel.CoreTaskKinds() }

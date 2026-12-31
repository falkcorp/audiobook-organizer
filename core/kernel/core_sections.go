// file: core/kernel/core_sections.go
// guid: 4514c014-7c87-4abb-836c-8bd6c5fa7b0b

package kernel

import (
	"cmp"
	"encoding/json"
	"runtime"
	"time"

	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/internal/bleveindex"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/internal/logjournal"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/tasks"
)

// This file is the kernel's core-section list (05-config §1.12.1, "Every core
// section exists from F2", IMPL-1): one Go struct per core.* section, each key
// carrying its default, reload class and protection from its owner's key
// table. Nothing reads these keys before its owner adopts them, so declaring
// them changes no behaviour; F3's M2 stages every renamed key into a path that
// is registered here.
//
// Struct tags follow 05-config §1.3.1: json is the key segment, reload is
// "restart" or "boot" (absent means live), protect is "interactive", "admin",
// "owner" or "operator" (absent means none), schema carries JSON Schema
// keywords. A map-typed field is one key whose value is the whole map
// (05-config §1.3.6); a list is one key as well.
//
// Schedule keys (F2-04): every key of type tasks.ScheduleConfig that exists at
// F2 sits in its owner's section under "schedules" (R2-7,
// <owner>.<subsystem>.schedules.<name>), with the owner table's default and
// live reload ("re-read every poll"); the defaults come from scheduleEvery and
// scheduleWindow (core_schedule_defaults.go). tasks.ScheduleConfig encodes
// itself, so config treats each as one key whose value is the whole object
// (05-config §1.6). core.tasks.windows is one map key whose map keys are
// window names (data, 05-config §1.3.6).
//
// core.auth.mode and core.http.basic_gate.enabled are FailClosed (05-config
// §1.3.5): their more restrictive value wins between the operator layers and
// the stored layer, most restrictive first in each order.
//
// Defaults the owner states as a template (<AppID>_session, logs/<app-id>.log,
// the compiled state directory, the user agent) are the empty string here: the
// app supplies the value at registration, and a literal template must never
// become a cookie name or a path. Defaults that depend on the host
// (min(4, NumCPU), NumCPU) are computed when coreSections is called.

const (
	kib = 1 << 10
	mib = 1 << 20
	gib = 1 << 30
)

// dur converts a time.Duration into the declaration type.
func dur(d time.Duration) config.Duration { return config.Duration(d) }

// hashWorkersDefault is the owner tables' min(4, NumCPU).
func hashWorkersDefault() int { return min(4, runtime.NumCPU()) }

// coreSections returns every core section of this row's key tables as a
// config.Define value, in the order of the owners' specs. F2-16 hands the list
// to the config store at boot; until then nothing calls it outside tests.
func coreSections() []any { return coreSectionsWith(CoreDefaults{}) }

// CoreDefaults are the app's compiled defaults of the core keys whose default
// is the app's to name (05-http-api §10: core.http.listen is ":8484" and
// core.http.client_ip_header is "" for core, and an app that listens on one
// interface by default or sits behind a tunnel that names the client in a
// header says so here). A zero field is core's own default. Like
// app.Options.StateDir it is a default and never locks a key: an operator
// value, a flag or a stored value beats it.
type CoreDefaults struct {
	HTTPListen         string
	HTTPClientIPHeader string
	// IndexMaxTermSearchers is core.index.max_term_searchers' default (core:
	// bleveindex.DefaultMaxTermSearchers, 1024). An app whose users' wildcard
	// and prefix queries expand past core's cap names its own (05-storage
	// §5S.3.8 "Analysis, weighting and wildcards").
	IndexMaxTermSearchers int
	// UpdaterChannelManifestURL is core.updater.channel_manifest_url's default
	// (core: "", the app's own release source). An app that publishes release
	// channel manifests names their base URL here (05-updater 5U.13 item 8).
	UpdaterChannelManifestURL string
}

// coreSectionsWith is coreSections with d applied to the sections it names.
func coreSectionsWith(d CoreDefaults) []any {
	return []any{
		// 05-ai §7
		config.Define("core.ai", aiSettings{
			CooldownBase:          dur(30 * time.Second),
			CooldownMax:           dur(5 * time.Minute),
			QuotaCooldown:         dur(30 * time.Minute),
			DeadlineFailovers:     1,
			KindLimits:            aiKindLimits{},
			Structured:            aiStructured{RepairAttempts: 1},
			CapsTTL:               dur(time.Hour),
			BatchParallelism:      2,
			BatchMaxApplyAttempts: 5,
			LogNoCapableEvery:     dur(time.Minute),
			JournalRetention:      dur(30 * 24 * time.Hour),
			Schedules:             aiSchedules{BatchPoll: scheduleEvery(5 * time.Minute)},
		}),

		// 05-authn §8
		config.Define("core.auth", authSettings{
			Mode:                "required",
			DisabledAllowRemote: false,
			Session: authSession{
				TTL:              dur(24 * time.Hour),
				RememberTTL:      dur(168 * time.Hour),
				IdleTimeout:      0,
				CookieName:       "",
				CookieHostPrefix: true,
			},
			Password: authPassword{MinLength: 8},
			APIKey: authAPIKey{
				DefaultTTL: dur(720 * time.Hour),
				MaxTTL:     dur(26304 * time.Hour), // 1096 days; auth caps any value there
			},
			Bootstrap: authBootstrap{
				Enabled:  true,
				TokenTTL: dur(10 * time.Minute),
				KeyTTL:   dur(8 * time.Hour),
				ReadonlyKey: authReadonlyKey{
					Enabled: false,
					Scopes:  []string{"core:system.view"},
				},
			},
			SetupRequiresToken: true,
			ExtensionMaxAge:    dur(24 * time.Hour),
			Login: authLogin{
				MaxFailuresPerSource: 15,
				Window:               dur(15 * time.Minute),
				SoftThreshold:        5,
				SoftStep:             dur(200 * time.Millisecond),
				SoftMax:              dur(2 * time.Second),
				SaturatedRate:        2,
				SaturatedBurst:       8,
			},
			Invite:    authInvite{TTL: dur(72 * time.Hour)},
			TempLogin: authTempLogin{TTL: dur(15 * time.Minute)},
			OIDC: authOIDC{
				RedirectBaseURL: "",
				Providers:       []authOIDCProvider{},
			},
			Owner: authOwner{Required: false},
			Schedules: authSchedules{
				SessionPrune: scheduleEvery(time.Hour),
				OnetimePrune: scheduleEvery(time.Hour),
			},
		},
			config.FailClosed("core.auth.mode", json.RawMessage(`"required"`), json.RawMessage(`"disabled"`)),
		),

		// 05-backup §5B.7
		config.Define("core.backup", backupSettings{
			Enabled:            true,
			Dir:                "backups",
			Compression:        "zstd",
			CompressionLevel:   0,
			IncludeDerived:     false,
			IncludeRecreatable: false,
			VerifyAfterCreate:  true,
			VerifyKeep:         3,
			Retention: backupRetention{
				MaxCount:      10,
				MaxTotalBytes: 40 * gib,
				MaxAge:        0,
			},
			BeforeBreakingMigration: true,
			HashWorkers:             hashWorkersDefault(),
			Restore:                 backupRestore{RehashOnBoot: false},
			Schedules: backupSchedules{
				Create: scheduleEvery(24 * time.Hour),
				Verify: scheduleEvery(168 * time.Hour),
			},
		}),

		// 05-config §1.7 and §2.7
		config.Define("core.paths", pathsSettings{StateDir: ""}),
		config.Define("core.config", configSettings{File: "", SubscriberDrainTimeout: dur(5 * time.Second)}),
		config.Define("core.secrets", secretsSettings{KeyFile: "secrets.keyring", AllowKeyRegen: false}),

		// 05-download §7 (the phase 2 rows are not declared; core.library.mappings
		// is 05-library's and is declared once, below)
		config.Define("core.download", downloadSettings{CapsTTL: dur(time.Hour)}),

		// 05-events §5E.9
		config.Define("core.events", eventsSettings{QueueSize: 256, CloseDrain: dur(2 * time.Second)}),
		config.Define("core.outbox", outboxSettings{
			MaxAttempts:          20,
			BackoffMin:           dur(time.Second),
			BackoffMax:           dur(5 * time.Minute),
			RelayWorkers:         4,
			RelayRotate:          dur(time.Hour),
			RelayEnabled:         true,
			HandlerTimeout:       dur(30 * time.Second),
			IntakePoll:           dur(time.Second),
			UnorderedParallelism: 4,
			OrphanRetention:      dur(168 * time.Hour),
		}),

		// 05-health §5H.7 (core.shutdown.budget is also 06 §6.8's row: declared once)
		config.Define("core.health", healthSettings{
			CheckInterval: dur(30 * time.Second),
			CheckTimeout:  dur(5 * time.Second),
			LiveStall:     dur(60 * time.Second),
		}),
		config.Define("core.shutdown", shutdownSettings{
			Budget:    dur(25 * time.Second),
			HTTPDrain: dur(10 * time.Second),
		}),
		config.Define("core.diagnostics", diagnosticsSettings{
			Dir:          "diagnostics",
			Retention:    dur(24 * time.Hour),
			LogLines:     5000,
			TaskRuns:     200,
			MaxFileBytes: 64 * mib,
			Schedules:    diagnosticsSchedules{Prune: scheduleEvery(time.Hour)},
		}),

		// 05-http-api §10
		config.Define("core.http", httpSettings{
			Listen:         cmp.Or(d.HTTPListen, ":8484"),
			PeerAllowlist:  []string{},
			TrustedProxies: []string{},
			ClientIPHeader: d.HTTPClientIPHeader,
			TLS:            httpTLS{},
			CORS:           httpCORS{AllowedOrigins: []string{}},
			Body:           httpBody{JSONMaxBytes: 1 * mib, UploadMaxBytes: 10 * mib},
			RateLimit: httpRateLimit{
				Enabled:    true,
				PerMinute:  100,
				Burst:      20, // max(per_minute/5, 10) at the default per_minute
				MaxClients: 10000,
			},
			BasicGate:         httpBasicGate{Enabled: false, Username: ""},
			OpenAPI:           httpOpenAPI{Public: false},
			ReadHeaderTimeout: dur(15 * time.Second),
			IdleTimeout:       dur(120 * time.Second),
		},
			config.FailClosed("core.http.basic_gate.enabled", json.RawMessage("true"), json.RawMessage("false")),
		),

		// 05-library §5L.7 (also the one declaration of core.library.mappings, 05-download §7)
		config.Define("core.library", librarySettings{
			Roots:          []library.RootSpec{},
			Mappings:       []library.Mapping{},
			ProtectedPaths: []string{},
			Transfer:       libraryTransfer{Workers: 4},
			Hash: libraryHash{
				MaxBytesPerSec:   0,
				WorkersPerDevice: hashWorkersDefault(),
			},
			Watch: libraryWatch{
				Debounce:     dur(5 * time.Second),
				PollInterval: dur(15 * time.Minute),
			},
			FreeSpace:  libraryFreeSpace{WarnPercent: 10, DefaultMinBytes: 5 * gib},
			Quarantine: libraryQuarantine{Retention: 0},
			Schedules: librarySchedules{
				QuarantinePrune: scheduleEvery(24 * time.Hour),
				TransferRecover: scheduleEvery(24 * time.Hour),
			},
		}),

		// 05-logging §8: core.log is log.Settings; the journal's two sections are
		// the logjournal types (F5-15).
		config.Define("core.log", log.DefaultSettings()),
		config.Define("core.log.journal", logjournal.Settings{
			Enabled:       true,
			MinLevel:      "info",
			RetentionDays: 90,
			QueueSize:     4096,
			PruneInWindow: true,
		}),
		config.Define("core.log.schedules", logjournal.Schedules{
			JournalPrune: scheduleEveryInWindow(168*time.Hour, tasks.NightlyWindow().Name, journalPruneOrder),
		}),

		// 05-metadata M1.7 and M2.7
		config.Define("core.integrations", integrationsSettings{
			Egress:              integrationsEgress{LANAllow: []string{}},
			HealthParallelism:   4,
			ProbeTimeout:        dur(10 * time.Second),
			DrainTimeout:        dur(30 * time.Second),
			MaxInstancesPerKind: 32,
			Disabled:            false,
			Schedules:           integrationsSchedules{Health: scheduleEvery(5 * time.Minute)},
		}),
		config.Define("core.providerhttp", providerHTTPSettings{
			Fallback: providerHTTPFallback{
				RPS:        2.0,
				Burst:      2,
				MaxRetries: 3,
				Timeout:    dur(30 * time.Second),
			},
			RetryAfterMax: dur(5 * time.Minute),
			Hold:          providerHTTPHold{Max: dur(24 * time.Hour)},
			UserAgent:     "",
		}),

		// 05-metrics §10. The four OTel ecosystem names are the keys' second
		// canonical env names (05-config §1.3.6); the option only records them.
		config.Define("core.metrics", metricsSettings{
			Prometheus:       metricsPrometheus{Enabled: true},
			Path:             "/metrics",
			Listen:           "",
			ListenPublic:     false,
			OTLP:             metricsOTLP{Endpoint: "", Interval: dur(60 * time.Second), Insecure: false},
			Environment:      "prod",
			CardinalityLimit: 2000,
		},
			config.EnvBinding("core.metrics.otlp.endpoint", "OTEL_EXPORTER_OTLP_METRICS_ENDPOINT"),
			config.EnvBinding("core.metrics.otlp.interval", "OTEL_METRIC_EXPORT_INTERVAL"),
			config.EnvBinding("core.metrics.otlp.insecure", "OTEL_EXPORTER_OTLP_METRICS_INSECURE"),
		),
		config.Define("core.tracing", tracingSettings{
			OTLP:        tracingOTLP{Endpoint: "", Insecure: false},
			SampleRatio: 1.0,
		},
			config.EnvBinding("core.tracing.otlp.endpoint", "OTEL_EXPORTER_OTLP_ENDPOINT"),
		),

		// 05-notify §7
		config.Define("core.notify", notifySettings{
			SendTimeout: dur(15 * time.Second),
			MaxAttempts: 10,
			MaxAge:      dur(24 * time.Hour),
		}),

		// 05-rbac §10
		config.Define("core.rbac", rbacSettings{CacheSize: 4096}),
		config.Define("core.audit", auditSettings{
			Retention:       auditRetention{MaxAge: dur(8760 * time.Hour), MaxRecords: 1000000},
			AsyncBuffer:     4096,
			CoalesceWindow:  dur(time.Minute),
			DetailsMaxBytes: 4096,
			Schedules:       auditSchedules{Prune: scheduleEvery(24 * time.Hour)},
		}),

		// 05-realtime §8
		config.Define("core.realtime", realtimeSettings{
			RingSize:        4096,
			ClientBuffer:    128,
			MaxClients:      256,
			MaxPerBucket:    16,
			Heartbeat:       dur(15 * time.Second),
			WriteTimeout:    dur(10 * time.Second),
			RetryAfter:      dur(5 * time.Second),
			MaxCoalesceKeys: 10000,
		}),

		// 05-storage §5S.7
		config.Define("core.storage", storageSettings{
			Path:           "",
			CacheBytes:     512 * mib,
			MemtableBytes:  64 * mib,
			MaxBatchBytes:  256 * mib,
			CloseTimeout:   dur(30 * time.Second),
			SnapshotMaxAge: dur(30 * time.Second),
			Sequence:       storageSequence{Lease: 64},
			Claims:         storageClaims{Mode: "strict"},
			CheckpointDir:  "",
			Checkpoint:     storageCheckpoint{FreeSpaceMargin: 2 * gib},
			Migration:      storageMigration{MaxBatchBytes: 64 * mib, MaxBatchOps: 250000},
			DataMigration:  storageDataMigration{ChunkBytes: 4 * mib, ChunkItems: 2000},
			Swap: storageSwap{
				IntentTTL:        dur(24 * time.Hour),
				KeepPrevious:     dur(168 * time.Hour),
				ResetHookTimeout: dur(30 * time.Minute),
			},
			Schedules: storageSchedules{Compact: scheduleWindow(tasks.NightlyWindow().Name)},
		}),
		config.Define("core.index", indexSettings{
			Reconcile:        indexReconcile{Workers: runtime.NumCPU(), Interval: dur(5 * time.Second)},
			MaxTermSearchers: cmp.Or(d.IndexMaxTermSearchers, bleveindex.DefaultMaxTermSearchers),
		}),

		// 05-tasks §5T.10
		config.Define("core.tasks", tasksSettings{
			Workers:               8,
			SystemWorkers:         2,
			CPUSlots:              runtime.NumCPU(),
			Kinds:                 map[string]tasksKindDial{},
			ShutdownDrain:         dur(10 * time.Second),
			ShutdownExtendMax:     dur(60 * time.Second),
			MinCheckpointInterval: dur(30 * time.Second),
			MaxYields:             1000,
			ZombieCap:             4,
			StanddownLease:        dur(executor.DefaultStandDownLease),
			SchedulePoll:          dur(time.Minute),
			Timezone:              "",
			IdempotencyTTL:        dur(168 * time.Hour),
			HistoryRetention:      dur(2160 * time.Hour),
			Schedules:             tasksSchedules{Prune: scheduleEvery(24 * time.Hour)},
			Windows:               map[string]tasksWindow{tasks.NightlyWindow().Name: nightlyWindow()},
		}),

		// 05-updater §5U.8
		config.Define("core.updater", updaterSettings{
			Mode:               "off",
			Channel:            "stable",
			ChannelManifestURL: d.UpdaterChannelManifestURL,
			MaxDownload:        512 * mib,
			Schedules:          updaterSchedules{Check: scheduleEvery(time.Hour)},
		}),

		// 06 §6.8. core.modules.<id>.enabled: the section is the map keyed by
		// module ID (data, 05-config §1.3.6); each value holds the one boot-time
		// key. The default is each manifest's DefaultEnabled, which the kernel
		// resolves, so the declared default is the empty map.
		config.Define("core.modules", map[string]moduleSettings{}),
		config.Define("core.lifecycle", lifecycleSettings{
			StartTimeout:    dur(60 * time.Second),
			RestartExitCode: 75,
		}),

		// 07 §7.15
		config.Define("core.ui", uiSettings{
			Enabled:     true,
			CSP:         uiCSP{ConnectSrc: []string{}, ReportOnly: false},
			Diagnostics: uiDiagnostics{Accept: true},
		}),
	}
}

// ---- core.ai (05-ai §7) ----

type aiSettings struct {
	CooldownBase          config.Duration `json:"cooldown_base"`
	CooldownMax           config.Duration `json:"cooldown_max"`
	QuotaCooldown         config.Duration `json:"quota_cooldown"`
	DeadlineFailovers     int             `json:"deadline_failovers"`
	KindLimits            aiKindLimits    `json:"kind_limits"`
	Structured            aiStructured    `json:"structured"`
	CapsTTL               config.Duration `json:"caps_ttl"`
	BatchParallelism      int             `json:"batch_parallelism" schema:"minimum=1"`
	BatchMaxApplyAttempts int             `json:"batch_max_apply_attempts"`
	LogNoCapableEvery     config.Duration `json:"log_no_capable_every"`
	// JournalRetention is how long an AI result stays in the books-owned
	// result journal before the nightly prune deletes it; 0 keeps entries
	// forever. HEAD's ai_journal_retention_days (default 30, bounded to 100
	// years) as a duration (05-config §1.12.3: coined row, class k, "days ->
	// duration"; F3-07 declares it). core/ai has no journal (05-ai §4 step 5):
	// the books module reads the value through its handle on this section.
	JournalRetention config.Duration `json:"journal_retention"`
	Schedules        aiSchedules     `json:"schedules"`
}

// aiSchedules is core.ai.schedules (05-ai §7).
type aiSchedules struct {
	BatchPoll tasks.ScheduleConfig `json:"batch_poll"`
}

// aiKindLimits is per kind of call; 0 means no limit.
type aiKindLimits struct {
	Text       int `json:"text"`
	Embed      int `json:"embed"`
	Transcribe int `json:"transcribe"`
}

type aiStructured struct {
	RepairAttempts int `json:"repair_attempts"`
}

// ---- core.auth (05-authn §8) ----

type authSettings struct {
	Mode                string        `json:"mode" reload:"restart" protect:"owner" schema:"enum=required|disabled"`
	DisabledAllowRemote bool          `json:"disabled_allow_remote" reload:"restart" protect:"admin"`
	Session             authSession   `json:"session"`
	Password            authPassword  `json:"password"`
	APIKey              authAPIKey    `json:"apikey"`
	Bootstrap           authBootstrap `json:"bootstrap"`
	SetupRequiresToken  bool          `json:"setup_requires_token" protect:"admin"`
	Login               authLogin     `json:"login"`
	Invite              authInvite    `json:"invite"`
	TempLogin           authTempLogin `json:"temp_login"`
	OIDC                authOIDC      `json:"oidc"`
	Owner               authOwner     `json:"owner"`
	Schedules           authSchedules `json:"schedules"`

	// ExtensionMaxAge bounds an identity extension's principal that asserts
	// no expiry: it ends this long after its AuthTime (auth.Settings
	// .ExtensionMaxAge; auth caps it at 168h).
	ExtensionMaxAge config.Duration `json:"extension_max_age" protect:"admin"`
}

// authSchedules is core.auth.schedules (05-authn §8).
type authSchedules struct {
	SessionPrune tasks.ScheduleConfig `json:"session_prune"`
	OnetimePrune tasks.ScheduleConfig `json:"onetime_prune"`
}

type authSession struct {
	TTL              config.Duration `json:"ttl"`
	RememberTTL      config.Duration `json:"remember_ttl"`
	IdleTimeout      config.Duration `json:"idle_timeout"` // 0 = off
	CookieName       string          `json:"cookie_name" reload:"restart" protect:"admin"`
	CookieHostPrefix bool            `json:"cookie_host_prefix" reload:"restart" protect:"admin"`
}

type authPassword struct {
	MinLength int `json:"min_length" protect:"admin"`
}

type authAPIKey struct {
	DefaultTTL config.Duration `json:"default_ttl"`
	MaxTTL     config.Duration `json:"max_ttl" protect:"admin"`
	Block      authKeyBlock    `json:"block"`
}

// authKeyBlock is core.auth.apikey.block: each switch refuses every key of one
// kind (auth.KeyKind) while it is on, without changing the keys.
type authKeyBlock struct {
	Personal  bool `json:"personal" protect:"admin"`
	AI        bool `json:"ai" protect:"admin"`
	Bootstrap bool `json:"bootstrap" protect:"admin"`
	Startup   bool `json:"startup" protect:"admin"`
	Imported  bool `json:"imported" protect:"admin"`
}

type authBootstrap struct {
	Enabled     bool            `json:"enabled" reload:"restart" protect:"admin"`
	TokenTTL    config.Duration `json:"token_ttl" reload:"restart" protect:"admin"`
	KeyTTL      config.Duration `json:"key_ttl" protect:"admin"` // the owner table caps it at 24h
	ReadonlyKey authReadonlyKey `json:"readonly_key"`
}

type authReadonlyKey struct {
	Enabled bool     `json:"enabled" reload:"restart" protect:"admin"`
	Scopes  []string `json:"scopes" reload:"restart" protect:"admin"`
}

type authLogin struct {
	MaxFailuresPerSource int             `json:"max_failures_per_source" protect:"admin"`
	Window               config.Duration `json:"window" protect:"admin"`
	SoftThreshold        int             `json:"soft_threshold" protect:"admin"`
	SoftStep             config.Duration `json:"soft_step" protect:"admin"`
	SoftMax              config.Duration `json:"soft_max" protect:"admin"`
	// A value outside its range refuses boot, as HEAD refuses start.
	SaturatedRate  float64 `json:"saturated_rate" reload:"restart" protect:"admin" schema:"minimum=0.01,maximum=50"`
	SaturatedBurst int     `json:"saturated_burst" reload:"restart" protect:"admin" schema:"minimum=1,maximum=200"`
}

type authInvite struct {
	TTL config.Duration `json:"ttl"`
}

type authTempLogin struct {
	TTL config.Duration `json:"ttl" protect:"admin"`
}

type authOIDC struct {
	RedirectBaseURL string             `json:"redirect_base_url" protect:"admin" schema:"format=uri"`
	Providers       []authOIDCProvider `json:"providers" protect:"owner"`
}

// authOIDCProvider is one entry of core.auth.oidc.providers. ID is
// [a-z][a-z0-9_]{0,47} and is neither "providers" nor "redirect_base_url".
// The list is one key (05-config §1.3.1) and config protects whole keys, so
// the whole list is ProtectOwner, every entry field included (05-config
// §1.3.7's owner-trust-root row, 05-authn §8, SEC3-6): an admin who could
// repoint an entry's issuer or client_id while its allowed_emails name the
// owner could mint the owner's identity. The owner tags on AllowedEmails and
// AllowedDomains restate the key's; Register refuses an element tag stricter
// than its key.
//
// ClientSecret is not part of the list's value: it is the secret key
// core.auth.oidc.<id>.client_secret of its own, one per entry, named by the
// entry's ID (05-authn §8, 05-config §1.12.3), live and ProtectOwner by its
// own tag (05-config §1.3.7's owner trust-root row): setting or clearing it
// changes which identity provider a sign-in trusts, so it is owner-only as the
// list it belongs to is, and a secret is never weaker than its entry.
// config binds it from the ID (core/config/keys.go, "Entry secrets"); the
// list carries only its reference. Kind, Issuer and ClientID are tagged
// secret:"bind": the secret belongs to that identity provider and client, so
// an Apply that changes one deletes it as a rename does (fail closed: a list
// editor must not repoint a kept ID at their own provider and receive the
// secret at the first sign-in; seams.d/F3-03.md).
type authOIDCProvider struct {
	ID                  string      `json:"id"`
	Kind                string      `json:"kind" schema:"enum=oidc|github" secret:"bind"`
	Issuer              string      `json:"issuer" secret:"bind"`
	ClientID            string      `json:"client_id" secret:"bind"`
	Scopes              []string    `json:"scopes"`
	AllowedEmails       []string    `json:"allowed_emails" protect:"owner"`
	AllowedDomains      []string    `json:"allowed_domains" protect:"owner"`
	DefaultRole         string      `json:"default_role"`
	LinkExistingByEmail bool        `json:"link_existing_by_email"`
	ClientSecret        secrets.Ref `json:"client_secret" protect:"owner"`
}

type authOwner struct {
	// Required is derived at runtime: true iff an owner verifier is configured
	// and an owner identity is set (05-authn §4.8). The declared default is false.
	Required bool `json:"required" reload:"restart" protect:"owner"`
}

// ---- core.backup (05-backup §5B.7) ----

type backupSettings struct {
	Enabled                 bool            `json:"enabled" protect:"admin"`
	Dir                     string          `json:"dir" reload:"restart" protect:"admin" schema:"format=path"`
	Compression             string          `json:"compression" schema:"enum=zstd|gzip|none"`
	CompressionLevel        int             `json:"compression_level"` // 0 = the codec's default
	IncludeDerived          bool            `json:"include_derived" protect:"admin"`
	IncludeRecreatable      bool            `json:"include_recreatable" protect:"admin"`
	VerifyAfterCreate       bool            `json:"verify_after_create" protect:"interactive"`
	VerifyKeep              int             `json:"verify_keep"`
	Retention               backupRetention `json:"retention"`
	BeforeBreakingMigration bool            `json:"before_breaking_migration" reload:"restart" protect:"admin"`
	HashWorkers             int             `json:"hash_workers"`
	Restore                 backupRestore   `json:"restore"`
	Schedules               backupSchedules `json:"schedules"`
}

// backupSchedules is core.backup.schedules (05-backup §5B.7).
type backupSchedules struct {
	Create tasks.ScheduleConfig `json:"create"`
	Verify tasks.ScheduleConfig `json:"verify"`
}

type backupRetention struct {
	MaxCount      int             `json:"max_count" protect:"interactive" schema:"minimum=1"`
	MaxTotalBytes int64           `json:"max_total_bytes" protect:"interactive"`
	MaxAge        config.Duration `json:"max_age" protect:"interactive"`
}

type backupRestore struct {
	RehashOnBoot bool `json:"rehash_on_boot"`
}

// ---- core.paths, core.config, core.secrets (05-config §1.7, §2.7) ----

type pathsSettings struct {
	// StateDir is pre-boot: read from env and flags only, a config file that
	// sets it fails boot. The default is the app's compiled one.
	StateDir string `json:"state_dir" reload:"boot" protect:"operator" schema:"format=path"`
}

type configSettings struct {
	File                   string          `json:"file" reload:"restart" protect:"operator" schema:"format=path"`
	SubscriberDrainTimeout config.Duration `json:"subscriber_drain_timeout" reload:"restart"`
}

type secretsSettings struct {
	KeyFile       string `json:"key_file" reload:"restart" protect:"operator" schema:"format=path"` // relative to the state dir
	AllowKeyRegen bool   `json:"allow_key_regen" reload:"restart" protect:"operator"`
}

// ---- core.download (05-download §7) ----

// downloadSettings is core.download. caps_ttl is live (05-download §7):
// download.PoolOptions.CapsTTL is a reader the Pool calls at every cache
// lookup, so a reload takes effect on the next use.
type downloadSettings struct {
	CapsTTL config.Duration `json:"caps_ttl"`
}

// ---- core.events, core.outbox (05-events §5E.9) ----

type eventsSettings struct {
	QueueSize  int             `json:"queue_size" reload:"restart"`
	CloseDrain config.Duration `json:"close_drain"`
}

type outboxSettings struct {
	MaxAttempts          int             `json:"max_attempts"`
	BackoffMin           config.Duration `json:"backoff_min"`
	BackoffMax           config.Duration `json:"backoff_max"`
	RelayWorkers         int             `json:"relay_workers"`
	RelayRotate          config.Duration `json:"relay_rotate" reload:"restart"`
	RelayEnabled         bool            `json:"relay_enabled"`
	HandlerTimeout       config.Duration `json:"handler_timeout"`
	IntakePoll           config.Duration `json:"intake_poll"`
	UnorderedParallelism int             `json:"unordered_parallelism"`
	OrphanRetention      config.Duration `json:"orphan_retention"`
}

// ---- core.health, core.shutdown, core.diagnostics (05-health §5H.7, 06 §6.8) ----

type healthSettings struct {
	CheckInterval config.Duration `json:"check_interval"`
	CheckTimeout  config.Duration `json:"check_timeout"`
	LiveStall     config.Duration `json:"live_stall"`
}

type shutdownSettings struct {
	// Budget is 25s; the app sets 8s in a container when unset. It must stay
	// below the supervisor's stop timeout (05-health §5H.4).
	Budget    config.Duration `json:"budget" reload:"restart"`
	HTTPDrain config.Duration `json:"http_drain"`
}

type diagnosticsSettings struct {
	Dir          string               `json:"dir" reload:"restart" protect:"admin" schema:"format=path"` // resolves against the DB's parent
	Retention    config.Duration      `json:"retention"`
	LogLines     int                  `json:"log_lines"`
	TaskRuns     int                  `json:"task_runs"`
	MaxFileBytes int                  `json:"max_file_bytes"`
	Schedules    diagnosticsSchedules `json:"schedules"`
}

// diagnosticsSchedules is core.diagnostics.schedules (05-health §5H.7).
type diagnosticsSchedules struct {
	Prune tasks.ScheduleConfig `json:"prune"`
}

// ---- core.http (05-http-api §10) ----

type httpSettings struct {
	Listen         string   `json:"listen" reload:"restart" protect:"admin"`
	PeerAllowlist  []string `json:"peer_allowlist" protect:"admin"`  // CIDRs
	TrustedProxies []string `json:"trusted_proxies" protect:"admin"` // CIDRs or addresses with an optional IPv6 zone
	ClientIPHeader string   `json:"client_ip_header" protect:"admin"`
	// TLS names the certificate and key the listener serves HTTPS with: both
	// or neither (httpapi.ListenOptions). They are file names, not secrets;
	// the files' contents are never read into config. Empty = plain HTTP.
	TLS httpTLS `json:"tls"`
	// PublicBaseURL is the origin invitation links point at; empty falls back
	// to core.auth.oidc.redirect_base_url, then the request's own origin.
	// HEAD's public_base_url (05-config §1.12.3: coined row, class o). The
	// tables give it no class; ProtectAdmin follows its sibling
	// core.auth.oidc.redirect_base_url, because the value decides where a
	// link that signs someone in lands (F3-07 reading, seams.d/F3-07.md).
	PublicBaseURL     string          `json:"public_base_url" protect:"admin" schema:"format=uri"`
	CORS              httpCORS        `json:"cors"`
	Body              httpBody        `json:"body"`
	RateLimit         httpRateLimit   `json:"rate_limit"`
	BasicGate         httpBasicGate   `json:"basic_gate"`
	OpenAPI           httpOpenAPI     `json:"openapi"`
	ReadHeaderTimeout config.Duration `json:"read_header_timeout" reload:"restart"`
	IdleTimeout       config.Duration `json:"idle_timeout" reload:"restart"`
}

// httpTLS is core.http.tls: the listener's certificate and key files. A
// change takes effect at the next start: the listener loads the pair once.
type httpTLS struct {
	CertFile string `json:"cert_file" reload:"restart" protect:"admin" schema:"format=path"`
	KeyFile  string `json:"key_file" reload:"restart" protect:"admin" schema:"format=path"`
}

type httpCORS struct {
	AllowedOrigins []string `json:"allowed_origins" protect:"admin"`
}

type httpBody struct {
	JSONMaxBytes   int `json:"json_max_bytes"`
	UploadMaxBytes int `json:"upload_max_bytes"`
}

type httpRateLimit struct {
	Enabled    bool `json:"enabled" protect:"admin"`
	PerMinute  int  `json:"per_minute"`
	Burst      int  `json:"burst"`
	MaxClients int  `json:"max_clients" reload:"restart"`
}

// httpBasicGate holds the gate's switch, username and password. The enabled
// switch is fail-closed from F3-02; the username and password are not. The
// password is a secret (05-config §2.2, §1.12.3 row basic_auth_password;
// 05-http-api §10): config stores it in the secret store under its path and
// never returns its value; an operator value locks it like any key. It is a
// sign-in field, so ProtectAdmin (05-config §1.3.7 FieldSignIn), and it has
// no reload tag (Register refuses reload:"boot" on a secret).
type httpBasicGate struct {
	Enabled  bool        `json:"enabled" protect:"admin"`
	Username string      `json:"username" protect:"admin"`
	Password secrets.Ref `json:"password" protect:"admin"`
}

type httpOpenAPI struct {
	Public bool `json:"public" protect:"admin"`
}

// ---- core.library (05-library §5L.7) ----

// librarySettings is core.library. Roots and Mappings are the DB-backed lists
// of library's own element types (05-library §5L.3.1, §5L.7): their JSON form
// is the stored one, and library's Reload reads them back through
// librarySource. Validate refuses an entry library could never register before
// it is saved.
type librarySettings struct {
	Roots          []library.RootSpec `json:"roots" protect:"admin"`
	Mappings       []library.Mapping  `json:"mappings" protect:"interactive"`
	ProtectedPaths []string           `json:"protected_paths" protect:"admin"` // absolute paths
	Transfer       libraryTransfer    `json:"transfer"`
	Hash           libraryHash        `json:"hash"`
	Watch          libraryWatch       `json:"watch"`
	FreeSpace      libraryFreeSpace   `json:"free_space"`
	Quarantine     libraryQuarantine  `json:"quarantine"`
	Schedules      librarySchedules   `json:"schedules"`
}

// librarySchedules is core.library.schedules (05-library §5L.7).
// transfer_recover also runs once at start: its kind registers with
// ScheduleFromConfig(...).OnStart() (F7-06, 05-library §5L.3.3).
type librarySchedules struct {
	QuarantinePrune tasks.ScheduleConfig `json:"quarantine_prune"`
	TransferRecover tasks.ScheduleConfig `json:"transfer_recover"`
}

type libraryTransfer struct {
	Workers int `json:"workers"`
}

type libraryHash struct {
	MaxBytesPerSec   int64 `json:"max_bytes_per_sec"` // 0 = unlimited
	WorkersPerDevice int   `json:"workers_per_device"`
}

type libraryWatch struct {
	Debounce     config.Duration `json:"debounce"`
	PollInterval config.Duration `json:"poll_interval"`
}

type libraryFreeSpace struct {
	WarnPercent     int   `json:"warn_percent"`
	DefaultMinBytes int64 `json:"default_min_bytes" protect:"interactive"`
}

type libraryQuarantine struct {
	Retention config.Duration `json:"retention" protect:"interactive"` // 0 = keep until purged
}

// ---- core.integrations, core.providerhttp (05-metadata M1.7, M2.7) ----

type integrationsSettings struct {
	Egress              integrationsEgress    `json:"egress"`
	HealthParallelism   int                   `json:"health_parallelism" schema:"minimum=1"`
	ProbeTimeout        config.Duration       `json:"probe_timeout"`
	DrainTimeout        config.Duration       `json:"drain_timeout"`
	MaxInstancesPerKind int                   `json:"max_instances_per_kind"`
	Disabled            bool                  `json:"disabled" protect:"admin"`
	Schedules           integrationsSchedules `json:"schedules"`
}

// integrationsSchedules is core.integrations.schedules (05-metadata M1.7).
type integrationsSchedules struct {
	Health tasks.ScheduleConfig `json:"health"`
}

type integrationsEgress struct {
	// LANAllow lists hosts, host:port or CIDRs that every instance without
	// Local may reach (SEC-15).
	LANAllow []string `json:"lan_allow" protect:"admin"`
}

type providerHTTPSettings struct {
	Fallback      providerHTTPFallback `json:"fallback"`
	RetryAfterMax config.Duration      `json:"retry_after_max"`
	Hold          providerHTTPHold     `json:"hold"`
	UserAgent     string               `json:"user_agent" reload:"restart"` // the app supplies <app>/<version>
}

type providerHTTPFallback struct {
	RPS        float64         `json:"rps"`
	Burst      int             `json:"burst"`
	MaxRetries int             `json:"max_retries"`
	Timeout    config.Duration `json:"timeout"`
}

type providerHTTPHold struct {
	Max config.Duration `json:"max"`
}

// ---- core.metrics, core.tracing (05-metrics §10) ----

type metricsSettings struct {
	Prometheus       metricsPrometheus `json:"prometheus"`
	Path             string            `json:"path" reload:"restart" protect:"admin"`
	Listen           string            `json:"listen" reload:"restart" protect:"admin"` // host:port; empty is the main listener
	ListenPublic     bool              `json:"listen_public" reload:"restart" protect:"operator"`
	OTLP             metricsOTLP       `json:"otlp"`
	Environment      string            `json:"environment" reload:"restart"`
	CardinalityLimit int               `json:"cardinality_limit" reload:"restart"`
}

type metricsPrometheus struct {
	Enabled bool `json:"enabled" reload:"restart"`
}

type metricsOTLP struct {
	Endpoint string          `json:"endpoint" reload:"restart" protect:"admin"`
	Interval config.Duration `json:"interval" reload:"restart"`
	Insecure bool            `json:"insecure" reload:"restart" protect:"admin"`
}

type tracingSettings struct {
	OTLP        tracingOTLP `json:"otlp"`
	SampleRatio float64     `json:"sample_ratio" reload:"restart" schema:"minimum=0,maximum=1"`
}

type tracingOTLP struct {
	Endpoint string `json:"endpoint" reload:"restart" protect:"admin"`
	Insecure bool   `json:"insecure" reload:"restart" protect:"admin"`
}

// ---- core.notify (05-notify §7) ----

type notifySettings struct {
	SendTimeout config.Duration `json:"send_timeout"`
	MaxAttempts int             `json:"max_attempts"`
	MaxAge      config.Duration `json:"max_age"`
}

// ---- core.rbac, core.audit (05-rbac §10) ----

type rbacSettings struct {
	CacheSize int `json:"cache_size" reload:"restart"`
}

type auditSettings struct {
	Retention       auditRetention  `json:"retention"`
	AsyncBuffer     int             `json:"async_buffer" reload:"restart"`
	CoalesceWindow  config.Duration `json:"coalesce_window"`
	DetailsMaxBytes int             `json:"details_max_bytes"`
	Schedules       auditSchedules  `json:"schedules"`
}

// auditSchedules is core.audit.schedules (05-rbac §10).
type auditSchedules struct {
	Prune tasks.ScheduleConfig `json:"prune"`
}

type auditRetention struct {
	MaxAge     config.Duration `json:"max_age" protect:"admin"`
	MaxRecords int             `json:"max_records" protect:"admin"`
}

// ---- core.realtime (05-realtime §8) ----

type realtimeSettings struct {
	RingSize        int             `json:"ring_size" reload:"restart"`
	ClientBuffer    int             `json:"client_buffer" reload:"restart"`
	MaxClients      int             `json:"max_clients"`
	MaxPerBucket    int             `json:"max_per_bucket"`
	Heartbeat       config.Duration `json:"heartbeat" reload:"restart"`
	WriteTimeout    config.Duration `json:"write_timeout"`
	RetryAfter      config.Duration `json:"retry_after"`
	MaxCoalesceKeys int             `json:"max_coalesce_keys" reload:"restart"`
}

// ---- core.storage, core.index (05-storage §5S.7) ----
//
// None of these keys is DB-persisted (they are read before the DB opens), so
// every one is ProtectOperator: file, env or flag only.

type storageSettings struct {
	Path           string               `json:"path" reload:"restart" protect:"operator" schema:"format=path"` // empty: <state_dir>/storage/main.pebble
	CacheBytes     int64                `json:"cache_bytes" reload:"restart" protect:"operator"`
	MemtableBytes  int64                `json:"memtable_bytes" reload:"restart" protect:"operator"`
	MaxBatchBytes  int64                `json:"max_batch_bytes" reload:"restart" protect:"operator"` // 64 MiB to 2 GiB, clamped with a warning (maxBatchBytes); read once at open, a restart applies it
	CloseTimeout   config.Duration      `json:"close_timeout" protect:"operator"`
	SnapshotMaxAge config.Duration      `json:"snapshot_max_age" protect:"operator"`
	Sequence       storageSequence      `json:"sequence"`
	Claims         storageClaims        `json:"claims"`
	CheckpointDir  string               `json:"checkpoint_dir" reload:"restart" protect:"operator" schema:"format=path"` // empty: the DB's parent
	Checkpoint     storageCheckpoint    `json:"checkpoint"`
	Migration      storageMigration     `json:"migration"`
	DataMigration  storageDataMigration `json:"data_migration"`
	Swap           storageSwap          `json:"swap"`
	Schedules      storageSchedules     `json:"schedules"`
}

// storageSchedules is core.storage.schedules (05-storage §5S.4 "Task kinds").
// Unlike the section's other keys it is DB-persisted, as every schedule key
// is, so it carries no operator protection. 05-storage states no default;
// F2-04 declares {enabled: true, window: "nightly"}, a window member as §5S.4
// says.
type storageSchedules struct {
	Compact tasks.ScheduleConfig `json:"compact"`
}

type storageSequence struct {
	Lease int `json:"lease" reload:"restart" protect:"operator"`
}

type storageClaims struct {
	// Mode is strict from R1; shadow is an emergency dial that logs and counts
	// a violation and allows it, persisting nothing.
	Mode string `json:"mode" reload:"restart" protect:"operator" schema:"enum=strict|shadow"`
}

type storageCheckpoint struct {
	FreeSpaceMargin int64 `json:"free_space_margin" reload:"restart" protect:"operator"`
}

type storageMigration struct {
	MaxBatchBytes int64 `json:"max_batch_bytes" reload:"restart" protect:"operator"`
	MaxBatchOps   int   `json:"max_batch_ops" reload:"restart" protect:"operator"`
}

type storageDataMigration struct {
	ChunkBytes int64 `json:"chunk_bytes" protect:"operator"`
	ChunkItems int   `json:"chunk_items" protect:"operator"`
}

type storageSwap struct {
	IntentTTL        config.Duration `json:"intent_ttl" protect:"operator"`
	KeepPrevious     config.Duration `json:"keep_previous" protect:"operator"`
	ResetHookTimeout config.Duration `json:"reset_hook_timeout" reload:"restart" protect:"operator"`
}

type indexSettings struct {
	Reconcile indexReconcile `json:"reconcile"`
	// MaxTermSearchers is the most leaf term searchers one search, count or
	// facet call may create (bleve's cap, bleveindex.Options.MaxTermSearchers):
	// past it the call fails with index.ErrTooBroad instead of running. A
	// wildcard or prefix that matches N distinct terms creates N. The engine
	// reads it when it is built, so a change applies at the next start.
	MaxTermSearchers int `json:"max_term_searchers" reload:"restart" protect:"operator"`
}

type indexReconcile struct {
	Workers  int             `json:"workers" protect:"operator"`
	Interval config.Duration `json:"interval" protect:"operator"`
}

// ---- core.tasks (05-tasks §5T.10) ----

// tasksSettings is the core.tasks section: every key of the owner's table.
type tasksSettings struct {
	Workers               int                      `json:"workers" reload:"restart"`
	SystemWorkers         int                      `json:"system_workers" reload:"restart"` // reserved for PrioritySystem
	CPUSlots              int                      `json:"cpu_slots"`
	Kinds                 map[string]tasksKindDial `json:"kinds"` // one JSON value; empty means no caps
	ShutdownDrain         config.Duration          `json:"shutdown_drain"`
	ShutdownExtendMax     config.Duration          `json:"shutdown_extend_max"` // systemd only
	MinCheckpointInterval config.Duration          `json:"min_checkpoint_interval"`
	MaxYields             int                      `json:"max_yields"`
	ZombieCap             int                      `json:"zombie_cap"` // per module
	StanddownLease        config.Duration          `json:"standdown_lease"`
	SchedulePoll          config.Duration          `json:"schedule_poll" reload:"restart"`
	Timezone              string                   `json:"timezone" reload:"restart"` // an IANA zone; empty is the server's local zone
	IdempotencyTTL        config.Duration          `json:"idempotency_ttl"`           // the HTTP start route only
	HistoryRetention      config.Duration          `json:"history_retention"`
	Schedules             tasksSchedules           `json:"schedules"`
	Windows               map[string]tasksWindow   `json:"windows"` // one key; map keys are window names
}

// tasksSchedules is core.tasks.schedules (05-tasks §5T.10).
type tasksSchedules struct {
	Prune tasks.ScheduleConfig `json:"prune"`
}

// tasksWindow is one core.tasks.windows.<name> entry (05-tasks §5T.10): hours
// in core.tasks.timezone, wrapping midnight when end <= start, and the enable
// flag.
type tasksWindow struct {
	Start   int  `json:"start" schema:"minimum=0,maximum=23"`
	End     int  `json:"end" schema:"minimum=0,maximum=23"`
	Enabled bool `json:"enabled"`
	// Parallel is how many of the window's jobs run at once.
	Parallel int `json:"parallel,omitempty" schema:"minimum=0,maximum=8"`
}

// tasksKindDial is the per-kind dial of core.tasks.kinds.
type tasksKindDial struct {
	ParallelismCap int `json:"parallelism_cap"`
}

// ---- core.updater (05-updater §5U.8) ----

type updaterSettings struct {
	Mode string `json:"mode" protect:"admin" schema:"enum=off|check"`
	// Channel is the release track: bleeding-edge, nightly or stable.
	// prerelease (core's name before the tracks) and develop (HEAD's) still
	// load, and the updater reads them as bleeding-edge (updater.ParseChannel).
	Channel string `json:"channel" protect:"admin" schema:"enum=bleeding-edge|nightly|stable|prerelease|develop"`
	// ChannelManifestURL is the base URL of the release channel manifests
	// (<url>/<channel>.json): an absolute https URL, or empty for the app's
	// own release source. It names where the binary an apply installs, and the
	// digest it is checked against, come from, so it is operator-only (config
	// file, env or flag): a Settings write, even an admin's, must not be able
	// to point the updater at another feed, and no stored value is read for
	// it. The source is built at boot.
	ChannelManifestURL string           `json:"channel_manifest_url" protect:"operator" reload:"restart"`
	MaxDownload        int64            `json:"max_download"`
	Schedules          updaterSchedules `json:"schedules"`
}

// updaterSchedules is core.updater.schedules (05-updater §5U.8).
// core.updater.schedules.apply is registered by the release that builds it.
type updaterSchedules struct {
	Check tasks.ScheduleConfig `json:"check"`
}

// ---- core.modules, core.lifecycle (06 §6.8) ----

// moduleSettings is the value of one entry of core.modules, keyed by module ID.
type moduleSettings struct {
	Enabled bool `json:"enabled" reload:"boot"`
}

type lifecycleSettings struct {
	StartTimeout    config.Duration `json:"start_timeout" reload:"restart"`
	RestartExitCode int             `json:"restart_exit_code" protect:"admin"`
}

// ---- core.ui (07 §7.15) ----

type uiSettings struct {
	Enabled     bool          `json:"enabled" reload:"restart"`
	CSP         uiCSP         `json:"csp"`
	Diagnostics uiDiagnostics `json:"diagnostics"`
}

type uiCSP struct {
	ConnectSrc []string `json:"connect_src"` // bare DNS names
	ReportOnly bool     `json:"report_only"`
}

type uiDiagnostics struct {
	Accept bool `json:"accept"`
}

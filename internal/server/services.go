// file: internal/server/services.go
// guid: e2c1977d-0023-498f-81bd-76e9912eec89

package server

import (
	"context"
	"fmt"
	"path/filepath"
	"slices"
	"time"

	"github.com/falkcorp/audiobook-organizer/internal/activity"
	"github.com/falkcorp/audiobook-organizer/internal/aiscan"
	audiobookspkg "github.com/falkcorp/audiobook-organizer/internal/audiobooks"
	"github.com/falkcorp/audiobook-organizer/internal/batch"
	"github.com/falkcorp/audiobook-organizer/internal/books/aicall"
	database "github.com/falkcorp/audiobook-organizer/internal/books/store"
	"github.com/falkcorp/audiobook-organizer/internal/books/topics"
	"github.com/falkcorp/audiobook-organizer/internal/config"
	"github.com/falkcorp/audiobook-organizer/internal/dedup"
	itunesservice "github.com/falkcorp/audiobook-organizer/internal/itunes/service"
	"github.com/falkcorp/audiobook-organizer/internal/logger"
	"github.com/falkcorp/audiobook-organizer/internal/merge"
	"github.com/falkcorp/audiobook-organizer/internal/metafetch"
	opsregistry "github.com/falkcorp/audiobook-organizer/internal/operations/registry"
	"github.com/falkcorp/audiobook-organizer/internal/organizer"
	acoustidplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/acoustid"
	dedupplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/dedup"
	metafetchplugin "github.com/falkcorp/audiobook-organizer/internal/plugins/metafetch"
	"github.com/falkcorp/audiobook-organizer/internal/quarantine"
	"github.com/falkcorp/audiobook-organizer/internal/scanner"
	"github.com/falkcorp/audiobook-organizer/internal/server/handlers/opaccess"
	"github.com/falkcorp/audiobook-organizer/internal/sysinfo"
	"github.com/falkcorp/audiobook-organizer/internal/work"
)

// resolveVectorBackend maps a configured embedding.vector_backend value onto
// the backend that will actually be built, and makes the slow choice audible.
//
// WHY this exists rather than a bare `== "hnsw"` comparison: chromem is a
// brute-force O(n·d) cosine scan, not an approximate index, so its per-query
// cost grows linearly with the corpus. Measured on this repo at 1024 dims with
// the is_primary_version filter: 10K vectors 9.18ms/op vs HNSW 0.51ms/op
// (18x); 50K vectors 111.9ms/op vs 0.53ms/op (210x). dedup.full-scan issues
// roughly one query per book, so across a ~61K-book library that is ~32
// seconds on HNSW against ~1.9 CPU-hours on chromem. It never errors and it
// never logged anything unusual — the whole cost was silent.
//
// chromem remains a deliberately selectable fallback (coder/hnsw had a SIGSEGV
// crash loop in June 2026 and chromem is the simple escape hatch), but a
// fallback nobody can tell they are running is a trap rather than a fallback,
// so selecting it now emits a WARN naming the backend and its scaling.
//
// The vector count is deliberately NOT included: the store is constructed
// empty here and hydrated later (server.go / server_lifecycle.go), so there is
// no count to read at this point that would not require doing real work.
//
// An empty value resolves to the default rather than falling through to
// chromem: an upgraded install whose stored config_blob predates the field
// carries "" forward out of migrateEmbeddingBlob, and viper.SetDefault never
// runs on that path. Config.Validate() normalizes the same case; this is the
// belt-and-braces at the one site that actually picks an implementation.
func resolveVectorBackend(backend string) string {
	switch backend {
	case "hnsw":
		return "hnsw"
	case "":
		return "hnsw"
	case "chromem":
		servicesLog.Warn("dedup vector index: using the chromem backend, which is a BRUTE-FORCE cosine scan, not an approximate index: " +
			"query cost grows linearly with the number of indexed vectors; " +
			"set embedding.vector_backend=hnsw (or VECTOR_INDEX_BACKEND=hnsw) for sub-linear search")
		return "chromem"
	default:
		servicesLog.Warn("dedup vector index: unknown embedding.vector_backend %q, falling back to the default hnsw (valid: hnsw, chromem)",
			logger.SanitizeLogValue(backend))
		return "hnsw"
	}
}

// servicesLog is the service construction's log (internal/logger).
var servicesLog = logger.New("server.services")

// services are the long-lived services NewServer builds over the store, the
// config, books' AI layer and books' publisher. buildServices constructs them
// in one explicit sequence, each from the ones before it; there is no
// container and no lookup by name (R3-05).
//
// A field is nil when its service is off: the AI cluster without an AI layer
// or an embedding store, the activity group without a database path, the
// vector ANN store when disabled.
type services struct {
	// vectorANN is the in-memory ANN vector store for dedup Layer 2, an
	// untyped nil when disabled (see buildVectorANN).
	vectorANN         database.VectorANNStore
	aiParser          *aicall.Layer
	metadataLLMScorer *aicall.LLMScorer
	ol                *metafetch.OpenLibraryService
	aiScanStore       *database.AIScanStore
	audiobook         *audiobookspkg.AudiobookService
	batch             *batch.BatchService
	dashboard         *sysinfo.DashboardService
	embeddingStore    *database.EmbeddingStore
	embedClient       *aicall.Embedder
	merge             *merge.Service
	dedup             *dedup.Engine
	acoustidPlugin    *acoustidplugin.Plugin
	dedupPlugin       *dedupplugin.Plugin
	metadataScorer    *aicall.EmbeddingScorer
	metadataState     *metafetch.MetadataStateService
	metaFetch         *metafetch.Service
	itunes            *itunesservice.Service
	metafetchPlugin   *metafetchplugin.Plugin
	metricsStore      *database.PebbleMetricsStore
	organize          *OrganizeService
	activityStore     database.ActivityStorer
	activity          *activity.Service
	activityWriter    *activity.Writer
	pipeline          *aiscan.PipelineManager
	quarantine        *quarantine.QuarantineService
	scan              *scanner.ScanService
	system            *sysinfo.SystemService
	work              *work.WorkService

	// lifecycle starts and stops the services that run: the ops registry, the
	// iTunes service, the activity writer, and the dedup engine and the
	// metafetch plugin, which only stop.
	lifecycle *serviceLifecycle
}

// serviceInputs are what NewServer builds its services from.
type serviceInputs struct {
	store  database.Store
	cfg    *config.Config
	layer  *aicall.Layer    // books' AI layer (WithAI), nil without AI
	events topics.Publisher // books' publisher (WithBookEvents)
	ops    *opsregistry.Registry
	// activityStore, when non-nil, is the activity log's store; otherwise it
	// is opened over the main store when cfg.DatabasePath is set
	// (activityStoreOverrideForTest).
	activityStore database.ActivityStorer
	// extend asks the start supervisor for time before each step
	// (WithStepExtender); nil asks for none.
	extend func(step string)
}

// buildServices constructs NewServer's services. The order is the one the
// service container resolved them in before R3-05 (a topological sort with a
// lexically sorted ready queue), kept so that the build, PostInit, start and
// stop order did not change with the container's removal; each service is
// built after everything it uses. TestServices_LifecycleOrder pins it.
//
// The activity group (its store, service and writer) is built only when
// cfg.DatabasePath is set: its store needs the main store's PebbleDB.
func buildServices(in serviceInputs) (*services, error) {
	store, cfg := in.store, in.cfg
	step := func(name string) {
		if in.extend != nil {
			in.extend("service build " + name)
		}
	}
	sv := &services{}

	step("chromemstore")
	sv.vectorANN = buildVectorANN(cfg)

	step("llmparser")
	// The parser the dedup review and the AI scan submit through is books' AI
	// layer itself.
	sv.aiParser = in.layer

	step("metadatallmscorer")
	if sv.aiParser != nil {
		sv.metadataLLMScorer = aicall.NewLLMScorer(sv.aiParser)
	}

	step("olservice")
	sv.ol = metafetch.NewOpenLibraryService()

	step("aiscanstore")
	// AI scan history/phases/results, sharing the main PebbleDB under the
	// "aiscan:" key prefix. Nil when the store isn't Pebble-backed (tests).
	if s, err := database.NewAIScanStoreFromStore(store); err != nil {
		servicesLog.Warn("failed to init AI scan store: %v", err)
	} else {
		sv.aiScanStore = s
	}

	step("audiobook")
	sv.audiobook = audiobookspkg.NewAudiobookService(store)

	step("batch")
	// A hard delete of a trashed book goes through the audiobook service's
	// purge path.
	sv.batch = batch.NewBatchService(store, batch.WithTrashPurger(sv.audiobook))

	step("dashboard")
	sv.dashboard = sysinfo.NewDashboardService(store)

	step("embeddingstore")
	// Pebble-backed key namespace for dedup embeddings. Nil when the store
	// isn't Pebble-backed (tests). FromStore, not AsPebbleStore + DB(): the
	// unwrap lives in internal/books/store so this package does not name
	// *PebbleStore.
	sv.embeddingStore = database.NewEmbeddingStoreFromStore(store)

	step("embedclient")
	// The cache is the embedding store's text-hash cache, as HEAD's client
	// used. The model is resolved per call from the first books.embed_text
	// candidate (aicall.Layer.EmbedModel). HEAD's ai_backend.* modes chose a
	// client here; since the flip the endpoint choice is the router's
	// (ai_endpoints, migrated by M6), so no mode is read.
	if in.layer != nil {
		if sv.embeddingStore != nil {
			sv.embedClient = in.layer.Embedder("", sv.embeddingStore)
		} else {
			sv.embedClient = in.layer.Embedder("", nil)
		}
	}

	step("merge")
	sv.merge = merge.NewService(store)

	step("dedup")
	engine, err := buildDedupEngine(store, cfg, sv)
	if err != nil {
		return nil, fmt.Errorf("dedup: %w", err)
	}
	sv.dedup = engine

	step("acoustidplugin")
	if sv.dedup != nil && sv.embeddingStore != nil {
		sv.acoustidPlugin = acoustidplugin.New()
	}

	step("dedupplugin")
	sv.dedupPlugin = dedupplugin.NewForServer(sv.dedup, store, sv.embeddingStore)

	step("metadatascorer")
	if cfg.MetadataScoring.EmbeddingEnabled && sv.embedClient != nil && sv.embeddingStore != nil {
		sv.metadataScorer = aicall.NewEmbeddingScorer(sv.embedClient, sv.embeddingStore)
	}

	step("metadatastate")
	sv.metadataState = metafetch.NewMetadataStateService(store)

	step("metafetch")
	sv.metaFetch = metafetch.NewService(store)

	step("itunes")
	sv.itunes = buildITunesService(store, cfg, in.events, sv.metaFetch)

	step("metafetchplugin")
	sv.metafetchPlugin = metafetchplugin.New(store, sv.metaFetch)

	step("metricsstore")
	// Pebble-backed cache-stats snapshot store, sharing the main PebbleDB under
	// the "met:" key prefix; TTL is emulated by the sweep-pebble-metrics-ttl
	// maintenance job. Nil without a database path or a Pebble-backed store.
	if cfg.DatabasePath != "" {
		if sv.metricsStore = database.NewPebbleMetricsStoreFromStore(store); sv.metricsStore == nil {
			servicesLog.Warn("metricsstore: backend is not PebbleStore, metrics disabled")
		}
	}

	step("organize")
	sv.organize = audiobookspkg.NewOrganizeService(store)

	if cfg.DatabasePath != "" {
		step("activitystore")
		sv.activityStore = in.activityStore
		if sv.activityStore == nil {
			as, err := activity.OpenStore(cfg, store)
			if err != nil {
				return nil, err
			}
			sv.activityStore = as
		}

		step("activity")
		sv.activity = activity.NewService(sv.activityStore)

		step("activitywriter")
		// Tees log output to stdout and captures parsed entries into the
		// activity store.
		sv.activityWriter = activity.NewWriter(sv.activity.Store(), 10000)
	}

	step("pipelinemanager")
	// The AI scan pipeline coordinator, over books' AI layer.
	if sv.aiScanStore != nil && sv.aiParser != nil {
		sv.pipeline = aiscan.NewPipelineManager(sv.aiScanStore, store, sv.aiParser)
	}

	step("quarantine")
	sv.quarantine = quarantine.NewQuarantineService(store, cfg, in.events)

	step("scan")
	sv.scan = scanner.NewScanService(store)
	if sv.embeddingStore != nil {
		sv.scan.SetEmbeddingStore(sv.embeddingStore)
	}

	step("system")
	sv.system = sysinfo.NewSystemService(store, appVersion, calculateLibrarySizes)

	step("work")
	sv.work = work.NewWorkService(store)

	sv.lifecycle = sv.newLifecycle(in.ops, in.extend)
	return sv, nil
}

// postInit wires the services to each other once all are built, in build
// order. NewServer imports the HNSW snapshot before it, so the dedup engine's
// PostInit sees the populated store and skips HydrateChromem.
func (sv *services) postInit(ctx context.Context, extend func(string)) error {
	step := func(name string) {
		if extend != nil {
			extend("service postinit " + name)
		}
	}
	step("audiobook")
	// The activity service backs the snapshot fallback in GetAudiobookTags;
	// without one the legacy non-snapshot path runs.
	if sv.activity != nil {
		sv.audiobook.SetActivityService(sv.activity)
	}

	step("dedup")
	if err := sv.dedup.PostInit(ctx, sv.vectorANN); err != nil {
		return fmt.Errorf("dedup: %w", err)
	}

	step("dedupplugin")
	if err := sv.dedupPlugin.RegisterScoreHook(); err != nil {
		return fmt.Errorf("dedupplugin: %w", err)
	}

	step("metafetch")
	sv.metaFetch.Wire(metafetch.Deps{
		DedupEngine: sv.dedup,
		Scorer:      sv.metadataScorer,
		LLMScorer:   sv.metadataLLMScorer,
		Activity:    sv.activity,
		OpenLibrary: sv.ol,
	})

	step("scan")
	// The activity writer batches per-book scan events; without one they are
	// dropped.
	if sv.activityWriter != nil {
		sv.scan.SetActivityWriter(sv.activityWriter)
	}
	return nil
}

// newLifecycle lists the services that start or stop, in build order: Start
// runs it forward, Stop in reverse.
func (sv *services) newLifecycle(ops *opsregistry.Registry, extend func(string)) *serviceLifecycle {
	l := &serviceLifecycle{extend: extend}
	if ops != nil {
		l.steps = append(l.steps, serviceStep{
			name:  "opregistry",
			start: func(ctx context.Context) error { ops.Start(ctx); return nil },
			stop:  ops.Shutdown,
		})
	}
	if sv.dedup != nil {
		l.steps = append(l.steps, serviceStep{name: "dedup", stop: sv.dedup.Stop})
	}
	l.steps = append(l.steps, serviceStep{name: "itunes", start: sv.itunes.Start})
	if sv.metafetchPlugin != nil {
		l.steps = append(l.steps, serviceStep{name: "metafetchplugin", stop: sv.metafetchPlugin.Stop})
	}
	if sv.activityWriter != nil {
		l.steps = append(l.steps, serviceStep{name: "activitywriter", start: sv.activityWriter.Start, stop: sv.activityWriter.Stop})
	}
	return l
}

// serviceStep is one service that starts, stops, or both.
type serviceStep struct {
	name  string
	start func(context.Context) error // nil: nothing to start
	stop  func(context.Context) error // nil: nothing to stop
}

// serviceLifecycle starts and stops NewServer's services: Start in order,
// Stop in reverse. Each runs once.
type serviceLifecycle struct {
	steps            []serviceStep
	extend           func(step string)
	started, stopped bool
}

// start starts each service in order. A failure stops the ones already
// started, in reverse, and is returned naming the service.
func (l *serviceLifecycle) start(ctx context.Context) error {
	if l.started {
		return nil
	}
	var started []serviceStep
	for _, st := range l.steps {
		if st.start == nil {
			continue
		}
		if l.extend != nil {
			l.extend("service start " + st.name)
		}
		if err := st.start(ctx); err != nil {
			for _, s := range slices.Backward(started) {
				if s.stop != nil {
					_ = s.stop(ctx)
				}
			}
			return fmt.Errorf("start %s: %w", st.name, err)
		}
		started = append(started, st)
	}
	l.started = true
	return nil
}

// stop stops every service that stops, in reverse order, whether or not it was
// started, and returns the first failure; a failure does not stop the rest.
func (l *serviceLifecycle) stop(ctx context.Context) error {
	if l.stopped {
		return nil
	}
	var firstErr error
	for _, st := range slices.Backward(l.steps) {
		if st.stop == nil {
			continue
		}
		if err := st.stop(ctx); err != nil && firstErr == nil {
			firstErr = fmt.Errorf("stop %s: %w", st.name, err)
		}
	}
	l.stopped = true
	return firstErr
}

// buildVectorANN builds the in-memory ANN vector store for dedup Layer 2. The
// backend is config-selectable (config.VectorIndexBackend): "hnsw" (default,
// coder/hnsw graph, sub-linear search) or "chromem" (brute-force cosine scan,
// see resolveVectorBackend for why picking it is audible). Both satisfy
// database.VectorANNStore. Optional: without a database path, or when the
// chromem store fails to open, it returns an UNTYPED nil, so the dedup
// engine's chromemStore != nil guards hold (a typed-nil pointer in the
// interface would read as non-nil, the classic Go nil-interface trap) and dedup
// falls back to the Pebble linear scan.
func buildVectorANN(cfg *config.Config) database.VectorANNStore {
	if cfg.DatabasePath == "" {
		return nil
	}
	dir := filepath.Dir(cfg.DatabasePath)
	// Dimension is config-driven so a local model (e.g. bge-m3 = 1024) can
	// replace OpenAI text-embedding-3-large (3072). Guard against a zero value:
	// an upgraded install loads an older config_blob that predates
	// EmbeddingDimensions (whole-struct replace zeroes it), so fall back to the
	// historical 3072 default rather than build a 0-dim store.
	dims := cfg.Embedding.Dimensions
	if dims <= 0 {
		dims = 3072
	}
	if resolveVectorBackend(cfg.Embedding.VectorBackend) == "hnsw" {
		return database.NewHNSWEmbeddingStore(dims)
	}
	store, err := database.NewChromemEmbeddingStore(dir, dims)
	if err != nil {
		return nil
	}
	return store
}

// buildDedupEngine builds the duplicate detection engine, or returns nil
// without an embedding store or an embedding client.
//
// The engine is built whenever books has an AI layer: which endpoint embeds is
// the router's, and a library with no books.embed_text endpoint fails its
// embedding runs at run time (ai.ErrNoCapableEndpoint), as the router reports
// it. HEAD gated this on ai_backend.embedding_mode, which M6 folded into
// ai_endpoints.
func buildDedupEngine(store database.Store, cfg *config.Config, sv *services) (*dedup.Engine, error) {
	if sv.embeddingStore == nil || sv.embedClient == nil {
		return nil, nil
	}
	// The layer is the Layer 3 reviewer; its IsEnabled (enable_ai_parsing)
	// gates the review at run time.
	var reviewer dedup.LLMReviewer
	if sv.aiParser != nil {
		reviewer = sv.aiParser
	}
	// The unified scorer's bands + per-kind confidence bounds come from the
	// persisted dedup.signals settings (config.yaml overlaid by the DB settings
	// blob) and are handed to the engine HERE, at construction. An invalid
	// config fails the build, and so server startup, loudly. Until 2026-09-02
	// this block wrote the same values into two unified package globals that
	// the engine never read, so every configured band threshold was inert and
	// scoring ran on the compiled-in 97/90/75/60.
	//
	// Fail-closed: a ladder that does not convert refuses the start rather than
	// scoring on the compiled-in defaults.
	scoreCfg, err := cfg.Dedup.Signals.ScoreConfig()
	if err != nil {
		return nil, fmt.Errorf("dedup engine: %w — refusing to start on default thresholds. The effective value is the dedup.signals settings persisted by the config store (written by PUT /api/v1/config, Settings → Dedup, and calibrate-composite apply) over config.yaml's; the persisted value wins, so re-save a valid ladder through the API/Settings page if config.yaml already looks right", err)
	}
	engine, err := dedup.NewEngine(sv.embeddingStore, store, sv.embedClient, reviewer, sv.merge, scoreCfg)
	if err != nil {
		return nil, fmt.Errorf("dedup engine: %w", err)
	}
	// Log the ladder the engine will actually score on, once, so a deploy can
	// be checked against the persisted settings without reading the DB blob.
	// (Review-round M5.)
	servicesLog.Info("dedup engine: effective score ladder certain=%v high=%v medium=%v review=%v confidence_overrides=%d (config.yaml dedup.signals overlaid by the persisted settings blob)",
		scoreCfg.BandCertainMin, scoreCfg.BandHighMin, scoreCfg.BandMediumMin, scoreCfg.BandReviewMin,
		len(cfg.Dedup.Signals.Confidence))
	// Every later PUT /api/v1/config that changes dedup.signals reaches the
	// live engine through the dedup plugin's config Facade UpdateHook
	// (review-round H2), which also re-bands the stored candidate rows under
	// the new ladder (H3): AutoResolveCertain reads the STORED band, so
	// swapping the ladder without a rescore would leave rows auto-merging on
	// the old one. The hook is installed by the dedup PLUGIN
	// (dedupplugin.Plugin.RegisterScoreHook, from services.postInit), not
	// here: it queues the re-band as the dedup.rescore operation.
	//
	// Window-print signal (02-PR8). The index methods are a Pebble capability
	// the decorator does not carry, so resolve them through the chain. The
	// collector emits nothing until dedup.window-index-build has completed a
	// pass.
	if ws, ok := database.AsCapability[dedup.WindowAcoustIDStore](store); ok {
		engine.SetWindowStore(ws)
	} else {
		logger.New("dedup").Info("dedup engine: store has no window-print index (non-Pebble backend); window_acoustid signal off")
	}
	engine.BookHighThreshold = cfg.Dedup.BookHighThreshold
	engine.BookLowThreshold = cfg.Dedup.BookLowThreshold
	engine.AuthorHighThreshold = cfg.Dedup.AuthorHighThreshold
	engine.AuthorLowThreshold = cfg.Dedup.AuthorLowThreshold
	engine.AutoMergeEnabled = cfg.Dedup.AutoMergeEnabled
	return engine, nil
}

// buildITunesService builds the iTunes integration service. It lives here
// rather than in internal/itunes/service because the OrganizerFactory closure
// needs internal/organizer + internal/config, and itunesservice deliberately
// avoids importing internal/organizer (see internal/itunes/service/types.go
// BookOrganizer comment). A construction failure falls back to the disabled
// service, so the result is never nil.
func buildITunesService(store itunesWireStore, cfg *config.Config, events topics.Publisher, mf *metafetch.Service) *itunesservice.Service {
	svc, err := itunesservice.New(itunesservice.Deps{
		Store: store,
		Config: itunesservice.Config{
			Enabled:         true,
			LibraryReadPath: cfg.ITunes.LibraryReadPath,
		},
		EventBus:  events,
		Metafetch: mf,
		OrganizerFactory: func() itunesservice.BookOrganizer {
			org := organizer.NewOrganizer(cfg)
			org.SetStore(store)
			return org
		},
	})
	if err != nil {
		servicesLog.Warn("iTunes service construction failed, falling back to disabled: %v", err)
		return itunesservice.NewDisabled()
	}
	return svc
}

// adoptServices sets the server's service fields from sv and wires the ops
// registry, before anything starts.
func (s *Server) adoptServices(sv *services) {
	s.audiobookService = sv.audiobook
	s.batchService = sv.batch
	s.workService = sv.work
	s.scanService = sv.scan
	s.dashboardService = sv.dashboard
	s.systemService = sv.system
	s.metadataStateService = sv.metadataState
	s.metadataFetchService = sv.metaFetch
	s.olService = sv.ol
	s.mergeService = sv.merge
	s.organizeService = sv.organize
	s.quarantineSvc = sv.quarantine
	s.activityService = sv.activity
	s.activityWriter = sv.activityWriter
	s.embeddingStore = sv.embeddingStore
	s.embedClient = sv.embedClient
	s.dedupEngine = sv.dedup
	s.vectorANN = sv.vectorANN
	s.acoustidPlugin = sv.acoustidPlugin
	s.pipelineManager = sv.pipeline
	s.itunesSvc = sv.itunes
	// An interface field: assigned only when the store exists, so a server
	// without one holds a nil interface rather than a typed-nil pointer that
	// reads as non-nil (the cache snapshotter's nil check).
	if sv.metricsStore != nil {
		s.metricsStore = sv.metricsStore
	}
	if sv.aiScanStore != nil {
		s.aiScanStore = sv.aiScanStore
		wireScanApplyClaims(sv.aiScanStore, s.opRegistry)
	}
	s.services = sv.lifecycle
}

// wireOpRegistry configures the ops registry NewServer built, before it starts.
func (s *Server) wireOpRegistry() {
	if s.opRegistry == nil {
		return
	}
	if s.tasksOnCore != nil {
		// SetTasksOnCore refuses only a nil forward, which this branch excludes.
		if err := s.opRegistry.SetTasksOnCore(s.tasksOnCore); err != nil {
			panic(fmt.Sprintf("server: forward HEAD enqueues to core: %v", err))
		}
	}
	if s.activityService != nil {
		s.opRegistry.SetActivityRecorder(s.activityService)
	}
	// Decorates every run's context with the op ID, both as a slog attribute
	// and in the form maintenance.OpIDFromContext reads. See
	// opRunContextDecorator in op_run_context.go for why the second one
	// matters: without it the ops that record undo history recorded nothing.
	s.opRegistry.SetRunContextDecorator(opRunContextDecorator)
	// An automatic resume (the boot sweep, a scan stand-down's release) has no
	// caller to ask and merges the checkpoint through a map, so a file-moving
	// run whose stored params hold two keys differing only in case is failed
	// rather than replayed (opaccess.StoredParamsRefusal).
	s.opRegistry.SetResumeParamsGuard(opaccess.StoredParamsRefusal)
	// A stuck or never_reported watchdog strike asks the runtime flight
	// recorder for a snapshot.
	s.opRegistry.SetWatchdogStrikeHook(s.requestWatchdogTrace)
	// Coalesce metadata-apply bursts: the scan a stand-down parked is
	// re-queued only after this grace (read live at each last release).
	s.opRegistry.SetScanStandDownGraceFunc(func() time.Duration {
		return time.Duration(config.AppConfig.ScanStandDownGraceSeconds) * time.Second
	})
}

// itunesWireStore is the iTunes service's own store plus the organizer surface
// its path-repair tier hands to org.SetStore. Two entries, both named, so this
// re-narrows on its own when either package does.
type itunesWireStore interface {
	itunesservice.Store
	organizer.OrganizerStore
}

// isChildProcess reports whether this process is an operation-runner child. A
// var so a test can run the child path in process.
var isChildProcess = opsregistry.IsChildMode

// wireScanApplyClaims makes an ai.author-scan-apply claim hold its scan only
// while the claiming operation runs in this process, and drops the claims the
// previous process left: a run that died without releasing used to hold its scan
// for the whole three-hour TTL (database.AIScanApplyClaimTTL), refusing every
// apply and supersede of it. Without a registry the TTL alone still applies.
//
// Not in an operation-runner child (opsregistry.IsChildMode): its registry knows
// only the one op the child runs, so every claim the parent's runs hold would
// read as dead. Clearing them would let a newer scan supersede a scan the parent
// is applying, and judging liveness by that registry would do the same at claim
// time. A child keeps the TTL rule alone.
func wireScanApplyClaims(store *database.AIScanStore, reg *opsregistry.Registry) {
	if reg == nil || isChildProcess() {
		return
	}
	store.SetApplyRunLiveness(reg.IsRunning)
	if n, err := store.ClearDeadApplyClaims(); err != nil {
		logger.New("aiscan").Warn("could not clear the scan-apply claims of runs that are not running: %v", err)
	} else if n > 0 {
		logger.New("aiscan").Info("cleared %d scan-apply claim(s) of runs that are not running", n)
	}
}

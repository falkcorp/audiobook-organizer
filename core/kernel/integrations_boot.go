// file: core/kernel/integrations_boot.go
// guid: 7d1e5b0c-3a84-4f62-9c27-b85e1f04a9d3

package kernel

import (
	"context"
	"errors"
	"fmt"
	"iter"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/falkcorp/mediacore/audit"
	"github.com/falkcorp/mediacore/config"
	"github.com/falkcorp/mediacore/events"
	"github.com/falkcorp/mediacore/integrations"
	"github.com/falkcorp/mediacore/integrations/ai"
	"github.com/falkcorp/mediacore/integrations/notify"
	"github.com/falkcorp/mediacore/integrations/providerhttp"
	"github.com/falkcorp/mediacore/internal/bootseam"
	"github.com/falkcorp/mediacore/internal/executor"
	"github.com/falkcorp/mediacore/internal/instancestore"
	"github.com/falkcorp/mediacore/internal/storagemigrate"
	"github.com/falkcorp/mediacore/library"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/outbox"
	"github.com/falkcorp/mediacore/rbac"
	"github.com/falkcorp/mediacore/secrets"
	"github.com/falkcorp/mediacore/storage"
	"github.com/falkcorp/mediacore/tasks"
)

// The F7 integrations switch (Config.IntegrationsBoot, F7-09 flip stage 1):
// the call sites of the dark constructors in integrations_flip.go,
// integrations_build.go, index_engine.go and derived.go, in boot order:
//
//   - P2 (storageOwners): integrationsStorageOwners, the five integrations
//     owners and the index owner;
//   - P4b (migrateStorage): bindIntegrationImporters, Importers.Integrations,
//     AIJobs and Notify over core's native importers, the instance importer
//     judged by a validation Registry built from Config.CutoverCatalogs
//     (ruling R3), since no module has registered anything yet;
//   - P5 (services): buildIntegrationsBoot, buildIntegrations, the index
//     engine, and the integration and library-browse routes on core's group
//     after the identity mount (Describe: describeIntegrationRoutes);
//   - P6 (register): applyIntegrationsDeps fills each module's Deps,
//     registrarAI hands Registrar.AICapability the router, and
//     loadIntegrations registers each module's adapters under its origin and
//     loads the Registry once; registerCoreKinds adds integrationDefinitions;
//   - P7 (identityConsume and consume): integrationsTopicSpecs with core's
//     topics, the notify consumer with core's outbox handlers,
//     consumeIntegrations (freezeAI, derivedProblems, the Required kinds);
//     constructTasks binds the router's late stager to a service stager;
//   - Run: the index reconciler starts with the workers (step 3a) and stops
//     before the store closes; closeCore closes the services in reverse.
//
// Later flip stages hook in here: M6 (stage 2) reads the importers bound at
// P4b, which the dry run binds too (dryrun_wire.go bindIntegrations); the search
// stage (3) registers books' derived indexes, which needs runDerived at Run
// step (3a) with a start path for the books.derived.<name>.build kinds; the
// AI stage (4) switches books' callers onto Deps.AI.

// CutoverCatalog is one module's entry of Config.CutoverCatalogs: the
// adapters, AI capabilities and notifiable topics its Register will declare,
// which P4b's validation Registry judges a migrated row against (ruling R3).
type CutoverCatalog struct {
	Module         string
	Adapters       []integrations.Descriptor
	AICapabilities []ai.CapabilitySpec
	Topics         []events.TopicSpec
	// Repair, when set, runs at the end of P4b, after the data steps ran and
	// before P5 builds the Registry that P6 loads: a module's fix-up of the
	// integration rows an earlier build of its cutover wrote, which a
	// create-only importer cannot correct by running the step again (books:
	// m6.RepairMetadataCredentials). It must be idempotent, because it runs
	// on every boot. An error fails the boot.
	Repair func(ctx context.Context, in CutoverRepair) error
}

// CutoverRepair is what a CutoverCatalog.Repair works over: core's instance
// store over c/integrations/ and the batches it commits in, the secrets
// importer and the integration-secret read the cutover steps use
// (Importers.Secrets and SecretValue), and the audit store a rewritten row's
// record is staged with.
type CutoverRepair struct {
	Instances   integrations.InstanceStore
	NewBatch    func() *storage.Batch
	Secrets     secrets.Importer
	SecretValue func(ctx context.Context, n secrets.Name) (value string, found bool, err error)
	Audit       integrations.AuditRecorder
}

// errIntegrationsBoot is a boot that set the integrations switch without what
// it is built over: the identity boot (the secrets store, audit, the events
// bus and the outbox) and the tasks switch (the router's stager and the core
// kinds).
var errIntegrationsBoot = errors.New("kernel: the integrations switch (Config.IntegrationsBoot) needs the identity boot (IdentityBoot) and the tasks switch (TasksBoot)")

// integrationsHealthKind is core.integrations.health (05-metadata M1.4 step 5):
// every configured instance probed, on core.integrations.schedules.health.
const integrationsHealthKind tasks.Kind = "core.integrations.health"

// integrationsHealthScheduleKey is the kind's schedule (core_sections.go).
const integrationsHealthScheduleKey = "core.integrations.schedules.health"

// integrationsHealthStartReason is the kind's SystemStart: the scheduler starts
// it as core's system actor.
const integrationsHealthStartReason = "started by the scheduler's tick as core's system actor (core.integrations.schedules.health), which probes every configured instance as HEAD's health loops did; a person's or an API key's start keeps core:integrations.manage"

// integrationsOn is the switch.
func (k *Kernel) integrationsOn() bool { return k.cfg.IntegrationsBoot }

// integrationsStorageOwners are the owners the switch adds to the store's
// owner list: core's five integrations owners and the index owner. None
// declares a claim or a level step (TestIntegrationsOwners_NoClaimsNoLevel).
func (k *Kernel) integrationsStorageOwners() []storage.OwnerSpec {
	if !k.integrationsOn() {
		return nil
	}
	return append(integrationsOwners(), indexOwnerSpec())
}

// sectionReader is the effective value of a core section's live handle, nil
// when there is no config boot or the section is not registered (every
// constructor defaults a nil reader).
func sectionReader[T any](cb *configBoot) func() T {
	if cb == nil {
		return nil
	}
	h, ok := handleOf[T](cb.handles)
	if !ok {
		return nil
	}
	return func() T { return *h.Get() }
}

// sectionHandle is the live handle of section T, nil without a core config
// boot or with no such section.
func sectionHandle[T any](cb *configBoot) *config.Handle[T] {
	if cb == nil {
		return nil
	}
	h, _ := handleOf[T](cb.handles)
	return h
}

// ---- P4b: the importers M6 stages through ---------------------------------

// bindIntegrationImporters binds Importers.Integrations, AIJobs and Notify
// over core's native importers, at the start of P4b. The instance importer
// stages its audit records with the audit store and judges each row with a
// validation Registry and router built here from Config.CutoverCatalogs and
// Config.Adapters (ruling R3: the real Registry is built at P5, after the
// cutover ran); the AI job importer checks capabilities against that router's
// catalog, and the notify importer checks topics against core's catalog and
// the catalogs' topics. The returned close releases the validation services
// once P4b's steps ran; nothing outlives P4b.
func (k *Kernel) bindIntegrationImporters(ctx context.Context, db *storage.DB) (func(), error) {
	noop := func() {}
	if !k.integrationsOn() {
		return noop, nil
	}
	ks := func(o storage.Owner) (storage.Keyspace, error) {
		s, ok := db.Keyspace(o)
		if !ok {
			return storage.Keyspace{}, fmt.Errorf("kernel: integrations importers: the store has no %s keyspace", o)
		}
		return s, nil
	}
	iks, err := ks(instancestore.Owner)
	if err != nil {
		return noop, err
	}
	aks, err := ks(ai.Owner)
	if err != nil {
		return noop, err
	}
	nks, err := ks(notify.Owner)
	if err != nil {
		return noop, err
	}
	if k.audit == nil || k.sec == nil {
		// An open without the audit store or the secrets store (an offline
		// command that opens no keyring) cannot stage an import: the importers
		// stay unbound and a step that reaches one fails with
		// module.ErrImporterNotBound.
		return noop, nil
	}
	reg, router, err := k.validationRegistry(iks)
	if err != nil {
		return noop, err
	}
	k.importers().bindIntegrations(
		integrations.NativeImporter(iks, integrations.ImportAudit(chunkRegionAudit{k.audit}), integrations.ImportValidator(reg)),
		ai.NativeImporter(aks, ai.ImportWithCatalog(router)),
		notify.NativeImporter(nks, notify.WithCatalog(k.cutoverTopicCatalog())),
	)
	return func() {
		if err := errors.Join(router.Close(), reg.Close(context.WithoutCancel(ctx))); err != nil {
			k.coreLog("integrations").Warn("kernel: the cutover validation registry did not close cleanly", "err", err)
		}
	}, nil
}

// chunkRegionAudit is the instance importer's audit recorder at P4b: RecordIn
// inside the data migration chunk's crash-matrix region,
// storagemigrate.LabelChunk. The record itself is staged into the chunk's batch;
// its one durable write of its own is the audit sequence's lease refill
// (storage.Sequence), which commits outside that batch. It is a write of the
// chunk writer, under the chunk's label for the reason inChunkRegion gives the
// quarantine lease: the shards commit concurrently and a region is the boot's,
// so a label of its own would be counted as whichever region another shard had
// open. Without it the lease is an unlabelled durable write of the flip boot
// (TestBootCrashMatrix_ABOFlipCoversEveryWriter, F7-09 stage 2).
type chunkRegionAudit struct{ integrations.AuditRecorder }

func (a chunkRegionAudit) RecordIn(ctx context.Context, b *storage.Batch, e audit.Event) error {
	exit := bootseam.Region(ctx, storagemigrate.LabelChunk)
	defer exit()
	return a.AuditRecorder.RecordIn(ctx, b, e)
}

// LabelCutoverRepair is the crash-matrix region of the cutover catalogs'
// Repair hooks (runCutoverRepairs): each hook's batches and its audit
// sequence's lease, at the end of P4b.
const LabelCutoverRepair = "integrations.cutover.repair"

// runCutoverRepairs runs each catalog's Repair at the end of P4b, after
// db.Migrate ran the data steps and before P5 builds the Registry, so a
// repaired row is what the Registry loads at the end of P6. Without the switch,
// or on an open without the audit and secrets stores (an offline command that
// opens no keyring), it runs nothing.
func (k *Kernel) runCutoverRepairs(ctx context.Context, db *storage.DB) error {
	if !k.integrationsOn() || k.audit == nil || k.sec == nil || k.importerSec == nil {
		return nil
	}
	var iks storage.Keyspace
	found := false
	for _, c := range k.cfg.CutoverCatalogs {
		if c.Repair == nil {
			continue
		}
		if !found {
			s, ok := db.Keyspace(instancestore.Owner)
			if !ok {
				return fmt.Errorf("kernel: cutover repair: the store has no %s keyspace", instancestore.Owner)
			}
			iks, found = s, true
		}
		in := CutoverRepair{
			Instances:   integrations.NativeInstanceStore(iks),
			NewBatch:    iks.NewBatch,
			Secrets:     k.importerSec,
			SecretValue: k.importers().secretValue,
			Audit:       k.audit,
		}
		exit := bootseam.Region(ctx, LabelCutoverRepair)
		err := c.Repair(ctx, in)
		exit()
		if err != nil {
			return fmt.Errorf("kernel: module %s: cutover repair: %w", c.Module, err)
		}
	}
	return nil
}

// validationRegistry is the throwaway Registry and router of ruling R3: the
// adapters of Config.Adapters under "core" and of each catalog under its
// module, the ai validator the router installs, and every catalog's AI
// capability, frozen. It is never loaded and never serves; the importer only
// asks it to judge a row.
func (k *Kernel) validationRegistry(iks storage.Keyspace) (*integrations.Registry, *ai.Router, error) {
	reg, err := integrations.New(integrations.Options{
		Store:    integrations.NativeInstanceStore(iks),
		NewBatch: iks.NewBatch,
		Secrets:  k.sec.store,
		Audit:    k.audit,
		Logger:   k.coreLog("integrations"),
	})
	if err != nil {
		return nil, nil, fmt.Errorf("kernel: cutover validation registry: %w", err)
	}
	fail := func(err error) (*integrations.Registry, *ai.Router, error) {
		return nil, nil, errors.Join(fmt.Errorf("kernel: cutover validation registry: %w", err), reg.Close(context.Background()))
	}
	if len(k.cfg.Adapters) > 0 {
		if err := reg.Register("core", k.cfg.Adapters...); err != nil {
			return fail(err)
		}
	}
	for _, c := range k.cfg.CutoverCatalogs {
		if len(c.Adapters) > 0 {
			if err := reg.Register(c.Module, c.Adapters...); err != nil {
				return fail(err)
			}
		}
	}
	router, err := ai.NewRouter(ai.RouterOptions{Registry: reg, Logger: k.coreLog("ai")})
	if err != nil {
		return fail(err)
	}
	for _, c := range k.cfg.CutoverCatalogs {
		for _, spec := range c.AICapabilities {
			if _, err := router.RegisterCapability(c.Module, spec); err != nil {
				return fail(errors.Join(err, router.Close()))
			}
		}
	}
	router.FreezeCatalog()
	return reg, router, nil
}

// cutoverTopicCatalog is the catalog the notify importer checks a migrated
// rule's topics against at P4b, before any topic is declared on the bus:
// core's topics, the integrations topics and every catalog's topics, each
// module's under its own name.
func (k *Kernel) cutoverTopicCatalog() events.Catalog {
	all := slices.Concat(coreTopics(), integrationsTopicSpecs())
	for _, c := range k.cfg.CutoverCatalogs {
		all = append(all, c.Topics...)
	}
	m := make(staticCatalog, len(all))
	for _, t := range all {
		m[t.Name] = t
	}
	return m
}

// staticCatalog is an events.Catalog over a fixed set of specs.
type staticCatalog map[string]events.TopicSpec

func (c staticCatalog) Lookup(name string) (events.TopicSpec, bool) {
	t, ok := c[name]
	return t, ok
}

func (c staticCatalog) All() iter.Seq[events.TopicSpec] {
	return func(yield func(events.TopicSpec) bool) {
		for _, n := range slices.Sorted(maps.Keys(c)) {
			if !yield(c[n]) {
				return
			}
		}
	}
}

// ---- P5: the services, the index engine and the routes -------------------

// buildIntegrationsBoot is P5's integrations step, after the identity
// services and their mount: the services (buildIntegrations), the index
// engine over <store's directory>/index, and the integration and
// library-browse routes on core's group. Without the switch it builds
// nothing; with it and without the identity boot, the tasks switch or an
// open store the boot fails (fail closed).
func (k *Kernel) buildIntegrationsBoot(ctx context.Context) error {
	if !k.integrationsOn() {
		return nil
	}
	if !k.identityBootDeclared() || !k.tasksFlipOn() {
		return errIntegrationsBoot
	}
	if k.store == nil || k.store.db == nil || k.events == nil || k.events.flip == nil || k.sec == nil {
		return errors.New("kernel: integrations: P5 needs the open store, the secrets store and the events flip's outbox")
	}
	db := k.store.db
	k.integStager = &lateStager{}
	in := integrationsInputs{
		AppID:         k.cfg.AppID,
		Keyspace:      db.Keyspace,
		Secrets:       k.sec.store,
		Integrations:  sectionReader[integrationsSettings](k.cfgBoot),
		ProviderHTTP:  sectionReader[providerHTTPSettings](k.cfgBoot),
		AI:            sectionReader[aiSettings](k.cfgBoot),
		Notify:        sectionReader[notifySettings](k.cfgBoot),
		Library:       sectionReader[librarySettings](k.cfgBoot),
		LibraryHandle: sectionHandle[librarySettings](k.cfgBoot),
		Download:      sectionReader[downloadSettings](k.cfgBoot),
		Metrics:       k.provider,
		Catalog:       k.events.catalog,
		Publisher:     func() events.Publisher { return k.events.bus },
		Outbox:        k.events.flip.outbox.ob,
		Stager:        k.integStager,
		Audit:         k.audit,
		Adapters:      k.cfg.Adapters,
		LegacyRoutes:  k.cfg.IntegrationLegacyRoutes,
		// The operator layer's values (PassthroughValues), read when the
		// Registry loads at the end of P6 (loadIntegrations).
		OperatorInstances: k.cfg.OperatorInstances,
		InstallID:         db.Admin().InstallID(),
		ModuleEnabled:     k.moduleEnabled,
		HasCapability:     k.moduleHasCapability,
		ExcludePaths:      k.cfg.LibraryExcludePaths,
		Log:               k.coreLog,
		Now:               bootClock(ctx),
	}
	// Ruling R7: every probe the Registry runs is observed by the router, so a
	// health probe that succeeds clears an AI instance's transient bench (a
	// quota bench stays; ai.ObserveProbe). The Registry is built before the
	// router (build order), so the hook reads the router when it is called.
	var s *integrationsServices
	in.Probed = func(ref integrations.Ref, h integrations.Health) {
		if s != nil && s.ai != nil {
			s.ai.ObserveProbe(ref, h)
		}
	}
	s, err := buildIntegrations(ctx, in)
	if err != nil {
		return err
	}
	k.integ = s
	if k.cfg.StoragePath == "" || !filepath.IsAbs(k.cfg.StoragePath) {
		return fmt.Errorf("kernel: integrations: the index engine needs an absolute store path, got %q", k.cfg.StoragePath)
	}
	ix := indexInputs{DB: db, Dir: filepath.Join(filepath.Dir(k.cfg.StoragePath), "index"), Log: k.coreLog("index")}
	if k.cfgBoot != nil {
		if h, ok := handleOf[indexSettings](k.cfgBoot.handles); ok {
			ix.Settings = h
		}
	}
	if k.index, err = buildIndexEngine(ix); err != nil {
		return err
	}
	mountIntegrationRoutes(k.router.CoreGroup(), s)
	return mountLibraryRoutes(k.router.CoreGroup(), s.library, k.coreLog("library"))
}

// describeIntegrations is Describe's counterpart: the same routes over inputs
// that cannot serve, so the OpenAPI document carries them.
func (k *Kernel) describeIntegrations() error {
	if !k.integrationsOn() {
		return nil
	}
	return describeIntegrationRoutes(k.router, k.cfg.IntegrationLegacyRoutes)
}

// moduleEnabled is library.Options.Enabled: core's owners and every enabled
// module's.
func (k *Kernel) moduleEnabled(owner storage.Owner) bool {
	for _, e := range k.entries {
		if storage.Owner(e.man.ID) == owner {
			return e.enabled
		}
	}
	return true
}

// moduleHasCapability is library.Options.HasCapability: a module holds
// library.CapabilityDownload when its manifest requires the download kind.
func (k *Kernel) moduleHasCapability(owner storage.Owner, capability string) bool {
	if capability != library.CapabilityDownload {
		return false
	}
	for _, e := range k.entries {
		if storage.Owner(e.man.ID) != owner {
			continue
		}
		return slices.ContainsFunc(e.man.Requires, func(r module.CapabilityRequirement) bool { return r.Kind == integrations.KindDownload })
	}
	return false
}

// ---- P6: the modules' Deps, capabilities and adapters --------------------

// applyIntegrationsDeps fills a module's F7 Deps (06 §6.4.4) from the
// services P5 built; nothing without the switch.
func (k *Kernel) applyIntegrationsDeps(d *module.Deps, man module.Manifest) {
	if k.integ == nil {
		return
	}
	x := k.integ.depsFor(string(man.ID))
	d.Library, d.HTTP, d.Integrations, d.Downloads, d.AI, d.Notify = x.Library, x.HTTP, x.Integrations, x.Downloads, x.AI, x.Notify
	if k.index != nil {
		d.Storage.Indexes = indexOpenerFor(k.index, string(man.ID))
	}
	if k.store != nil && k.store.db != nil && len(man.Storage.Derived) > 0 {
		d.Storage.Derived = make(map[string]storage.Derived, len(man.Storage.Derived))
		for _, di := range man.Storage.Derived {
			if h, err := k.store.db.Derived(storage.Owner(man.ID), di.Name); err == nil {
				d.Storage.Derived[di.Name] = h
			} else {
				k.log.Warn("kernel: no handle for a declared derived index", "module", string(man.ID), "index", di.Name, "err", err)
			}
		}
	}
}

// registrarAI is RegistrarConfig.AI: Registrar.AICapability registers in the
// router's catalog. nil without the switch, which records only.
func (k *Kernel) registrarAI() func(string, ai.CapabilitySpec) (ai.Capability, error) {
	if k.integ == nil || k.integ.ai == nil {
		return nil
	}
	return k.integ.ai.RegisterCapability
}

// loadIntegrations runs at the end of P6, after every module's Register: each
// enabled module's adapters are registered under its own origin (core's were
// registered by buildIntegrations), then the Registry loads once over the
// stored rows and the operator layer (05-metadata M1.4 steps 1-2).
func (k *Kernel) loadIntegrations(ctx context.Context) error {
	if k.integ == nil {
		return nil
	}
	var errs []error
	for _, e := range k.entries {
		if e.enabled && len(e.rec.Adapters) > 0 {
			if err := k.integ.registerAdapters(string(e.man.ID), e.rec.Adapters...); err != nil {
				errs = append(errs, fmt.Errorf("kernel: module %s: adapters: %w", e.man.ID, err))
			}
		}
	}
	if err := errors.Join(errs...); err != nil {
		return err
	}
	var overlay iter.Seq2[config.Path, config.OperatorValue]
	if k.cfgBoot != nil && k.cfgBoot.store != nil {
		overlay = k.cfgBoot.store.PassthroughValues()
	}
	if err := k.integ.load(ctx, overlay); err != nil {
		return fmt.Errorf("kernel: integrations: load: %w", err)
	}
	return nil
}

// integrationDefinitions are the core kinds the switch registers at the end
// of P6, with core's other kinds: the health probe, library's transfer
// recovery, the index rebuild and the native bodies of the two late-owner
// kinds (release-holds with the instance-Ref filter, ruling R6; batch-poll
// over the router).
func (k *Kernel) integrationDefinitions() []tasks.Definition {
	if k.integ == nil {
		return nil
	}
	s := k.integ
	defs := []tasks.Definition{
		tasks.Task(integrationsHealthKind, tasks.TaskSpec[struct{}, struct{}]{
			Title:    "Probe integration health",
			Help:     "Probes every configured integration instance and records its health; an AI instance's capabilities are refreshed after its probe.",
			Effects:  tasks.Writes(tasks.Res("core", "integrations")),
			Perms:    tasks.Permissions{Start: rbac.Need("core:integrations.manage"), SystemStart: integrationsHealthStartReason, Manage: rbac.Need("core:tasks.manage")},
			Resume:   tasks.ResumeDrop,
			Timeout:  5 * time.Minute,
			Schedule: tasks.ScheduleFromConfig(integrationsHealthScheduleKey).Live(),
			Run: func(rc *tasks.RC, _ struct{}) (struct{}, error) {
				ctx := rc.Context()
				if err := s.probeAll(ctx); err != nil {
					return struct{}{}, err
				}
				// The probe cleared what it could (Probed, ruling R7); the
				// capabilities an endpoint reports are refreshed after it
				// (ai.Router.RefreshCaps' documented caller).
				var errs []error
				for inst := range s.registry.Instances(integrations.KindAI) {
					if !inst.Enabled {
						continue
					}
					if err := s.ai.RefreshCaps(ctx, inst.Ref); err != nil {
						rc.Log().Warn("ai capabilities not refreshed", "instance", inst.Ref.String(), "err", err)
						errs = append(errs, err)
					}
				}
				if len(errs) > 0 {
					rc.Log().Warn("some ai instances kept their cached capabilities", "count", len(errs))
				}
				return struct{}{}, nil
			},
		}),
		library.TransferRecoverTask(s.library),
		providerhttp.ReleaseHoldsTask(s.providerhttp),
		ai.BatchPollTask(s.ai),
	}
	if k.index != nil {
		defs = append(defs, k.index.RebuildTask())
	}
	return defs
}

// ---- P7 ------------------------------------------------------------------

// integrationsTopics are the topics the switch declares with core's.
func (k *Kernel) integrationsTopics() []events.TopicSpec {
	if k.integ == nil {
		return nil
	}
	return integrationsTopicSpecs()
}

// integrationsOutboxHandlers are core's outbox handlers under the switch: the
// notify delivery consumer, declared in coreOutboxConsumers.
func (k *Kernel) integrationsOutboxHandlers() []outbox.Handler {
	if k.integ == nil || k.integ.notify == nil {
		return nil
	}
	return []outbox.Handler{notifyConsumer(k.integ)}
}

// consumeIntegrations is P7's integrations check, with consume's: the router's
// catalog freezes (every module registered its capabilities at P6), every
// derived-index registration is checked against the manifests, and a module
// whose Manifest.Requires holds a Required kind with no enabled instance fails
// the boot. Library role requirements are a setup task, never a failure: each
// unmet one is logged.
func (k *Kernel) consumeIntegrations() []module.Problem {
	var probs []module.Problem
	specs := map[string]storage.Spec{}
	var decls []derivedDecl
	for _, e := range k.entries {
		if !e.enabled {
			continue
		}
		if len(e.man.Storage.Derived) > 0 {
			specs[string(e.man.ID)] = e.man.Storage
		}
		for _, d := range e.rec.Derived {
			decls = append(decls, derivedDecl{Module: string(e.man.ID), Name: d.Name, Hooks: d.Hooks, Build: d.Build})
		}
	}
	probs = append(probs, derivedProblems(specs, decls)...)
	if k.integ == nil {
		return probs
	}
	k.integ.freezeAI()
	for _, e := range k.entries {
		if !e.enabled {
			continue
		}
		for _, req := range e.man.Requires {
			if !req.Required || k.hasEnabledInstance(req.Kind) {
				continue
			}
			probs = append(probs, module.Problem{Module: e.man.ID, Kind: module.ProblemCapabilityMissing,
				Detail: fmt.Sprintf("Manifest.Requires: no enabled %s integration instance is configured (%s)", req.Kind, req.Why)})
		}
		for _, lr := range e.man.Library {
			if len(k.integ.library.Roots(library.RootFilter{Role: lr.Role})) == 0 {
				k.log.Warn("kernel: a library role the module asks for has no root; configure one in core.library.roots",
					"module", string(e.man.ID), "role", lr.Role.String(), "required", lr.Required, "why", lr.Why)
			}
		}
	}
	return probs
}

// hasEnabledInstance reports whether the Registry holds an enabled instance of
// kind.
func (k *Kernel) hasEnabledInstance(kind integrations.Kind) bool {
	for inst := range k.integ.registry.Instances(kind) {
		if inst.Enabled {
			return true
		}
	}
	return false
}

// bindIntegrationsStager binds the router's late stager to a service stager
// over the executor (executor.ServiceStager, named "ai", declaring the apply
// kinds the router's catalog registered), right after constructTasks built it.
func (k *Kernel) bindIntegrationsStager(x tasks.Executor) error {
	if k.integ == nil || k.integStager == nil {
		return nil
	}
	st, err := executor.ServiceStager(x, aiStageService, k.aiDeclares)
	if err != nil {
		return fmt.Errorf("kernel: integrations: the ai router's stager: %w", err)
	}
	k.integStager.bind(st)
	return nil
}

// aiStageService is the name the AI router stages module runs under.
const aiStageService = "ai"

// aiDeclares is the router's answer to "did the kind's owner declare it for
// the ai service": the apply kinds its capabilities registered.
func (k *Kernel) aiDeclares(kind tasks.Kind) bool {
	return k.integ != nil && k.integ.ai != nil && k.integ.ai.HasApplyKind(string(kind))
}

// ---- Run and stop --------------------------------------------------------

// startIntegrations starts the index reconciler at Run step (3a), with the
// workers and before the bus opens.
func (k *Kernel) startIntegrations(ctx context.Context) {
	if k.index != nil && k.indexRun == nil {
		k.indexRun = startIndex(ctx, k.index, k.coreLog("index"))
	}
}

// closeIntegrations stops the index reconciler, closes the engine and the
// services in the reverse of their build order. closeCore runs it after the
// executor and the bus stopped and before the store closes.
func (k *Kernel) closeIntegrations(ctx context.Context) error {
	var errs []error
	if k.indexRun != nil {
		errs = append(errs, stopIndex(ctx, k.indexRun))
		k.indexRun = nil
	}
	if k.index != nil {
		if err := k.index.Close(); err != nil {
			errs = append(errs, fmt.Errorf("kernel: close the index engine: %w", err))
		}
		k.index = nil
	}
	if k.integ != nil {
		errs = append(errs, k.integ.close(ctx))
		k.integ = nil
	}
	return errors.Join(errs...)
}

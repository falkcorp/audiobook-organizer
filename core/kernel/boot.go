// file: core/kernel/boot.go
// guid: 0c2d259d-1f0d-46d8-a42f-e27deea9ec56

package kernel

import (
	"context"
	"errors"
	"fmt"
	"io"
	"log/slog"
	"net/http"
	"os"
	"time"

	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/internal/sdnotify"
	"github.com/falkcorp/mediacore/log"
	"github.com/falkcorp/mediacore/metrics"
	"github.com/falkcorp/mediacore/module"
	"github.com/falkcorp/mediacore/version"

	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

// The phase label values of <namespace>_kernel_boot_phase_seconds, spelled
// exactly as 06 §6.9's one label set (OPS3-16). Only the phases that exist
// at release R1 are listed; storage.go has P2, P4a and P4b.
const (
	phaseP1 = "P1"
	phaseP5 = "P5"
	phaseP6 = "P6"
	phaseP7 = "P7"
	phaseP8 = "P8"
)

// phaseTiming is one phase's duration, kept until the gauge exists: P1 runs
// before P5 builds the metrics Provider.
type phaseTiming struct {
	phase string
	took  time.Duration
}

// boot runs the phases of 06 §6.5.1 that exist, in the table's order. For
// Describe it runs P1, P5, P6 and P7, then Router.Build without P8's
// handler. Logging is built before storage opens (05-logging §4 steps 1-2).
// On error everything built is closed in reverse.
func boot(ctx context.Context, c Config, describe bool) (_ *Kernel, err error) {
	k := &Kernel{cfg: c, notifier: c.Notifier, exit: c.Exit, listen: c.Listen, lifecycle: newLifecycle()}
	if k.notifier == nil {
		k.notifier = systemdNotifier{}
	}
	if k.exit == nil {
		k.exit = os.Exit
	}
	if k.listen == nil {
		k.listen = listenHTTP
	}
	defer func() {
		if err != nil {
			if cerr := k.closeCore(ctx, time.Now().Add(defaultShutdownBudget)); cerr != nil {
				err = fmt.Errorf("%w (closing after the failed boot: %v)", err, cerr)
			}
		}
	}()
	// The section cache a test handed this boot (bootseam.Seams.SectionCache):
	// the config boot's layered store (P0, P3) and the core config the tasks
	// wiring reads build their sections through it; nil in every production boot.
	if k.sectionCache, err = bootSectionCache(ctx); err != nil {
		return nil, err
	}
	k.configStoreSeen = bootConfigStoreSeen(ctx)
	k.stageSvcs = bootStageServices(ctx)
	if err := k.phase(phaseP1, func() error { return k.catalog(describe) }); err != nil {
		return nil, err
	}
	if err := k.buildLogging(describe); err != nil {
		return nil, err
	}
	// Before any module code runs, so a restart request refused before
	// readiness is logged (Lifecycle.RequestRestart).
	k.lifecycle.log = k.log
	// P0 (06 section 6.5.1) runs here, not first: the kernel's own logger, which
	// its warnings need, is built from Config.Log until slice (e) of F3-07 takes
	// core.log from the layers. Nothing before it reads state. Describe
	// performs no I/O, so it has no config boot.
	if !describe {
		// The startup table (startup_table.go): built here, with the core
		// rows, because P0 runs the first of them; the registry it reports
		// on is attached at P4c.
		if k.startup, err = newStartupTable(k.coreLog("startup")); err != nil {
			return nil, err
		}
		// No step extender: phase has just asked for start time for P0.
		if err := k.phase(phaseP0, func() error { return k.startup.stateDir(ctx, nil, k.bootCoreConfig) }); err != nil {
			return nil, err
		}
	}
	// P0a, the pre-boot swap, runs before anything opens the store (swap.go);
	// each storage phase of a restore or reset boot then journals its step.
	if k.swapWanted(describe) {
		if err := k.phase(phaseP0a, func() error { return k.runP0a(ctx) }); err != nil {
			return nil, err
		}
	}
	if k.cfgBoot != nil {
		if err := k.phase(phaseP3, func() error { return k.loadCoreConfig(ctx) }); err != nil {
			return nil, err
		}
	}
	if k.storageWanted(describe) {
		if err := k.phase(phaseP2, k.swapPhase(ctx, phaseP2, func() error { return k.openStorage(ctx) })); err != nil {
			return nil, err
		}
		if err := k.phase(phaseP4a, k.swapPhase(ctx, phaseP4a, func() error { return k.prepareStorage(ctx) })); err != nil {
			return nil, err
		}
		if err := k.phase(phaseP4b, k.swapPhase(ctx, phaseP4b, func() error { return k.migrateStorage(ctx) })); err != nil {
			return nil, err
		}
		// P4c (06 §6.5.1): the stores built over the migrated keyspaces.
		if err := k.phase(phaseP4c, func() error { return k.buildStores(ctx) }); err != nil {
			return nil, err
		}
		// P4d (06 §6.5.1): the config store reads its DB layer once.
		if k.cfgBoot != nil {
			if err := k.phase(phaseP4d, func() error { return k.p4d(ctx) }); err != nil {
				return nil, err
			}
		}
	}
	// The fake migration of the unit-lifecycle job (fakemigration_hook.go):
	// no step exists in any build without the unitlifecycle tag. It runs
	// where a migration does, after the store is open and before readiness,
	// and records no phase, so the phase label set stays 06 §6.9's.
	if !describe {
		if err := k.runBootSteps(ctx, fakeMigrationSteps()); err != nil {
			return nil, err
		}
	}
	if f := k.cfg.beforeP5; f != nil && !describe {
		if err := f(k); err != nil {
			return nil, err
		}
	}
	if err := k.phase(phaseP5, func() error { return k.services(ctx, describe) }); err != nil {
		return nil, err
	}
	if err := k.storageMetrics(ctx); err != nil {
		return nil, err
	}
	if err := k.coreStoreMetrics(); err != nil {
		return nil, err
	}
	// The audit store's instruments, once P5 built the Provider the store
	// could not take at construction (audit.go: it was built before P4b).
	if k.audit != nil {
		sc, err := auditMetrics(k.provider, k.audit)
		if err != nil {
			return nil, err
		}
		k.auditSc = sc
	}
	// The checkpoint sweeper (05-storage §5S.4 step 15): registered on the
	// open store once its gauge exists; Run starts it after readiness.
	k.newSweeper()
	if err := k.phase(phaseP6, func() error {
		// Core backup first under the backup switch: the modules' Deps.Backup
		// is the service it builds (backup_wire.go).
		if !describe {
			if err := k.buildBackup(ctx); err != nil {
				return err
			}
		}
		if err := k.register(ctx); err != nil {
			return err
		}
		if describe {
			return nil
		}
		// Every module registered its adapters: they join core's and the
		// Registry loads once (integrations_boot.go).
		if err := k.loadIntegrations(ctx); err != nil {
			return err
		}
		return k.registerCoreKinds(ctx)
	}); err != nil {
		return nil, err
	}
	// P7: the registrations are consumed and checked (problems of every kind
	// are reported together), then the tasks start rule runs over what was
	// registered (tasks.go). Describe opens no store, so it checks and builds
	// nothing.
	if err := k.phase(phaseP7, func() error {
		if err := k.consume(); err != nil {
			return err
		}
		if describe {
			return nil
		}
		// The enabled modules' startup rows, before any start hook runs one.
		if err := k.startup.addModules(k.entries); err != nil {
			return err
		}
		if k.identityBootDeclared() {
			if err := k.identityConsume(ctx); err != nil {
				return err
			}
		}
		if err := k.bindModuleHealth(); err != nil {
			return err
		}
		return k.buildTasks(ctx)
	}); err != nil {
		return nil, err
	}
	if describe {
		if _, err := k.router.Build(); err != nil {
			return nil, joined(problemsFrom("", err))
		}
		return k, nil
	}
	if err := k.phase(phaseP8, k.handlerPhase); err != nil {
		return nil, err
	}
	// A family refused through a Scope or the raw MeterProvider during
	// Register fails boot (05-metrics §8); Run checks again before the
	// listener for what the process-global install and the hooks' Starts
	// created.
	if err := k.familyTaken("during New"); err != nil {
		return nil, err
	}
	return k, nil
}

// bootStep is one step of work that runs during boot, after the storage
// phases and before readiness (only fakeMigrationSteps returns any). run is
// handed the step's start-timeout extension (Deps.ExtendStart for core's own
// owner, extendStart) and its logger, and calls extend itself, immediately
// before the step does its work: the per-step rule of 05-health §5H.3.4.
type bootStep struct {
	name string
	run  func(ctx context.Context, extend func(step string), l *slog.Logger) error
}

// runBootSteps runs steps in order and stops at the first error.
func (k *Kernel) runBootSteps(ctx context.Context, steps []bootStep) error {
	extend := k.extendStart(coreOwner)
	for _, s := range steps {
		if err := s.run(ctx, extend, k.coreLog("boot")); err != nil {
			return fmt.Errorf("kernel: boot step %q: %w", s.name, err)
		}
	}
	return nil
}

// phase runs one boot phase and records its duration on
// <namespace>_kernel_boot_phase_seconds{phase, step=""}, the phase total
// (06 §6.9). A phase before P5 is recorded once the gauge exists.
func (k *Kernel) phase(name string, fn func() error) error {
	// Every phase asks the service manager for start time before it runs
	// (05-health §5H.3.4): a phase is a step, and the request follows the
	// step, never a clock. A phase that holds a long loop extends again per
	// unit inside it (storage's open, checkpoint and migrations; the
	// registrations' own steps). Before Run no start window is open, so this
	// is the service-manager request alone.
	k.sendExtend(coreOwner, kernelStepPrefix+"boot "+name)
	start := time.Now()
	err := fn()
	k.timings = append(k.timings, phaseTiming{phase: name, took: time.Since(start)})
	k.flushTimings()
	return err
}

// flushTimings records the buffered phase durations once the gauge exists.
func (k *Kernel) flushTimings() {
	if k.bootPhase == nil {
		return
	}
	for _, t := range k.timings {
		k.bootPhase.Record(context.Background(), t.took.Seconds(),
			metric.WithAttributes(attribute.String("phase", t.phase), attribute.String("step", "")))
	}
	k.timings = k.timings[:0]
}

// services is P5 at R1 (06 §6.5.1 P5, A8), in this fixed order: the metrics
// Provider with its Prometheus registry (05-metrics §3), the kernel's own
// scope and gauge, and the router. Logging is built before P2 (boot).
func (k *Kernel) services(ctx context.Context, describe bool) error {
	if f := k.cfg.BeforeTelemetry; f != nil && !describe {
		if err := f(k.coreLog("otel")); err != nil {
			return fmt.Errorf("kernel: before telemetry: %w", err)
		}
	}
	if f := k.cfg.ProcessLogging; f != nil && !describe {
		if err := f(k.RootLogger(), k.StdlibLogHandler()); err != nil {
			return fmt.Errorf("kernel: process logging: %w", err)
		}
	}
	ids := make([]string, 0, len(k.entries))
	for _, e := range k.entries {
		ids = append(ids, string(e.man.ID))
	}
	serviceName := k.cfg.ServiceName
	if serviceName == "" {
		serviceName = k.cfg.AppID
	}
	mo := metrics.Options{
		AppID:           k.cfg.AppID,
		ServiceName:     serviceName,
		MetricNamespace: k.cfg.MetricNamespace,
		Modules:         ids,
		ServiceVersion:  k.cfg.Version,
		Prometheus:      true,
		Redactor:        k.redactor,
		Logger:          k.coreLog("metrics"),
	}
	// The app's OTLP push, span exporter and resource attributes (R1:
	// app.Options.Telemetry; F3: core.metrics and core.tracing). Describe
	// builds no exporter: it does no I/O (COR2-13).
	if t := k.cfg.Telemetry; t != nil && !describe {
		mo.OTLP, mo.Tracing = t.OTLP, t.Tracing
		mo.Environment, mo.InstanceID = t.Environment, t.InstanceID
	}
	p, err := metrics.New(ctx, mo)
	if err != nil {
		return fmt.Errorf("kernel: metrics provider: %w", err)
	}
	k.provider = p
	// The scope catalog (05-rbac §5 item 3): declared once, from core's own
	// scopes, and kept. Nothing enforces with it before F4; the executor's
	// system actors are built over it. The defaults-only core config the
	// executor, scheduler and task routes read (taskconfig.go) is not built
	// here: it costs about 14 ms a boot (130 to 240 ms under -race) and only
	// the tasks wiring reads it, so P7 builds it when tasks need it
	// (Kernel.coreConfig). Both are pure: Describe builds them too.
	if k.rbacCat, err = declareCoreCatalog(); err != nil {
		return err
	}
	if k.scope, err = p.Core("kernel", "phase", "step"); err != nil {
		return fmt.Errorf("kernel: metrics scope: %w", err)
	}
	if k.bootPhase, err = k.scope.Meter().Float64Gauge(k.scope.Prefix()+".boot_phase", metric.WithUnit("s"),
		metric.WithDescription("Duration of each boot phase of the last boot, set once per boot (06 §6.9).")); err != nil {
		return fmt.Errorf("kernel: boot phase gauge: %w", err)
	}
	if k.logging != nil {
		if k.logScope, err = registerLogMetrics(p, k.logging, withJournalCounters(k.journalCounters)); err != nil {
			return err
		}
	}
	httpScope, err := p.Core("http", "owner", "route", "class")
	if err != nil {
		return fmt.Errorf("kernel: http metrics scope: %w", err)
	}
	k.router = httpapi.NewRouter(httpapi.Options{
		ServerName:     serviceName,
		OpenAPI:        httpapi.OpenAPIOptions{Version: version.Version, CookieName: k.openAPICookieName()},
		CoRequirements: k.cfg.RouteCoRequirements,
	}, httpapi.Deps{Log: k.coreLog("http"), Metrics: httpScope, MeterProvider: p.MeterProvider(),
		TracerProvider: p.TracerProvider(), Propagator: p.Propagator(), Redactor: k.redactor})
	// Core's group claims /api/core/ now, before any module registers, so a
	// module's legacy prefix over it collides at P7 (05-http-api §4.9). Core
	// routes join it as their packages land.
	k.router.CoreGroup()
	// Health (health_wire.go): the series on the Provider, then /livez and
	// /readyz, Public, before any module handler.
	if err := k.attachHealthMetrics(); err != nil {
		return err
	}
	k.mountHealthProbes()
	// The identity boot's services (identity_p5.go), after the Provider and the
	// router they hang on. Describe opens no store and builds none.
	if k.identityBootDeclared() {
		if describe {
			if err := k.describeIdentity(); err != nil {
				return err
			}
			return k.describeIntegrations()
		}
		if err := k.buildIdentityServices(ctx); err != nil {
			return err
		}
		if err := k.mountIdentity(ctx); err != nil {
			return err
		}
		// The integrations switch (integrations_boot.go): after the identity
		// mount, whose stage 13 its routes are admitted by.
		return k.buildIntegrationsBoot(ctx)
	}
	if k.integrationsOn() {
		return errIntegrationsBoot
	}
	return nil
}

// openAPICookieName is the session cookie the OpenAPI documents' sessionCookie
// scheme names. An app that declared the identity boot has the name auth sets
// the cookie under (core.auth.session.cookie_name, read through the same
// reader auth's Settings come from, so the document and the Set-Cookie cannot
// drift); every other boot, and Describe, which opens no config store and so
// cannot see an operator-set name, has the <AppID>_session default the scheme
// always carried.
func (k *Kernel) openAPICookieName() string {
	if k.ident != nil && k.ident.settings != nil {
		if name := k.ident.settings().SessionCookie; name != "" {
			return name
		}
	}
	return k.cfg.AppID + "_session"
}

// buildLogging builds the App's log.Logging from core.log, or adopts
// Config.Logger. Describe discards its log output: it is an offline generator
// and does no I/O (COR2-13). Until config lands (F3) no layer can set core.log,
// so the section is Config.Log when the app supplies one (release R1 only:
// ABO's log_level and its file under the state directory), otherwise the
// defaults (text, info, stderr). output=file needs core.paths.state_dir, which
// is Config.LogDir until the config layer resolves it.
func (k *Kernel) buildLogging(describe bool) error {
	s := log.DefaultSettings()
	if k.cfg.Log != nil {
		s = *k.cfg.Log
	}
	k.redactor = log.NewRedactor(s.RedactKeys)
	if k.cfg.Logger != nil {
		k.log = k.coreLog("kernel")
		return nil
	}
	level, err := log.ParseLevel(s.Level)
	if err != nil {
		return fmt.Errorf("kernel: core.log.level: %w", err)
	}
	levels := make(map[string]slog.Level, len(s.Levels))
	for scope, v := range s.Levels {
		if levels[scope], err = log.ParseLevel(v); err != nil {
			return fmt.Errorf("kernel: core.log.levels.%s: %w", scope, err)
		}
	}
	var format log.Format
	switch s.Format {
	case "text":
		format = log.FormatText
	case "json":
		format = log.FormatJSON
	default:
		return fmt.Errorf("kernel: core.log.format: %q is not text or json", s.Format)
	}
	out, err := k.logOutput(s, describe)
	if err != nil {
		return err
	}
	l, err := log.New(log.Options{Output: out, Format: format, Level: level, Levels: levels,
		AddSource: s.AddSource, Redactor: k.redactor})
	if err != nil {
		return errors.Join(fmt.Errorf("kernel: logging: %w", err), k.closeLogFile())
	}
	k.logging = l
	k.log = k.coreLog("kernel")
	return nil
}

// logOutput is the primary output of core.log.output: stderr or stdout (or
// Config.LogOutput, which replaces both), or the rotating file under the
// state directory. With the file, Config.LogOutput (stderr by default) also
// receives every line while core.log.file.tee_stderr is true. The file and
// its root are closed by closeCore, after Logging. Describe discards its
// output and opens nothing (COR2-13).
func (k *Kernel) logOutput(s log.Settings, describe bool) (io.Writer, error) {
	tee := k.cfg.LogOutput
	if s.Output != "stderr" && s.Output != "stdout" && s.Output != "file" {
		return nil, fmt.Errorf("kernel: core.log.output: %q is not stderr, stdout or file", s.Output)
	}
	switch {
	case describe:
		return io.Discard, nil
	case s.Output == "file":
		if tee == nil {
			tee = os.Stderr
		}
		if k.cfg.LogDir == "" {
			return nil, errors.New("kernel: core.log.output is file but there is no state directory (Config.LogDir)")
		}
		path := s.File.Path
		if path == "" {
			path = "logs/" + k.cfg.AppID + ".log"
		}
		root, err := os.OpenRoot(k.cfg.LogDir)
		if err != nil {
			return nil, fmt.Errorf("kernel: core.log.file.path: open the state directory: %w", err)
		}
		f, err := log.OpenRotatingFile(root, path, int64(s.File.MaxSizeMB)<<20, s.File.MaxFiles)
		if err != nil {
			return nil, errors.Join(fmt.Errorf("kernel: core.log.file: %w", err), root.Close())
		}
		k.logClosers = []io.Closer{f, root}
		if !s.File.TeeStderr {
			return f, nil
		}
		return &fileTee{file: f, tee: tee}, nil
	case tee != nil:
		return tee, nil
	case s.Output == "stdout":
		return os.Stdout, nil
	default:
		return os.Stderr, nil
	}
}

// closeLogFile closes the file output and its root, once.
func (k *Kernel) closeLogFile() error {
	var errs []error
	for _, c := range k.logClosers {
		if err := c.Close(); err != nil {
			errs = append(errs, err)
		}
	}
	k.logClosers = nil
	return errors.Join(errs...)
}

// fileTee is the primary output with core.log.file.tee_stderr: every write
// goes to the file and to the tee, whatever the file's result (an io.MultiWriter
// would stop at the file's error). A file that closeCore already closed is not
// an error: a line logged after shutdown (a stop hook that outlived the
// budget) still reached the tee, so the pipeline does not count it as lost.
type fileTee struct {
	file *log.RotatingFile
	tee  io.Writer
}

func (t *fileTee) Write(p []byte) (int, error) {
	n, ferr := t.file.Write(p)
	_, terr := t.tee.Write(p)
	if ferr != nil && !errors.Is(ferr, os.ErrClosed) {
		return n, ferr
	}
	if ferr != nil {
		return len(p), terr
	}
	return n, nil
}

// coreLog is core's logger for one subsystem (module=core, 05-logging §3).
func (k *Kernel) coreLog(subsystem string) *slog.Logger {
	if k.logging != nil {
		return k.logging.Scope("core", subsystem)
	}
	if k.cfg.Logger != nil {
		return k.cfg.Logger.With(log.KeyModule, "core", log.KeySubsystem, subsystem)
	}
	return slog.New(slog.DiscardHandler)
}

// moduleLog is a module's Deps.Log: Logging.Module(id), or Config.Logger
// with the module attribute.
func (k *Kernel) moduleLog(id module.ID) *slog.Logger {
	if k.logging != nil {
		return k.logging.Module(string(id))
	}
	return k.cfg.Logger.With(log.KeyModule, string(id))
}

// kernelStepPrefix starts the step name of every start-timeout extension the
// kernel makes for its own phases and Run steps, so a recorder (a test, a
// log) tells them from the steps modules name through Deps.ExtendStart.
const kernelStepPrefix = "kernel: "

// coreOwner is the owner id of ExtendStart calls the kernel makes for core's
// own steps (storage's open and checkpoint): no module hook runs under it.
const coreOwner module.ID = "core"

// extendStart is module id's Deps.ExtendStart. It does two things with
// sdnotify.StartupStepBudget (HEAD's semantics: the deadline moves to at least
// that far from now, never closer). It extends the start window of id's hook
// Start if one is running, so the kernel's own core.lifecycle.start_timeout
// does not abandon a step that is making progress, and it asks the service
// manager for the same time over NOTIFY_SOCKET, but only while that is a
// start-up request: when the window was extended, or when the call comes
// before Run (during Register). After that, with no Start of id running (after
// READY, during stop, between hooks), EXTEND_TIMEOUT_USEC is not sent: in the
// deactivating state systemd would push TimeoutStopSec out, and after READY
// there is no start timeout left to extend. Config.ExtendStart replaces the
// systemd send in tests. A failed request is logged and never fails startup:
// under Type=simple there is no socket at all.
func (k *Kernel) extendStart(id module.ID) func(string) {
	return func(step string) {
		if !k.startWin.extend(id, sdnotify.StartupStepBudget) && k.ran.Load() {
			return
		}
		k.sendExtend(id, step)
	}
}

// sendExtend asks the service manager for sdnotify.StartupStepBudget more
// start time (Config.ExtendStart in tests); a failure is logged, never
// returned. extendStart decides when a module's request is a start-up one;
// the reset hook, which runs at Run step (2) before READY=1, calls it
// directly (reset.go).
func (k *Kernel) sendExtend(id module.ID, step string) {
	if send := k.cfg.ExtendStart; send != nil {
		send(step)
		return
	}
	if err := sdnotify.ExtendTimeout(sdnotify.StartupStepBudget); err != nil {
		l := k.log
		if l == nil { // P1 runs before logging is built
			l = slog.Default()
		}
		l.Warn("kernel: systemd start-timeout extension failed", "module", id, "step", step, "err", err)
	}
}

// listenHTTP is Config.Listen's default, httpapi.Listen.
func listenHTTP(o httpapi.ListenOptions, h http.Handler, l *slog.Logger) (Server, error) {
	ln, err := httpapi.Listen(o, h, l)
	if err != nil {
		return nil, err
	}
	return ln, nil
}

// closeCore closes what boot built, in reverse: the metrics Provider, the
// store, then logging last (05-logging §4 step 4). It runs once, after the
// shutdown budget if need be (06 §6.5.2: storage, and so everything after
// it, closes regardless), with at least lateStopFloor to finish. Before the
// store closes it waits, within that floor, for the hook Stops still
// running in the background (awaitLateStops); without a store there is
// nothing for them to lose, so it does not wait. The swap lock is released
// last, deferred so a panic while closing still releases it: an offline
// swap may move the store only once nothing here can touch it.
func (k *Kernel) closeCore(ctx context.Context, deadline time.Time) error {
	k.closeOnce.Do(func() {
		defer func() {
			if k.swapLock != nil {
				if err := k.swapLock.Close(); err != nil {
					k.closeErr = errors.Join(k.closeErr, fmt.Errorf("kernel: release the swap lock: %w", err))
				}
			}
		}()
		cctx, cancel := context.WithDeadline(context.WithoutCancel(ctx), atLeastFloor(deadline))
		defer cancel()
		var errs []error
		// The account resolver refuses first: a sign-in that starts from here
		// is refused, not resolved against stores that are closing.
		k.unbindAccountResolver()
		// The health checks and heartbeat probe the store: they stop while it
		// is open (a no-op when Run did not start them).
		k.stopHealth()
		// Whatever Run (or coretest) started stops first, scheduler before
		// executor before the audit writer (06 §6.5.2), while storage is open;
		// a no-op for a boot that started none, or when Run's stop order
		// already did.
		if k.perimeterStop != nil {
			k.perimeterStop()
		}
		if err := k.stopCoreServices(cctx, atLeastFloor(deadline)); err != nil {
			errs = append(errs, err)
		}
		// The events bus drains after the executor and before the journal and
		// the store its handlers read; a no-op when Run's stop already did.
		if err := k.closeEvents(cctx, deadline); err != nil {
			errs = append(errs, err)
		}
		// The integrations services and the index engine, after the executor
		// and the bus that call them and while the store is open.
		if err := k.closeIntegrations(cctx); err != nil {
			errs = append(errs, err)
		}
		if k.provider != nil {
			if err := k.provider.Shutdown(cctx); err != nil {
				errs = append(errs, fmt.Errorf("kernel: metrics shutdown: %w", err))
			}
		}
		if k.store != nil {
			k.awaitLateStops(cctx)
		}
		// The journal component's last anchor reads the store.
		if err := k.closeIdentity(cctx); err != nil {
			errs = append(errs, err)
		}
		// The journal tap writes into the store: its last batch goes before
		// the store closes.
		if err := k.stopJournalTap(cctx); err != nil {
			errs = append(errs, err)
		}
		if err := k.closeStorage(deadline); err != nil {
			errs = append(errs, err)
		}
		if err := k.closeDiagnostics(); err != nil {
			errs = append(errs, fmt.Errorf("kernel: diagnostics close: %w", err))
		}
		// No deadline: the defaults-only store has no subscriber to drain, so
		// this returns at once, and an expired budget must not turn that into
		// "subscribers still running".
		if err := k.coreCfg.close(context.WithoutCancel(ctx)); err != nil {
			errs = append(errs, fmt.Errorf("kernel: core config close: %w", err))
		}
		// The layered store, which the core config above
		// shares: closed once, here, after storage (its DB layer is read-only after
		// P4d and nothing writes through it once the services stopped).
		if err := k.cfgBoot.close(context.WithoutCancel(ctx)); err != nil {
			errs = append(errs, fmt.Errorf("kernel: config close: %w", err))
		}
		if k.logging != nil {
			if err := k.logging.Close(cctx); err != nil {
				errs = append(errs, fmt.Errorf("kernel: logging close: %w", err))
			}
		}
		if err := k.closeLogFile(); err != nil {
			errs = append(errs, fmt.Errorf("kernel: log file close: %w", err))
		}
		k.closeErr = errors.Join(errs...)
	})
	return k.closeErr
}

// buildStores is P4c (06 §6.5.1): what is built over the store once P4b has
// migrated it. The health registry with core.storage and core.secrets comes
// first, so the executor's Ready wait has the registry it reads (F2-10); then
// the native task stores (tasks.go). Neither starts a goroutine or writes.
func (k *Kernel) buildStores(ctx context.Context) error {
	reg, rep, err := buildHealth(k.store.db.Admin(), k.healthOptions())
	if err != nil {
		return err
	}
	k.healthReg, k.reporters = reg, rep
	// The startup table built before P0 reports on the registry from here.
	if err := k.startup.attach(ctx, reg); err != nil {
		return err
	}
	if err := k.registerCoreStoreHealth(ctx); err != nil {
		return err
	}
	return k.buildTaskStores(ctx)
}

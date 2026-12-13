// file: core/kernel/health_wire.go
// guid: 9211d583-47f8-4f4a-965d-e2c35efe0e84

package kernel

import (
	"context"
	"fmt"
	"time"

	"github.com/falkcorp/mediacore/health"
	"github.com/falkcorp/mediacore/health/sysinfo"
	"github.com/falkcorp/mediacore/httpapi"
	"github.com/falkcorp/mediacore/internal/healthhttp"
)

// The health boot wiring (F8-04a; TODO-F8-03-BOOT-WIRING): what F8-03 built
// dark, called from the boot and the stop order.
//
//   - P4c builds the registry with health.NewRegistryWith over core.health.*
//     (healthOptions), so check_interval, check_timeout and live_stall reload
//     on the next tick.
//   - P5 attaches the health, diagnostics and shutdown series once the
//     metrics Provider exists (attachHealthMetrics), and mounts /livez and
//     /readyz (Public infra routes) and, with core identity, the
//     /api/core/v1/health, /system/* and /diagnostics* routes
//     (mountHealthRoutes).
//   - P7 points the registry's status publisher at the bus once the catalog
//     froze (core.system.status.v1, declared in coreTopics).
//   - Run step (3a) starts the component checks and the heartbeat that
//     carries the systemd watchdog ping (startHealth); the stop order's first
//     step flips readiness and sends STOPPING=1 through the same supervisor
//     (beginHealthShutdown), before the listener drains; closeCore stops the
//     loops while the store is still open.

// healthOptions are the App registry's options: core.health.* from the config
// boot, read on every use, and the kernel's health log. Without a config boot
// the timings are the keys' defaults.
func (k *Kernel) healthOptions() health.Options {
	o := health.Options{Log: k.coreLog("health")}
	if k.cfgBoot == nil {
		return o
	}
	if h, ok := handleOf[healthSettings](k.cfgBoot.handles); ok {
		o.Timings = func() health.Timings {
			s := h.Get()
			return health.Timings{CheckInterval: s.CheckInterval.Std(), CheckTimeout: s.CheckTimeout.Std(), LiveStall: s.LiveStall.Std()}
		}
	}
	return o
}

// attachHealthMetrics registers the health series on the App's Provider
// (05-health §5H.8) and gives them to the registry P4c built. A boot with no
// registry (Describe) registers none.
func (k *Kernel) attachHealthMetrics() error {
	if k.healthReg == nil || k.provider == nil {
		return nil
	}
	m, err := health.NewMetrics(k.provider)
	if err != nil {
		return fmt.Errorf("kernel: health metrics: %w", err)
	}
	if err := k.healthReg.AttachMetrics(m); err != nil {
		return fmt.Errorf("kernel: health metrics: %w", err)
	}
	k.healthMx = m
	return nil
}

// mountHealthProbes registers /livez and /readyz on the router as exact Public
// infra patterns (healthhttp.RegisterProbes): the router answers them before
// any module handler, and their first segments are in its NonSPA set, so the
// SPA fallback never serves index.html for them. Describe, which has no
// registry, mounts them over an empty one so its route list is the boot's.
func (k *Kernel) mountHealthProbes() {
	if k.router == nil {
		return
	}
	reg := k.healthReg
	if reg == nil {
		reg = health.NewRegistry()
	}
	healthhttp.RegisterProbes(k.router, reg)
}

// mountHealthRoutes registers the authenticated health routes on core's group:
// GET /health (the full snapshot), GET /system/info, GET /system/status, and
// the diagnostics start and download (05-health §5H.3.3). Only a boot with
// core identity mounts them: the router refuses a non-Public route without
// the auth service. withDiagnostics (the real boot; Describe passes false and
// opens nothing) gives the diagnostics routes their collaborators: the bundle
// directory, the live retention, the executor's start of the native
// core.diagnostics.export and the run store (healthDiagnosticsDeps). Without
// them those two routes answer 503 after their permission and guards.
func (k *Kernel) mountHealthRoutes(g *httpapi.Group, withDiagnostics bool) error {
	d := healthhttp.Deps{
		Info:     func(ctx context.Context) (sysinfo.Info, error) { return sysinfo.Collect(ctx, nil), nil },
		Audit:    k.audit,
		Redactor: k.redactor,
		Roots:    k.diagnosticsRoots(),
		App:      k.cfg.AppID,
		Version:  k.cfg.Version,
		Log:      k.coreLog("healthhttp"),
	}
	// A nil *health.Registry in the interface would be a non-nil Registry the
	// routes call; leave the field nil instead, which answers 503.
	if k.healthReg != nil {
		d.Health = k.healthReg
	}
	if withDiagnostics {
		if err := k.healthDiagnosticsDeps(&d); err != nil {
			return err
		}
	}
	healthhttp.Register(g, d)
	return nil
}

// healthSupervisor is the supervisor the heartbeat and the stop's first step
// signal through: READY, STATUS and STOPPING go to the kernel's notifier (the
// one Run already reports to, which tests replace), and the watchdog ping and
// the stop extension go to systemd only when that notifier is the default
// one, so a test's notifier never meets the real socket.
func (k *Kernel) healthSupervisor() *health.Supervisor {
	n := supervisorNotifier{k: k}
	if _, ok := k.notifier.(systemdNotifier); ok {
		n.sd = health.SystemdNotifier()
	}
	return health.NewSupervisor(k.coreLog("health"), n)
}

// supervisorNotifier is health.Notifier over the kernel's notifier and, for
// the parts it lacks, systemd's (nil: none).
type supervisorNotifier struct {
	k  *Kernel
	sd health.Notifier
}

func (n supervisorNotifier) Ready() error            { return n.k.notifier.Ready() }
func (n supervisorNotifier) Status(msg string) error { return n.k.notifier.Status(msg) }
func (n supervisorNotifier) Stopping() error         { return n.k.notifier.Stopping() }

func (n supervisorNotifier) Extend(d time.Duration) error {
	if n.sd == nil {
		return nil
	}
	return n.sd.Extend(d)
}

func (n supervisorNotifier) Watchdog() error {
	if n.sd == nil {
		return nil
	}
	return n.sd.Watchdog()
}

func (n supervisorNotifier) WatchdogInterval() time.Duration {
	if n.sd == nil {
		return 0
	}
	return n.sd.WatchdogInterval()
}

func (n supervisorNotifier) Active() bool { return n.sd != nil && n.sd.Active() }

// startHealth is Run step (3a): the kernel-owned core components
// (registerKernelComponents), then the registry's component checks and the
// heartbeat (/livez's liveness and the watchdog ping), until stopHealth. A
// boot with no registry starts nothing. A component that cannot be
// registered is logged and left out: health never fails a serving boot.
func (k *Kernel) startHealth(ctx context.Context) {
	if k.healthReg == nil {
		return
	}
	if err := k.registerKernelComponents(); err != nil {
		k.coreLog("health").ErrorContext(ctx, "kernel: health: a core component was not registered", "err", err)
	}
	k.healthSup = k.healthSupervisor()
	stop := startHealthLoops(ctx, k.healthReg, k.healthSup)
	k.healthMu.Lock()
	k.healthStop = stop
	k.healthMu.Unlock()
}

// stopHealth stops what startHealth started, once; a no-op otherwise.
func (k *Kernel) stopHealth() {
	k.healthMu.Lock()
	stop := k.healthStop
	k.healthStop = nil
	k.healthMu.Unlock()
	if stop != nil {
		stop()
	}
}

// beginStopping is the stop order's first step (05-health §5H.4): readiness
// flips to core.kernel:stopping, the status topic publishes ready:false once,
// and the service manager gets STOPPING=1. Without a registry it is the
// notifier's STOPPING=1 alone.
func (k *Kernel) beginStopping(ctx context.Context) {
	if k.healthReg == nil {
		k.signal(ctx, "stopping", k.notifier.Stopping())
		return
	}
	sup := k.healthSup
	if sup == nil {
		sup = k.healthSupervisor()
	}
	beginHealthShutdown(k.healthReg, sup)
}

// mountMetricsRoute mounts the App Provider's Prometheus handler at
// core.metrics.path (default /metrics) with core:metrics.read and registers
// <namespace>_build_info (metrics_mount.go, 05-metrics §6). Only a boot with
// core identity mounts it: the route needs a principal, and the router
// refuses a non-Public route without the auth service.
func (k *Kernel) mountMetricsRoute() error {
	if k.router == nil || k.provider == nil {
		return nil
	}
	var path string
	if k.cfgBoot != nil {
		if h, ok := handleOf[metricsSettings](k.cfgBoot.handles); ok {
			path = h.Get().Path
		}
	}
	return mountMetrics(k.router, k.provider, path, k.cfg.Version, k.coreLog("metrics"))
}

// eventsDropBurst is how many events may be dropped between two checks before
// core.events reports Degraded (05-health §5H.3.1, "a burst of drops"): one
// slow subscriber losing a handful under load is the bus doing its job.
const eventsDropBurst = 100

// registerKernelComponents registers the core components only the kernel owns
// (registerCoreComponents): core.tasks and core.scheduler when the start rule
// built the executor, core.events when the App has a bus, and core.updater
// when the boot built the updater (updater.go). core.metrics has no failure
// source in this build, so it stays out. It runs once, at Run step (3a), before the checks start.
func (k *Kernel) registerKernelComponents() error {
	_, err := registerCoreComponents(k.healthReg, k.kernelComponentSources())
	return err
}

// kernelComponentSources are registerKernelComponents' probes over the
// services this boot built.
func (k *Kernel) kernelComponentSources() coreComponentSources {
	var src coreComponentSources
	if kt := k.tasks; kt != nil && kt.exec != nil {
		src.Tasks = tasksProbe(kt.healthState)
		src.Scheduler = kt.schedulerProbe
	}
	if k.events != nil && k.events.bus != nil {
		src.Events = eventsProbe(k.events.bus.Dropped, eventsDropBurst)
	}
	src.Updater = updaterHealthSource(k.updater)
	return src
}

// healthState is core.tasks' reading of the executor. Running is "built and
// not stopped": the checks start at Run step (3a), one step before startTasks
// starts the executor, and a component that reads Down for that one step
// would publish a status change on every boot. Paused is the operator pause
// marker. The executor does not expose its per-module zombie counts, so the
// zombie_cap token is not raised here (a run deferred by the cap carries
// zombie_cap as its own gate reason).
func (kt *kernelTasks) healthState(ctx context.Context) tasksState {
	kt.mu.Lock()
	running := kt.exec != nil && !kt.stopped
	kt.mu.Unlock()
	st := tasksState{Running: running}
	if running {
		if _, paused, err := kt.exec.PauseState(ctx); err == nil {
			st.Paused = paused
		}
	}
	return st
}

// reasonSchedulerStopped is core.scheduler's Down reason: the scheduler's
// goroutine returned while the tasks were not being stopped.
const reasonSchedulerStopped = "scheduler_stopped"

// schedulerProbe is core.scheduler's probe: Down once the scheduler's
// goroutine has returned before a stop asked it to (it logged why), Up
// otherwise, including the one step before startTasks starts it.
func (kt *kernelTasks) schedulerProbe(context.Context) health.Result {
	kt.mu.Lock()
	end, stopped := kt.schedEnd, kt.stopped
	kt.mu.Unlock()
	if end != nil && !stopped {
		select {
		case <-end:
			return health.Result{Status: health.StatusDown, Reason: reasonSchedulerStopped}
		default:
		}
	}
	return health.Result{Status: health.StatusUp}
}

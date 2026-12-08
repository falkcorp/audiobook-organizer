// file: core/kernel/health_wire.go
// version: 1.0.0
// guid: 9211d583-47f8-4f4a-965d-e2c35efe0e84
// last-edited: 2026-12-08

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
// the auth service. The diagnostics collaborators (Runs, Enqueuer, the bundle
// root) arrive with the native core.diagnostics.export body; until then those
// two routes answer 503 after their permission and guards, and the interim
// export the app supplies stays its own surface.
func (k *Kernel) mountHealthRoutes(g *httpapi.Group) {
	d := healthhttp.Deps{
		Info:     func(ctx context.Context) (sysinfo.Info, error) { return sysinfo.Collect(ctx, nil), nil },
		Audit:    k.audit,
		Redactor: k.redactor,
		App:      k.cfg.AppID,
		Version:  k.cfg.Version,
		Log:      k.coreLog("healthhttp"),
	}
	// A nil *health.Registry in the interface would be a non-nil Registry the
	// routes call; leave the field nil instead, which answers 503.
	if k.healthReg != nil {
		d.Health = k.healthReg
	}
	healthhttp.Register(g, d)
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

// startHealth is Run step (3a): the registry's component checks and the
// heartbeat (/livez's liveness and the watchdog ping), until stopHealth. A
// boot with no registry starts nothing.
func (k *Kernel) startHealth(ctx context.Context) {
	if k.healthReg == nil {
		return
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

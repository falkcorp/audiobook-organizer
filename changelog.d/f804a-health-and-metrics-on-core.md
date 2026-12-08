### Changed

- Core health is wired into the boot (F8-04a). The kernel builds the health
  registry with its options and metrics, mounts `/livez` and `/readyz`
  (Public) and the `/api/core/v1/health`, `/system/*` and `/diagnostics*`
  routes, starts the checks and the heartbeat after the workers, publishes
  status changes on the events bus, and turns `/readyz` to 503
  `core.kernel:stopping` (with `STOPPING=1` to systemd) before the listener
  drains. Storage close now waits for open leases only within the shutdown
  budget.
- `/metrics` is served by the kernel's mount over the same Provider, with no
  series renamed, plus `<namespace>_build_info`. It now requires
  `core:metrics.read`: a credential without that scope gets 403 (the gin route
  accepted any credential, and none with auth off). The Prometheus scrape key
  must hold `core:metrics.read` before this deploys.
- `module.Registrar.Backup` declares a module's artifacts outside storage
  (`backup.Artifact`, checked by the new `backup.CheckArtifact`; names are
  `<ID>.<name>` and the owner is the module's). Every archive core backup
  writes captures the enabled modules' artifacts. Books declares none yet.

### Removed

- The gin `GET /metrics` route and `Server.MetricsHandler`.

### Changed

- Core health is wired into the boot (F8-04a). The kernel builds the health
  registry with its options and metrics, mounts `/livez` and `/readyz`
  (Public) and the `/api/core/v1/health`, `/system/*` and `/diagnostics*`
  routes, starts the checks and the heartbeat after the workers, publishes
  status changes on the events bus, and turns `/readyz` to 503
  `core.kernel:stopping` (with `STOPPING=1` to systemd) before the listener
  drains. Storage close now waits for open leases only within the shutdown
  budget.
- `/health` keeps its shape (`status`, `ready`, `memdb_ready`, `warmup_ms`,
  `degraded`) and is now read from the core health registry: `status` is
  `degraded` when the storage engine stops answering, and `ready` also waits
  for startup to finish and turns false as soon as shutdown begins. The Basic
  sign-in gate now exempts `/health` as well as its two aliases.
- The kernel registers its own health components at startup: `core.tasks`
  (down once the executor stops, degraded while paused), `core.scheduler` and
  `core.events` (degraded on a burst of dropped events).
- `/metrics` is served by the kernel's mount over the same Provider, with no
  series renamed, plus `<namespace>_build_info`. It now requires
  `core:metrics.read`: a credential without that scope gets 403 (the gin route
  accepted any credential, and none with auth off).
- `module.Registrar.Backup` declares a module's artifacts outside storage
  (`backup.Artifact`, checked by the new `backup.CheckArtifact`; names are
  `<ID>.<name>` and the owner is the module's). Every archive core backup
  writes captures the enabled modules' artifacts. Books declares none yet.

### Deprecated

- `GET /api/health` and `GET /api/v1/health` are deprecated aliases of
  `/health`, kept until R3: they answer exactly what `/health` answers (no
  redirect) and stay exempt from the Basic sign-in gate, and each logs a
  warning naming the path, once per caller (address and user agent), so the
  remaining callers can be found and moved to `/health`. Every in-repo
  caller, the web app included, already uses `/health`.

### Removed

- The gin `GET /metrics` route and `Server.MetricsHandler`.

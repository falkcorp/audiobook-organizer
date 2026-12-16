### Changed

#### The service registry is replaced by explicit construction (R3-05)

- `internal/serviceregistry` (the name-keyed service container NewServer
  built its ~30 services through) is deleted. `buildServices`
  (`internal/server/services.go`) constructs them in one explicit sequence,
  in the order the container resolved; `services.postInit` wires them to each
  other; a small `serviceLifecycle` starts the ops registry, the iTunes
  service and the activity writer in that order and stops those plus the dedup
  engine and the metafetch plugin in reverse. `TestServices_LifecycleOrder`
  pins all three orders to the container's recorded resolution.
- Every package's `ServiceDefs()` and container-shaped `PostInit(ctx, c)` is
  gone: `dedup.Engine.PostInit` takes the vector ANN store,
  `metafetch.Service.Wire` takes a `metafetch.Deps`, the dedup plugin has
  `NewForServer` and `RegisterScoreHook`, `activity.OpenStore` opens the
  activity store, `audiobooks.NewOrganizeService` replaces the organize def,
  and `config.GetConfig(c)` is deleted. `opsregistry.NewService` returns the
  `*Registry` (the `RegistryWrapper` that adapted it to the container's
  Starter/Stopper is gone).
- The startup table's `container.Start` row is now `services.Start`, and a
  stop that abandons the services' step reports `services`.

### Fixed

#### Cache-stats snapshotter no longer holds a typed-nil store

- Without a database path the metrics store was a typed-nil
  `*PebbleMetricsStore` boxed in `Server.metricsStore`, which passed the
  snapshotter's nil check and would have dereferenced nil on its first tick.
  `adoptServices` now leaves the interface nil.

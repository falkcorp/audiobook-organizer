<!-- file: docs/plans/2026-12-retire-head-job-system.md -->
<!-- guid: 8eab5746-fb10-4ebd-9d3a-6b957f3f0360 -->

# Retire HEAD's job system: plan

**Status:** done 2026-12-29 in 12 steps; what is left is the `HEAD-RUN-SHELLS` TODO (tests that
still drive job bodies through run shells). Q3 needed no new boot check: books' upgrade
floor already refuses a store older than the v0.233.0 cutover, so step 12 changes no store
level.

Approved 2026-12-27 with the recommended answers (issue #5933). PRs 1 and 2
are #5968, PR 3 is #5973, PR 4 is #5974, 5b is #5975, 5c-5i (all maintenance groups) are #5976,
the registry's typed half (part of PR 11) is #5977, and 5a (all 46 server jobs) is #5979,
5j is #5980, and 5k is the one that adds this line (`maintenance.ExecutionPolicy` now holds core's resume
policy; the dispatcher still starts a job through `EnqueueOp`, which is PR 9's). 5k moved
`internal/repairs` off `opswriter` and deleted all of that package but the fence the registry
uses. `repairs.RunPlan`, `RunApply` and the scan stand-down lease under them have no
production caller left; about 30 test files drive fixers through them, so they go in PR 11
once those tests use the native kinds. In 5a and 5c-5i the definitions and their run shells moved to
`*_head_test.go` files, as groups 1, 2, 4, 6 and 7 already had, because their tests drive
the shared bodies through them; PR 11 needs those tests on the native kinds first. 5b removed
`internal/scheduler`: its one kind is `internal/books/metaupgrade`, and the
identification gate is in `internal/server`. Task: [post-r4/TASK-06](../agent-tasks/post-r4/TASK-06-retire-head-job-system.md),
HANDOFF row 24. Measured on `main` at `b6c833481` (2026-12-23).

This plan **replaces steps 3 and 4 of the
[plugin SDK retirement plan](2026-12-plugin-sdk-retirement.md)** and keeps its steps 1
and 2 (see "Order with other work"). It also replaces steps 4b, 4c and 9 of
[`platform-core/F5-18-steps-4-9-plan.md`](platform-core/F5-18-steps-4-9-plan.md), which
were never finished after the flip merged.

## What HEAD's job system does today, in short

1. **Nothing runs on it.** `tasksFlipOn()` returns `true` (`internal/books/tasks_flip.go:37`).
   `Registry.Start` returns at once, and HEAD's `TaskScheduler` is built but never
   started. Every run is core's.
2. **Two pieces still run in production.** The first is the `EnqueueOp` forwarder
   (`internal/operations/registry/tasks_on_core.go`, `internal/books/tasks_on_core.go`).
   About 42 live call sites start core runs through it. The second is the HEAD
   `OperationDef` literals: **72 native kinds build their `tasks.Common`** (title,
   permissions, resume, priority, timeouts, dedupe, concurrency key, `NotWhile`,
   readiness) **from a HEAD def at boot**, through `t7Common`, `t6g3Common` and
   `t6g5Common`. The defs' `Run` funcs (the "v2 shells") never run.
3. **Several HEAD helpers are still called by live bodies.** These are
   `registry.RunItems` (a bounded worker pool, also used outside any run),
   `TouchLiveness`, `ReporterSetResult`, `ScanStandDownCheckpoint`, the `Reporter`
   interface, `walkresume`, `runcap`, `opmode` and `childop`.
4. **`pkg/ops` is mostly a vocabulary.** 189 of its 203 production importers outside
   `pkg/ops` use only `ops.Resource` and the `ops.Res*` constants. The books writer gate
   turns these into core `entity.Ref`s (`internal/books/writer/gate.go:105`). The rest of
   `pkg/ops`, "the v3 authoring SDK", is used only by the registry, `opswriter`, the
   scheduler and three `internal/server` files.
5. **The read routes are already gone.** Under the flip, gin does not register any route
   in `routesDeletedAtTheTasksFlip` (`internal/server/legacy_manifest.go:174`), so they
   answer 404. That covers the v3 ops API, the v2 operations records, op-defs, pause and
   resume, `/tasks*`, the maintenance window's run and status, and `/system/logs`. The SPA
   reads core's `/api/core/v1/tasks` through `web/src/services/coreTasks.ts`. The handlers
   are still compiled.

## Where the brief is out of date

- **Read routes.** The brief says `internal/scheduler` is kept "for the Scheduled tasks
  page and window-status read routes". Those routes are not mounted under the flip, so
  that reason no longer holds. The comment in `startScheduler`
  (`internal/server/server_lifecycle.go:713`) and the `Scheduler` interfaces kept
  "unused" in `internal/server/handlers/operations/interfaces.go:91` are stale for the
  same reason.
- **Row 18i.** The brief says 18i retires HEAD's `opv2:`/`opv3:` store families and
  `ReconcileOpsV3WithV2`. It does not. 18i converted the side-record families
  (`taskresult:`, `taskstate:`, `tasksummary:` and their `op*` twins). On production the
  `opv2:` keys are already gone, because M4 moved them into core (18a census), but the
  code is still there: `RunBootRepairs` still calls `ReconcileOpsV3WithV2` on every open
  (`internal/books/store/pebble_store_open.go:588`). No row owns removing that code.
  This plan adds one as PR 12 (owner question Q3).
- **Counts.** The brief's counts were taken at `4cfeb20`. At `b6c833481`:
  - registry: 115 production importers (brief: 118);
  - `pkg/ops`: 203 outside the package (brief: 162). Most of these import only the
    resource names; see the inventory.
- **Plugins.** Only `internal/plugins/maintenance` still declares HEAD defs. The
  `acoustid`, `dedup`, `deluge` and `metafetch` defs went with the flip, and
  `internal/plugins/itunes` is deleted. Besides the maintenance plugin, the remaining
  defs are in `internal/server` and `internal/scheduler`. Production code holds 43
  `OperationDef{` literals in `internal/server` (28 files) and 27 in the maintenance
  plugin and `internal/scheduler` together.

## 1. Inventory

### How it was measured

- **Importers.** We counted importers with `git grep` on the quoted import path,
  splitting production files from `_test.go` files. We counted the symbols each
  importer uses by its import alias.
- **Deadcode probes (the compiler method the brief asks for).** These ran in a
  throwaway worktree with pinned `deadcode` v0.51.0 and the ratchet's filter. Each probe
  was diffed against the unchanged tree.
  - **Probe 1** made the flip unconditional. `Registry.Start` returns at once. The
    scheduler is never started. The non-flip boot-ops branch is gone.
    - Result: 105 more registry functions became unreachable. These include
      `runDispatcher`, `executeRun`, `safeRun`, the whole `dbReporter`, `resume*`,
      `runWatchdog`, `zombieSweep`, `persistRegisteredDefs` and `batchReloadOnStart`.
      Three `internal/metrics` op counters, `opswriter.NewFence`/`WithFence` and
      `enqueueBootOps` also became unreachable.
  - **Probe 2** went further. `EnqueueOp` always forwards, and the routes the flip
    deletes are not registered.
    - Result: `internal/server/handlers/opsv3` became unreachable (98 of 98 functions),
      plus 32 more registry functions: batching, the queued-param merge, dependency
      adapters, preview mode checks.
  - The registry still had 236 of 449 functions reachable after probe 2. They are
    accounted for below.
- **A limit of the static analysis.** RTA (rapid type analysis, which `deadcode` uses)
  counts every `func(ctx, json.RawMessage, Reporter) error` as reachable while any
  dynamic call of that signature is reachable. So the v2 `Run` funcs do not show as
  dead even after `safeRun` does. The probes prove the engine dead. They do not prove
  each shell dead.
  - What proves the shells dead at runtime: the only caller of `def.Run` is
    `worker.go:1441`, and it sits under `safeRun`, which probe 1 made unreachable.

### Package table

Production lines exclude tests. "Prod imp." and "test imp." count importing files outside
the package itself.

| Package | Prod lines | Prod imp. | Test imp. | Runs in production today | Reached only by tests or dead branches | Target |
|---|---:|---:|---:|---|---|---|
| `internal/operations/registry` | 14,802 | 115 | 239 | `EnqueueOp` → forward; def lookup and alias canonicalisation inside it; `RunItems` and its pause check; `TouchLiveness`, `ReporterSetResult`, `ReporterOpID`; `ScanStandDownCheckpoint` (in a native run only the ctx check fires); `IsRunning`, `Cancel` (purge preview), `Catalog` (scheduler registration) | dispatcher, workers, batch runner, chunk ledger, resume, watchdog, zombie sweep, deps scheduler, `dbReporter`, activity mirror, pause routes, scan stand-down leases (native runs use `rc.StandDown`), `HoldWriteSet` | delete (PR 11); live helpers move first (PR 10) |
| `internal/scheduler` | 5,317 | 9 | 6 | native T7 kinds (`kinds_t7.go`, `books_tasklists.go`, part of `extra_ops.go`), `IdentDirtySetNonEmpty`, `RegisterSchedules` at boot | `TaskScheduler`, its 38 `EnqueueOp` closures, the maintenance window checker, `v3_schedule.go`, run-now | native parts move to a books package; the rest is deleted (PR 4) |
| `pkg/ops` | 3,199 | 203 | 80 | `Resource` and the `Res*` constants (189 importers use nothing else); `Definition`/`Compile`/`KindAdapted` read by three `internal/server` files and the scheduler | the v3 SDK: `RC`, `ItemRC`, `BatchJob`, `Fixer`, `Writer`, `Snapshot`, … (only the registry and `opswriter` use them) | vocabulary → books package (PR 8); the SDK half is deleted (PR 11) |
| `pkg/ops/opstest` | 4,044 | 0 | 0 | nothing | its own tests only; four `internal/arch` entries and one `keyfamilies.go` row name it | delete (PR 2) |
| `pkg/plugin/sdk` | (aliases) | 57 | 167 | aliases used by `internal/plugins/maintenance` (48 files) and `dedup` (5) | `Plugin`, `Bus`, `DisableMode`, … (SDK plan inventory) | most uses go with the v2 shells (PR 5); the rest is SDK plan step 2, then deleted (PR 11) |
| `internal/operations` (root) | 455 | 44 | 30 | `ProgressReporter`, checkpoint helpers, `SelectionSpec`, `CoreRunStatus`, trigger source | `TriggerSourceFromContext` (registry only) | stays, as a books package; HEAD-only parts are trimmed in PR 11 |
| `internal/operations/state` | 559 | 25 | 23 | v2/v3 status vocabulary for the `opv2:`/`opv3:` store code and the opsv3 handlers | everything except the store code, after PR 2 | goes with the store code (PR 12) |
| `internal/operations/opswriter` | 1,941 | 10 | 13 | `internal/repairs` (the engine, kinds and writer) | registry batch hooks, opstest | `repairs` re-signed onto the books writer (PR 5), then deleted (PR 11) |
| `internal/operations/childop` | ~100 | 5 | 4 | dedup `run_all`, maintenance `optimize`, server maintenance deps | — | re-checked after PR 5; probably goes with the shells |
| `internal/operations/opmode` | ~60 | 21 | 44 | mode-key parsing in the def files | — | goes with the shells (PR 5) or moves with the vocabulary |
| `internal/operations/runcap` | ~150 | 9 | 9 | native dedup and maintenance kinds | — | stays; moves under books in PR 10 |
| `internal/operations/freshness` | ~80 | 0 | 0 | nothing | nothing | delete (PR 2) |
| `internal/walkresume` | 238 | 11 | 11 | g2 maintenance kinds, `remux`, `externalids`, server wrappers | — | onto core checkpoints, or moved under books (PR 10) |
| `internal/opsmetrics` | 509 | 8 | 5 | only `Retire()` from `books.init` (it keeps HEAD's recorder off the metric families core owns) | everything else | delete in PR 11, together with the `Retire` call |
| `internal/maintenance` (root) | 622 | 37 | 50 | job types used by `maintenance/jobs` | the dispatcher's HEAD path | re-checked after PR 5 |
| `internal/server/handlers/opsv3` | 2,961 | 1 | — | nothing (unmounted under the flip) | all of it (probe 2) | delete (PR 3) |

## 2. The forwarder: which calls still go through it

There are 91 production `EnqueueOp(` call sites outside the registry, excluding mocks.
Interface wrappers (`OpEnqueuer`, `OperationsRegistry`, `opEnqueuer` fields) hide some
callers from grep. PR 1 re-counts them with the LSP's `findReferences` on
`Registry.EnqueueOp` and on every interface that declares it.

| Group | Sites | Live? | Notes |
|---|---:|---|---|
| `internal/scheduler` (`tasks.go` ×38, `v3_schedule.go`, `maintenance.go`) | 40 | dead | the scheduler never starts; run-now routes are unmounted |
| HEAD routes deleted at the flip (`operations_v2.go` ×2, `opsv3/runs.go`) | 3 | dead | unmounted |
| Boot (`enqueueBootOps`; the acoustid goroutine) | 2 | dead | the flip branch returns first; core's books schedules start them |
| `pkg/ops/opstest` | 2 | dead | no importers |
| Request handlers: dedup buttons ×7, duplicates, split book ×2, fingerprint rescan, metadata ×2, metadata cache ×2, candidate fetch ×2, bulk-apply preview, OpenLibrary ×2, reconcile ×2, entities, AI ×2, diagnostics AI, user merge, import organize, filesystem auto-scan, activity compact, repairs, maintenance dispatcher | ~33 | **live** | each forwards to the native kind with the request's principal |
| Background: organize `ScanEnqueuer` (`server.go:1389`), file watcher (`server_lifecycle.go:897`), apply/organize-when-scanned ×2, library AI parse, edit write-back, `dedup.EnqueueCheckBook` from search, purge (`wire_handlers.go:651`), maintenance deps (`server_maintenance_deps.go:571`), bulk-fetch chaining (`metadata_ops.go:976`) | ~10 | **live** | started as books' system actor |
| Inside a native run: `scanTitleRevertFixer.AfterApply`, `authorNamedSeriesFixer.AfterApply` | 2 | **live** | uses the forwarder, not `RC.Enqueue`, so the follow-on run has no parent, no cancel cascade, and the trigger "manual" |

**What every rewired caller must keep from `startOnCore`**
(`internal/books/tasks_on_core.go`):

- the `kindrename` mapping (`Resolve`, then `ForRun`, which supplies the kind and the
  `PlanRef`);
- the refusal of retired kinds;
- stripping the mode keys (`dry_run`, `dryRun`, `apply`) and turning them into the start
  mode;
- the route arm (`routeArmForDef`). Without it, a start is judged on the kind's `Start`
  requirement instead of the route's gate, and some buttons answer 403;
- `""` as the ID of a debounced start.

**What the forwarder already drops.** It never reads `EnqueueOptions`. `WithActor*`,
`WithOwnerApply`, `WithParent` and `WithPriority` from callers are ignored today. Two
examples are `metadata_ops.go:976` (`actor.options()`) and the repairs handler's
options. A rewired caller must not quietly bring them back or lose more. Its test pins
the actor that core records.

## 3. What core already replaces

| HEAD piece | Core replacement (exists today) | Gap |
|---|---|---|
| `EnqueueOp` from a request or background | `tasks.Client.Start` (the module's client) | none; books needs a small helper that does what `startOnCore` does, by kind |
| Enqueue from inside a run | `RC.Enqueue` (parent link, cancel cascade) | the two fixers' `AfterApply` must be passed the RC |
| Dispatcher, workers, resume, watchdog, zombie sweep | core executor (`TestResume_PolicyMatrix`, the restart guard tests) | none |
| `TaskScheduler`, maintenance window | core scheduler, books schedules (`internal/books/schedules.go`), `core.maintenance` window | none |
| HEAD batching and debounce (`Batchable`) | `tasks.Common.Debounce` | none; `dedup.check-book`'s comment still says "the registry coalesces" |
| `RunItems` inside a run | `tasks.RunItems(rc, par, items, …)` | none |
| `RunItems` outside a run (dedup engine ×4, catalog harvest, metadata enhanced ×2, embedding backfill ×2) | none in core, and none needed | a books-side bounded pool (it does not belong in core) |
| Scan stand-down | `RC.StandDown(key)` (native shells already use `t7NativeStandDown`) | `ScanStandDownCheckpoint` calls in shared bodies become `ctx` checks or a hold the env passes in |
| Operator pause (`registry.PauseOperations`) | none; the pause routes are unmounted, and the boot restore of the marker is in the dead `Start` body | HEAD's gate is inert. `RunItems` still checks it. Q5 |
| `Reporter` progress and result | `RC.Progress()`, `RC.SuccessSummary`, run `Result` | bodies shared with the v2 shells take an env; the shells go in PR 5 |
| Revert write-set gate (`HoldWriteSet`) | `books.operations.revert` runs on core with full-books Effects (`operation_revert_on_core.go`) | the HEAD gate is still wired (`wire_handlers.go:320`); PR 3 checks that the flip path never consults it, then removes it |

**No step needs `core/` to change.** Everything above uses `core/tasks`' public API. If a
batch finds otherwise, the addition must be app-neutral and pass `make -C core ci-gates`.

## 4. Read routes

- **What replaces them.** Core's `taskhttp` at `/api/core/v1/tasks` and core's
  `/api/core/v1/system/logs` already serve the SPA (`coreTasks.ts`, `api.ts`). The
  Scheduled tasks list and the window status come from core's schedules.
  `PUT /api/v1/maintenance-window/config` stays. It edits settings, and its handler does
  not touch the scheduler.
- **What is left to delete** (PR 3). These are the handlers behind every entry of
  `routesDeletedAtTheTasksFlip`:
  - `handlers/opsv3`;
  - the `OperationsV2Handler` methods for timeline, events, v2 get/cancel/retry/finish/
    record/trigger and op-defs;
  - the pause handlers;
  - `SchedulerHandler`'s list/run/update/window run/status;
  - `system.Handler.GetSystemLogs`;
  - then the list and `deletedAtTheTasksFlip` themselves.
- **Routes that stay and still read HEAD types.** These are `/operations/:id/result`,
  `/changes`, `/class-lists/:class`, `/undo/preflight`, `/revert`, `/restore`, `/stale`
  and `clear-stale`. The flip already re-pointed the first five at core runs
  (`operations.CoreRuns`). Each one's HEAD (`GetOperationV2`) fallback reads `opv2:`,
  which is empty on production. It goes with PR 12.
- **Audiobookshelf API.** Nothing in `internal/server/handlers/abs` imports the registry,
  the scheduler, `opsv3`, `handlers/operations` or `pkg/ops`. The frozen contract is not
  touched.

## 5. Order with other work

- **The SDK retirement plan.** Its step 3 points the SDK aliases at explicit
  `internal/operations/registry` imports "at legacy boundaries". This plan deletes that
  package, so step 3 would move about 160 files twice. Proposed merge:
  - keep SDK step 1 (freeze the import list; it becomes part of PR 1 here);
  - keep SDK step 2 (move `Progress`/`NewProgress`/`ProgressSink` and
    `PageBooks`/`BookStore` to books packages);
  - drop SDK step 3: deleting the v2 shells (PR 5) removes most of the SDK uses it would
    have moved;
  - run SDK step 4 (delete the shim and `sdkguard`) as part of PR 11.
  - The SDK plan's persistence checks stay. They are gob/JSON identity of params,
    checkpoint fields, operation IDs, kinds, priorities and resource strings across the
    change. They belong to PRs 5 and 8 here.
- **Row 18i** is done and is a prerequisite only for PR 12. The rest of this plan
  depends on 18i only in that no side-record family is read through HEAD code any more.
- **F5-18 steps 4b/4c/9** (`platform-core/F5-18-steps-4-9-plan.md`) are this plan's PRs
  5–11. Steps 5–8 of that plan are done (routes, SPA, metrics, journal tap), apart from
  deleting the dead handlers (PR 3).
- **Moving from the `falkcorp` org to `jdfalk`** (module path change). Don't wait for it,
  and don't overlap with it. The rename rewrites every import line, and every PR here
  edits import lines, so the two would conflict file by file. Pause this plan's PRs
  while the rename PR is open. Doing this plan first makes the rename smaller (Q4).
- **Other open rows.** 19e/19f (iTunes) and 26e touch `internal/plugins/maintenance`
  defs. Sequence PR 5's maintenance groups after whichever of them is in flight, and
  rebase rather than merge.

## 6. The PRs

Each PR builds commit by commit (`check-commits-build`), runs the touched packages'
tests, `internal/arch/...` and `make lint-deadcode-ratchet`, and regenerates the baseline
only with the generator. A PR that changes no behaviour says so in its body.

| # | PR | Model | Size | Depends on | Guards it trips | Pinned before it moves |
|---|---|---|---|---|---|---|
| 1 | **Guards and freezes, no behaviour change.** See "Guards to add" below: shrink-only importer allowlists, an `EnqueueOp` site ratchet, the native `Common` golden, and the schedule parity HEAD-side golden. Includes SDK plan step 1. | Opus | M | — | `internal/arch` (new tests), `sdkguard` stays | — (this PR adds the pins) |
| 2 | **Delete what has no importers:** `pkg/ops/opstest`, `internal/operations/freshness`; their `internal/arch` entries (`opstest_guard_test.go`, the `layering_test.go` rows, `gate_sites_test.go`, `filtered_getter_callers_test.go`, `journal_direct_writers_test.go`) and the `opstest:` row in `internal/books/store/keyfamilies.go` (the claims test must stay green). | Haiku | S | 1 | `layerOf`, `internal/arch`, the key-family claims test | — |
| 3 | **Delete the handlers the flip unmounted:** see "Read routes" (`opsv3`, the v2 handlers, pause, the scheduler's run/list/window, `/system/logs`), `wireOpsV3Routes`, `routesDeletedAtTheTasksFlip` and `deletedAtTheTasksFlip`. Also remove the HEAD revert write gate wiring once the core revert path is shown never to consult it. Delete the tests that drive these routes on a non-flip server. | Sonnet | M | 1 | mocks (`.mockery.yaml`: `OperationsV2`, scheduler mocks), the legacy manifest check, deadcode | `TestRepairsRoutes_*`; `wire_operations_routes_test.go` re-pinned to the surviving routes; an e2e run (the e2e mocks use these routes) |
| 4 | **Stop building HEAD's scheduler.** Move the native parts of `internal/scheduler` to a books package: `kinds_t7.go`, `books_tasklists.go`, the native shell in `extra_ops.go`, and `IdentDirtySetNonEmpty`. Delete `TaskScheduler`, `tasks.go`, `v3_schedule.go`, `maintenance.go` (HEAD's window checker), `startScheduler`, `RegisterSchedules` and `Registry.Catalog`'s last caller. Switch the schedule parity oracle to the golden from PR 1. | Opus | L | 1, 3 | `test-schedparity` (oracle now against the golden), `TestScheduleParityTag_RunsWhereItBlocks`, `layerOf`, mocks, deadcode | `TestScheduleParity_AllDefinitions`, `TestCutover_NoCatchUpStorm`, `boot_schedules_test.go`, `TestT7SchedulerKinds_*` |
| 5 | **Inline HEAD def metadata into native kinds; delete the v2 shells**, one compiling commit per family (one PR per row below). Each `t7Common(head)`/`t6g3Common(def)`/`t6g5Common(def)` call becomes a literal `tasks.Common`, and the native-`Common` golden must not change by a byte. Then the def, its `Run`, its `RegisterOp` and its HEAD-only env builders go (`t7HeadEnv`, `t6g3HeadBase`, `t7HeadMetadataStandDown`, …). Rows: **5a** `internal/server` T7 defs, in three PRs by file group: (AI, metadata, apply) / (library, scan, organize, write-back) / (duplicates, entities, reconcile, OpenLibrary, the rest). **5b** `internal/scheduler`'s one def (now under books). **5c–5i** `internal/plugins/maintenance` g1…g7. **5j** `internal/maintenance/jobs` and the maintenance dispatcher's HEAD path. **5k** `internal/repairs`: re-sign `Fixer` without the v2 reporter, and move it off `opswriter` onto the books writer. `EnqueueOp` already forwards an unknown def ID (`registry.go`, the `lookupDef` miss branch), so a caller that still names a deleted def keeps working. | Sonnet (5a, 5k: Opus) | XL in total, each PR M | 1; 4 for 5b | deadcode, `sdkguard` (`-update`, importers shrink), mocks, `TestTasklint_Books` | the native-`Common` golden; `TestT7ServerKinds_MatchHEADDefs` and the 44 other HEAD-parity test files, re-pinned to the golden in the same commit as the def they read; `TestBootCrashMatrix_ABO`; `debounce_kinds_guard_test.go` |
| 6 | **SDK plan step 2** (helpers move). **Done:** `internal/operations/progressbar` and `internal/books/bookpage`. Was: `Progress`/`NewProgress`/`ProgressSink` and `PageBooks`/`BookStore` to books packages, on whatever native code still uses them after PR 5. Measure first. If nothing is left, skip this PR. | Sonnet | S–M | 5 | `sdkguard`, deadcode | the SDK plan's `Progress` zero-item and rounding tests; `PageBooks` cancellation and keepalive |
| 7 | **A books helper to start a kind.** **Done:** `internal/books/taskstart` (test client `taskstarttest`). It does what `startOnCore` does but takes a `tasks.Kind`: mode from the request, mode keys refused rather than stripped for new callers, route arm explicit, actor from the context. Also a recording `tasks.Client` test double for handler tests. | Opus | S | 1 | — | `TestStartOnCore_MapsTheDefAndTheMode` (reused for the helper) |
| 8 | **Done in one PR:** the names are `internal/books/bookres`; nothing else in `pkg/ops` had an importer left, so the package is deleted (part of 11c). Was: **Move the resource vocabulary out of `pkg/ops`** to a books package. **8a** adds the package with byte-identical string values and makes `pkg/ops.Resource` an alias (`type Resource = <books>.Resource`) with re-exported constants, so everything still compiles. **8b–8e** are codemods by directory: maintenance plugin; server; the dedup, acoustid, metafetch and deluge plugins; writer, repairs and the rest. **8f** removes the aliases. | 8a Sonnet, 8b–8f Haiku | M | 1 | deadcode, `internal/arch` allowlist shrink | `internal/maintenance/resources` `rowsPinned`; the writer gate's ref test; the SDK plan's persisted-resource-string fixtures |
| 9 | **Rewire the live `EnqueueOp` callers to core**, one family per PR, each shrinking the site ratchet. **9a (done)** the dedup and acoustid buttons, duplicates, split book, fingerprint rescan, `EnqueueCheckBook`. **9b (done)** metadata (handlers, cache, candidate fetch, bulk-apply preview, edit write-back, the bulk-fetch chaining, library AI parse). **9c (done)** library, with the boot code the flip made unreachable: organize `ScanEnqueuer`, file watcher, apply and organize when scanned, filesystem auto-scan, import organize, reconcile, OpenLibrary. **9d-1 (done)** entities, AI, diagnostics, user merge, activity compact, maintenance dispatcher, purge. **9d-2 (done)** repairs, with the old plan store (`SavePlan`/`LoadPlan`) and the owner grants. **9e (done)** maintenance deps and the two fixers' `AfterApply` move to `RC.Enqueue` (a real behaviour change: the follow-on gets a parent and the cancel cascade). | Sonnet (9e: Opus) | L in total | 7; 5 for the files both touch | the `EnqueueOp` ratchet, mocks, `enqueueSites` in `internal/arch` (hand-kept list) | per family, a handler test with the recording client that asserts kind, mode, params, route arm and actor; for 9e, a test that cancelling the fixer run cancels its follow-on |
| 10 | **(done) Re-home the helpers live bodies still use.** They went to `internal/taskkit`; `walkresume` stays, it imports nothing of the engine; the kept parts of `internal/operations` are settled in 11. `RunItems` becomes `tasks.RunItems` where an RC exists, and a books bounded pool elsewhere (CLAUDE.md "Concurrency": keep `Concurrency`). `TouchLiveness`, `ReporterSetResult` and `ReporterOpID` go with their last HEAD reporter. `ScanStandDownCheckpoint` becomes an env-supplied check. `walkresume` moves onto core named checkpoints, or under books if that changes stored state (stop and ask). `runcap` and the kept parts of `internal/operations` move under books. | Opus | M | 5, 9 | deadcode, `internal/arch` | the `runitems_concurrency_lint_test.go` rule ported to the new pool; the g2 kinds' resume tests; `TestResume_UnreadableZeroMarkerVoidsCheckpoints` |
| 11 | **Delete the engine.** **Done in one PR** (the three parts do not build apart: the SDK's definitions name the registry). The behavior tests keep their run shells through `internal/testutil/headops`. (Done early, before 5a: the registry's typed half, `v3_adapter.go`, `batch_runner.go`, `chunk_ledger.go`, `batch_hooks.go`, `finish.go`; nothing registered through it, and it kept the scan hold tied to production. Also done early, before 9d-2: the repairs engine, `repairs.RunPlan`/`RunApply`, with the fixer tests moved to `internal/testutil/repairrun`.) Split into three commits or PRs: **11a** `internal/operations/registry`, both forwarder files, `wireOpRegistry`, the `opRegistry` field and its `Shutdown` calls, `childop`/`opmode` remains, `opswriter`, `internal/opsmetrics` and the `Retire` call in `tasks_flip.go`, plus `tasksFlipOn` and every branch it guards. **11b** `pkg/plugin/sdk`, `tools/cmd/sdkguard` and `make sdkguard` (SDK plan step 4). **11c** the SDK half of `pkg/ops`, `internal/logger/mocks`, `.mockery.yaml` entries, `layerOf` rows, `tasklint_exempt.d/F5-18.txt`. | Opus (11b, 11c: Sonnet) | L | 2–10 | `tasks_flip_dark_test.go` (marker and predicate removed in the same commit), `layerOf`, `sdkguard` removal, mocks, deadcode baseline shrinks (the 69 registry entries leave), the ci workflow if `make sdkguard` is a required step (split that change out for owner review, per the SDK plan) | `TestBootCrashMatrix_ABO`, `firstboot_test.go`, `catchup_storm_test.go`, `TestKindRenameMap_UpToDate` (its inputs are already frozen) |
| 12 | **Retire HEAD's `opv2:`/`opv3:` store code** (new HANDOFF row; Q3): `ReconcileOpsV3WithV2`, the ops v2/v3 store files, `internal/operations/state`, the HEAD fallback reads in the run-id routes. The retired claims stay registered, so a Set is still refused. | Opus | M–L | 11 and the owner's answer to Q3 | key-family claims, `pebbleAPI` generator, store level only if a claim or migration changes (then leave unmerged and rehearse, per HANDOFF section 4) | an M4 cutover corpus case from the oldest supported version; `TestBootCrashMatrix_ABO` |

**Parallel work.** After PR 4, the PR 5 rows run in parallel: their file sets are
disjoint, at most four at once, rebased in the order listed. PR 8's codemods run beside
PR 5 only on directories PR 5 has finished. PR 9 families run in parallel once PR 7
lands, except where a file holds both a def and a caller (`apply_when_scanned_op.go`,
`library_ai_parse_op.go`, `metadata_ops.go`): there 5a goes first.

**Effort.** About 25 PRs. One builder would take roughly 10–14 working days. With four
workers on PR 5 and PR 9, it is about 6–8. **The tests are the largest single cost.**
There are 239 registry test importers against 115 production ones. 41 test files build a
HEAD registry (23 in `internal/server`, 14 in `internal/scheduler`) and 9 start its
engine. The registry's own tests are 92 files and 26k lines. 265 maintenance plugin
tests use `fakeReporter` or `sdk.Reporter`. Each PR ports a test that pins live behaviour
onto the native shell or the core helper, and deletes a test that pins only HEAD's
engine. Its PR body lists which it did, and why.

## 7. Risks, each with the test that pins it before the code moves

| Risk | What could break | Pin |
|---|---|---|
| **Restart and resume** (owner rule: every job survives a restart) | A native kind's `Resume` comes from the HEAD def's `ResumePolicy` through `t7Resume`/`t6g*Resume`; inlining could change it | native-`Common` golden (PR 1); core `TestResume_PolicyMatrix`, `TestResume_RestartGuardFailsCrashLoop`, `TestResume_RestartGuardSparesARunThatProgresses`; books `TestBootCrashMatrix_ABO` |
| **Held kinds** | `heldKinds(manifests)` and held first runs; a kind's `Ready` from `!NoWarmupWait` | golden (`Ready`, `NotWhile`); `TestClaim_HeldFirstRunStaysInterrupted_RetryFinishes`, `TestAbandonRefused_IsHeldWithItsIntentAndRetried` |
| **Debounced kinds** | `dedup.check-book` and the apply-when-scanned pair relied on HEAD batching before the flip, on `Debounce` now; a rewired caller that adds its own coalescing would double it | `debounce_kinds_guard_test.go`; core `TestDebounceArrival_*`, `TestDebounceFlush_*` |
| **Actor propagation** | callers' `WithActor*` options are already dropped; a rewire could change the actor of background starts from books' system actor to something else, or the reverse | per-family handler tests asserting `StartRequest`'s actor (PR 9); `TestDebounceArrival_OnlyTheModulesOwnSystemActorTakesSystemStart` |
| **Permissions on run-now and starts** | losing `routeArmForDef` judges a button on the kind's `Start` scope instead of the route's gate (403s, or a wider grant) | `TestRepairsRoutes_*`, `atoms_tasks_manage_test.go`, `atoms_system_manage_test.go`, `task_start_corequirements.go`'s table test; per-family route tests (PR 9) |
| **Run linkage** | the fixers' follow-on fetch has no parent and no cancel cascade today; moving it to `RC.Enqueue` changes cancel behaviour and can trip the start check HANDOFF row 14 hit | 9e's cancel-cascade test, plus a start-permission test for the follow-on |
| **Concurrency** | `RunItems` is sequential unless `Concurrency` is set; moving callers to a new pool or `tasks.RunItems` could change parallelism | `runitems_concurrency_lint_test.go` (ported), each call site's `Concurrency` carried literally |
| **Stored names** | moving `ops.Resource` or deleting defs could change a string that is stored (params, checkpoints, kinds, resource strings) | the SDK plan's persistence checks; `TestKindRenameMap_UpToDate`; 8a keeps byte-identical values |
| **The operator pause** | HEAD's pause is already inert (no routes, no boot restore), but `RunItems` still checks it; deleting it is safe only if nothing can set it | a test in PR 10 that nothing outside the registry calls `PauseOperations`/`SetPauseStore` (Q5) |
| **Hidden callers** | interface-typed enqueuers and method values escape grep | PR 1 counts with LSP `findReferences`; the importer allowlists fail on any new importer |

## 8. Guards to add (PR 1)

1. **Shrink-only importer allowlists** in `internal/arch` for:
   - `internal/operations/registry`;
   - `internal/scheduler`;
   - `pkg/plugin/sdk` (folds SDK plan step 1 in);
   - `pkg/ops`, split two ways: (a) files that use only `Resource`/`Res*`, (b) files that
     use anything else;
   - `internal/operations/opswriter`, `internal/walkresume`, `internal/opsmetrics`.

   Each list is a testdata file. The test fails when a file outside the list imports the
   package, or when a listed file no longer does. The second rule forces the list to
   shrink in the PR that frees the file. Lists are regenerated with a `-update` flag,
   never by hand.
2. **An `EnqueueOp` site ratchet:** count per file, shrink-only, counted through
   `go/types` (every call on a value whose method set's `EnqueueOp` is
   `(*registry.Registry).EnqueueOp` or an interface declaring it).
3. **A native `Common` golden:** for every kind in the task ledger, the boot-built
   `tasks.Common` (and the kind's `Effects` and `Schedule`) serialised to
   `internal/books/testdata/native_common.golden`. PR 5 must leave it byte-identical.
4. **A schedule parity freeze:** the HEAD side of `TestScheduleParity_AllDefinitions`
   (each kind's HEAD next-fire times over the oracle's clock) written to a golden, so
   PR 4 can delete HEAD's scheduler and the oracle checks core against the golden.
   Precedent: the kind-rename freeze of 2026-12-06 (F5-18 steps plan).
5. Keep `tasks_flip_dark_test.go` as it is until PR 11 removes the predicate and its
   marker in the same commit.

## 9. Owner decisions

**Q1. Does this plan replace steps 3 and 4 of the SDK retirement plan?** (Steps 1 and 2
stay.) *Recommended: yes.* Otherwise about 160 files move twice.

**Q2. Do `pkg/ops` and `pkg/plugin/sdk` need a deprecation release?** Both are public
`pkg/` paths. The SDK plan asks the same question for the SDK. One answer can cover both.
*Recommended: no.* The binary is the product. No external Go module is known to import
either package.

**Q3. Who removes HEAD's `opv2:`/`opv3:` store code, and from which version may an
install upgrade?** Row 18i did not cover it. On production the data is already gone, but
M4's cutover reads `opv2:` rows when an install upgrades from before the flip, so
deleting the readers also drops that upgrade path. *Recommended:* a new HANDOFF row (PR 12
here), after PR 11. Require v0.233.0 (the flip release) or later before upgrading past it,
and make the boot refuse an older store with a message rather than misreading it.

**Q4. Should this wait for the `falkcorp` → `jdfalk` module move?** *Recommended: no,
but don't overlap.* Pause this plan's PRs while the rename PR is open. Doing this first
removes about 13k lines of imports the rename would otherwise rewrite.

**Q5. Do you need an operator "pause all jobs" switch?** HEAD's pause was already lost
at the flip: the routes are unmounted and the boot restore is in dead code. Core has no
equivalent. *Recommended:* delete HEAD's inert gate in PR 10. If you want a pause, file it
as separate core work, not part of this removal.

**Q6. May the HEAD-parity oracles become frozen goldens?** These are the 45 test files
that compare native kinds with HEAD defs, and the schedule parity oracle. *Recommended:
yes*, with the same reasoning as the kind-rename freeze. Once HEAD is gone, a live
oracle can only be regenerated, which would hide drift.

**Q7. When should this start?** Row 24 is P3. *Recommended:* land PR 1 (guards) and
PR 2 (no-importer deletes) soon, because they are cheap and stop the surface growing.
Schedule PR 3 onward when no P1 or P2 row touches `internal/server` op files or
`internal/plugins/maintenance`.

## Appendix: re-measuring

From the repository root (Python 3, `deadcode` from `make deadcode-install`):

```sh
M=github.com/falkcorp/audiobook-organizer
for p in internal/operations/registry internal/scheduler pkg/ops pkg/plugin/sdk \
         internal/operations internal/operations/state internal/operations/opswriter \
         internal/walkresume internal/opsmetrics; do
  printf '%-32s prod=%s all=%s\n' "$p" \
    "$(git grep -lF "\"$M/$p\"" -- '*.go' ':!*_test.go' | grep -v "^$p/[^/]*$" | wc -l)" \
    "$(git grep -lF "\"$M/$p\"" -- '*.go' | grep -v "^$p/[^/]*$" | wc -l)"
done
rg -n '\.EnqueueOp\(' --type go -g '!*_test.go' -g '!*/mocks/*' \
   -g '!internal/operations/registry/*' | wc -l
rg -n '\b(t7Common|t6g3Common|t6g5Common)\(' --type go -g '!*_test.go' | grep -vc 'func '
```

For the deadcode probes, copy the tree to a throwaway worktree. There:

- make `Registry.Start` return at once;
- drop the non-flip branches in `startScheduler` and `startBackfills`;
- for probe 2, also make `EnqueueOp` forward right after `StartPrecondition`, and stop
  registering the routes in `routesDeletedAtTheTasksFlip`.

Then run `deadcode -filter '^(github\.com/falkcorp/audiobook-organizer|github\.com/falkcorp/mediacore/(internal|kernel))(/|$)' ./...`
in both trees and diff the outputs with line numbers stripped.

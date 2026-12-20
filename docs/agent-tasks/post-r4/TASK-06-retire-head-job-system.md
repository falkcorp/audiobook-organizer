<!-- file: docs/agent-tasks/post-r4/TASK-06-retire-head-job-system.md -->
<!-- guid: 2e55d3b4-a61e-40db-bf95-953f7571c203 -->

# TASK-06: plan the removal of HEAD's job system (the op registry and its neighbours)

**Model:** Opus · **Priority:** P3 (low) · **Effort:** plan M; the removal it plans is XL
**Topic:** `retire-head-job-system` · **Deliverable:** a plan document, no code

Start with the shared start block in [../finish-2026-12/README.md](../finish-2026-12/README.md),
then read [../HANDOFF.md](../HANDOFF.md) sections 1 to 5.

## Why this is a plan first

The removal touches hundreds of files (counts below), crosses core and books, and
overlaps the already-written [plugin SDK retirement plan](../../plans/2026-12-plugin-sdk-retirement.md)
(`pkg/plugin/sdk` is a type-alias facade over this registry). `CLAUDE.md` requires a
written plan, approved by the owner, before a refactor this size. Write the plan, open
the PR, admin-merge it (docs only), and stop. The owner approves it before any code moves.

## Problem

The F5-18 tasks flip (R2, live since v0.233.0) moved every run onto core's task executor
and scheduler. HEAD's job system stayed behind as a forwarder and was never removed,
although the platform-core package map said F5-18 deletes or moves it
(`docs/plans/platform-core/implementation-plan.md`, the package table near the end:
rows for `internal/plugins`, `internal/maintenance`, `internal/scheduler`, `pkg/ops`,
`internal/opsmetrics`, `internal/walkresume`, `internal/operations/opswriter`, and the
R3-02 row for `internal/operations/state`).

What is live in production today (main 4cfeb20, checked 2026-12-20):

- `internal/operations/registry`: 38 non-test files, 118 production importers.
  `server/services.go` calls `SetTasksOnCore`, so `Registry.Start` returns at once
  ("HEAD's dispatcher is not started"). `EnqueueOp` resolves the def and forwards to core
  through `enqueueOnCore` (`tasks_on_core.go`). Its own comment says "step 4 rewires each
  caller to core and deletes this package with it". The dispatcher, workers, batch runner,
  resume, chunk ledger and similar files are therefore reachable only from tests.
- `internal/scheduler`: built by `startScheduler` (`internal/server/server_lifecycle.go`)
  but never started under the flip. Kept for the Scheduled tasks page and window-status
  read routes "until step 5 re-points them at core's schedules".
- `pkg/ops` ("the operations v3 authoring SDK"): 162 production importers. Kind bodies
  are still written against it.
- `internal/operations` (shared types, 42 prod importers), `internal/operations/state`
  (24), `internal/operations/opswriter` (10), `internal/walkresume` (11),
  `internal/opsmetrics` (8).
- `internal/plugins/{acoustid,dedup,deluge,itunes,maintenance,metafetch}` and
  `internal/maintenance` hold the kind bodies and their HEAD `OperationDef`s.
- Read routes in `internal/server/handlers/operations` and `handlers/opsv3` still serve
  HEAD-shaped views.
- HEAD's `opv2:`/`opv3:` store families and `ReconcileOpsV3WithV2` (called from
  `internal/books/store/pebble_store_open.go` on every open). Their retirement is
  **HANDOFF row 18i** (side records onto core). Don't plan it twice: depend on it.

## What the plan must answer

1. **Inventory.** For each package above: what still runs in production, what only tests
   reach, and every production caller. Use the compiler, not grep alone: empty an
   interface or delete a function and read the errors (see the "probe" note in
   `internal/scheduler/scheduler.go`). Verify every claim in a comment that something must
   stay (CLAUDE.md "Fix It Right").
2. **Target.** Where each live piece ends up: core's public `tasks` package
   (`core/tasks`, `Client.Start`), core's schedules, a books package, or deleted. Keep
   anything added to `core/` app-neutral; `core/` will become its own repository.
3. **Callers.** How the ~118 registry and ~162 `pkg/ops` callers move. Group them into
   compiling, reviewable batches (one plugin family per commit, as the SDK plan does).
4. **Read routes.** What replaces the Scheduled tasks page, window status, and the
   `operations`/`opsv3` handlers, and whether any web page or the Audiobookshelf-
   compatible API depends on their shapes (the ABS API is the one frozen contract).
5. **Order with other work.** Merge this plan with the SDK retirement plan or sequence
   the two so no file moves twice. Depend on 18i for the store families. Note that the
   repos may move from the `falkcorp` org to `jdfalk` later (module path change); say
   whether this removal should wait for that.
6. **Guards.** Which CI guards each batch trips: deadcode ratchet (never hand-edit
   `scripts/deadcode-baseline.txt`), `internal/arch` layer table, `sdkguard`, mocks,
   pebbleAPI generator, `check-commits-build`, coredoc gate if `core/` changes.
7. **Risk.** Restart/resume behaviour (owner rule: every job survives a restart), the
   held/debounced kinds, actor propagation, permissions on run-now. Name a test that pins
   each before it moves.
8. **Effort and batches.** A numbered list of PRs, each with its model label
   (Haiku/Sonnet/Opus), so they can become HANDOFF rows.

## Do not

- Change any code in this task.
- Touch `internal/books/store` op families (row 18i owns them).

## Done when

`docs/plans/2026-12-retire-head-job-system.md` is merged (file header with a fresh guid),
this row is checked off in `HANDOFF.md`, a headerless `changelog.d/` fragment is added,
and `todo.d/` gets one headerless `RETIRE-HEAD-JOB-SYSTEM` item asking the owner to
approve the plan.

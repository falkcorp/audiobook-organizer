<!-- file: docs/plans/platform-core/F5-18-steps-4-9-plan.md -->
<!-- version: 0.5.0 -->
<!-- guid: 3e9b7c14-5a2d-4f86-b0c1-9d4e6a8f2b73 -->
<!-- last-edited: 2026-12-06 -->

# F5-18 steps 4 to 9: plan (for review before code)

Status: PLAN. Written 2026-12-05 on `claude/project-thread-nja086` (the flip stack re-cut onto main at
`24cb0da75`, 152 commits). The brief (`docs/agent-tasks/platform-core/F5-18-tasks-flip-engine-deleted.md`)
gates these commits on a reviewed plan ("the plan is reviewed before code"). This plan writes no code.

## Status 2026-12-06 (branch `claude/project-thread-nja086-r3`)

The switch commit is on the branch: `tasksFlipOn` returns true for good, notYetBuilt is empty and all 258
kinds register. Found and fixed on the way:

- M4's Verify counted runs, not Source rows, and failed the cutover suite's count rule on the R0 corpus
  (read 62 vs 1167 rows). It now counts rows where each fate is staged.
- HEAD's launch routes and subscribers still called HEAD's `EnqueueOp`, which writes the opv2 rows the flip
  retired: 19 buttons (dedup, series, diagnostics, maintenance-window run, account merge, ...) answered 500.
  Bridge: `registry.SetTasksOnCore` + `server.WithTasksOnCore` forward each enqueue to the def's native kind
  through the module's task client (`internal/books/tasks_on_core.go`, M4's kind mapping, dry_run/apply turned
  into the start's mode). HEAD's dispatcher, def writes and task scheduler do not start under the flip. Step 4
  rewires the callers and deletes the bridge with the registry.

Open items this adds to step 4 (4a unless noted):

- **Boot ops: done (07bdd1260 + next commit).** The 8 boot ops are books on-start schedules
  (`bootScheduleDecls` in `internal/books/schedules.go`, keys `modules.books.scheduler.schedules.boot_*`,
  disabled with no timing). Each gate asks the server (`ScheduleHooks.BootStart`: the done flags, the activity
  sentinel's params) and the transcode's asks core for an `awaiting_decision` run. `taskkit.SetSchedule` gives
  each its `SystemStart` reason. `acoustid.backfill`'s schedule fires on start when
  `maintenance.acoustid_backfill` is on. HEAD's `enqueueBootOps` and the acoustid goroutine do not run under
  the flip.
- **Other background starts, to verify:** HEAD code that enqueues from no request (the file watcher's
  auto-scan in `server_lifecycle.go`, the organize service's `ScanEnqueuer` in `server.go`, apply-when-scanned
  in `apply_when_scanned_op.go`) forwards through the bridge as books' system actor via its own module client.
  Core admits that for a kind whose Start holds no AuthRequired scope (`library.scan` is `books:scan`,
  apply-when-scanned is `books:edit`), so these should start; only settings.manage kinds (which carry
  `core:system.manage`) were refused, as the boot ops were. No test exercises these paths under the flip yet.
- **Decisions taken overnight 2026-12-06** (owner asleep, "take the recommended option"; the owner can revert):
  the dedup/acoustid button kinds and the reconcile scan start on `books:scan` (scan.trigger), as their
  buttons did; `POST /maintenance-window/run` with a settings-only key answers 403, because core admits a
  window start only from a caller who holds every member's start requirement (5T.3.8).
- The bridge forwards after the def's `StartPrecondition` (the auth-off diagnostics export is refused 409
  again).
- **HEAD run routes** (`/api/v3/ops/runs*`, v2 retry/cancel) read the retired run store and list nothing (UI
  parity UP-1). Step 5 re-points them; `TestAtomBoot_AdminSessionMayApproveARunOfAnUnregisteredFixer` is
  skipped until then.
- The cutover reach oracle and verdict tests pass. `HiddenHandlerChecks`, `PinnedCells` and `CustomCoreAdmin`
  still fail ("no finished v3 run"): they are re-pinned in step 5, when a run can finish over HTTP.

## Decision 2026-12-06: the kind-rename inputs are frozen, not live

`internal/server`'s `TestKindRenameInputs_RegistryDump` checked the booted HEAD registry against
`kindrename/testdata/head_registry.golden`, and M4's map is generated from that dump plus three more live
inputs (`internal/server/testdata/op_ids.golden`, `internal/opscatalog/tombstones.go`'s `Tombstones`,
`internal/scheduler/maintenance.go`'s `taskV2DefIDs`). Step 4 deletes HEAD defs, opscatalog and the scheduler,
so a live check would either fail on the first deletion or have to be regenerated, which would drop the
deleted IDs from the map M4 needs to classify rows HEAD already wrote.

Chosen (recommended; alternatives were regenerating the dump per deletion, which loses rows' kinds, or keeping
HEAD defs registered only to satisfy the check, which blocks step 4): **freeze all four inputs as the last
HEAD's record.** The registry dump stays where it is with a FROZEN header; the ledger, the tombstone keys and the
scheduler pairs are copied into `kindrename/testdata/head_{op_ids,tombstones,scheduler_tasks}.golden`; the
generator reads only its own testdata; `TestKindRenameInputs_RegistryDump` is deleted.
`TestKindRenameMap_UpToDate` still passes byte-for-byte, so the generated map did not change. The freeze point
is r4 at `8bb14ce03` (HEAD as of main on 2026-12-06, including `maintenance.reparse-file-intros`), the last
HEAD before the flip's deletions. An op added to HEAD on main after this point and before the flip merges
needs its line added to the frozen files by hand.

## Step 4a as built (2026-12-06, branch `claude/project-thread-kkhuaa`)

- Deleted: `internal/opscatalog` and the op-catalog boot gate; HEAD's `operations.backfill-legacy-status`,
  `maintenance.window` and `diagnostics.export` defs (the update check is core's `core.updater.check`).
- **Diagnostics export** starts `core.diagnostics.export` through the module's task client; HEAD's download
  route reads the core run and a `<run-id>.json` sidecar the interim backend writes (actor, narrowing). Core's
  own export routes stay unmounted until F8-04 makes core-format bundles.
- **Repairs lane** reads and starts the fixers' native kinds (`internal/server/handlers/repairs/core_lane.go`):
  plan = Preview run; rows = the plan run's stored rows (`repairs.PlanFromRows`); apply = core's approval of
  the plan for the picked rows (new `tasks.PlanApprover`, implemented by the module's task client; it returns
  the apply run), then a fresh trial that queues behind the apply. Core additions: `tasks.PlanApprover`,
  the plan-approval errors exported from `tasks`, `module.TaskRows.Marks`.
  Behaviour changes: a trial is approved once (a second apply of the same trial answers 409
  `REPAIR_PLAN_NEEDS_RERUN`); a dry-run apply answers 400 (the trial is the preview); the apply result per row
  is `applied` or `changed_since_plan` (the executor keeps only the applied mark; the shell's refusal reason is
  in the run log). **Owner apply answers 409**: the native shell never lifts the owner-only guard. Owner asked
  2026-12-06 whether the flip may ship without it.
- The `repairs.plan`/`repairs.apply` HEAD defs are not deleted in 4a: nothing starts them under the flip, and
  their removal is the `internal/repairs` slice of 4b (re-signing `Fixer` without the v2 reporter).
- **Run-id routes:** `GET /operations/:id/result`, `GET /operations/:id/undo/preflight` and
  `POST /operations/:id/revert` read a core run when the id names no v2 row (`operations.CoreRuns`): core's view
  rule for the run's kind decides, the result is the run record's (a Repairs apply's is rebuilt from its
  marks), and the undo journal is already keyed by run id (the native writers journal under the run). Open:
  (1) `/operations/:id/activity` and `/operations/activity/merged` have no rows for a core run until 4c's
  activity subscriber writes them under the run id; (2) **the revert's write-set gate is HEAD's registry**,
  which sees no core run: under the flip a revert is not held against a running core run that writes the same
  tables. 4c must replace `WithRevertWriteGate` (a revert as a core run of a books kind with the reverted
  kind's Effects is the likely shape) before the registry is deleted; (3) `clear-stale` only repairs HEAD rows,
  which is harmless and goes with the v2 store.

## Where the flip stands

Done on the branch: brief commits 2 (registration behind `TasksBoot`, executor and scheduler start) and 3
(M4, M5, `books.level-3`), plus reach, B1 `SystemStart`, Debounce/Requires commits 1-7, the restore sweep
(promise 32) and end-hold (D-c/D-d). Commit 1 is mostly superseded by prep rows b, c and A6
(`internal/books/writer` is the gated path, `bookTaskLists` builds every deps value). Two pieces of commit 1 are
still open: `internal/books/contract` and folding `internal/operations/opswriter` into the books writer (it
collides on `Gate`, `New`, `Rows`, `RowApplied`, `MarkRowApplied`, `subject`, so it needs renames, not a move).

## Gates before any of steps 4-9 merge

1. **#5077 (M1, run control needs the kind's Manage scope)** must be on main. The task routes may not mount while
   `widerUntil5077` lists a cell (`test(executor): the task routes may not mount while widerUntil5077 lists a
   cell`), so step 5 cannot land without it.
2. **#5062 (F5-18e), #5069 (P1 r2), #5070 (A8), #5071 (C6), #5082 (A6d)** merge first: the flip stacks on them.
   Their branches with main merged in are parked as `claude/project-thread-nja086-pr<N>`.
3. **Owner item 35** (Requires commit 8, the S1 paths): holds `dedup.check-book`'s HEAD path deletion only.
   Everything else below can proceed without it.

## Inventory (measured 2026-12-05 on the branch)

| What step 4 deletes | Non-test importers | Size |
|---|---|---|
| `internal/operations/registry` | 190 (70 in `internal/plugins/maintenance`, 27 in `internal/server/handlers`) | 42.6k lines |
| `pkg/ops` | 157 | 4.3k lines |
| `pkg/plugin/sdk` callers (package stays until R3) | about 260 incl. tests | |
| `internal/operations/opswriter` | 23 | 4.3k lines |
| `internal/scheduler` | 18 | 11.7k lines |
| `internal/opsmetrics` | 17 | 1.3k lines |
| `internal/walkresume` | 21 incl. tests (native g2 kinds still use it) | 0.2k lines |
| `internal/opscatalog` | 4 (all `internal/server`) | 1.1k lines |
| `registry.OperationDef` literals (HEAD v2 shells) | 49 | |
| files using `registry.Reporter` | 125 | |
| `registry.RunItems` call sites | 63 (each moves to the core `RunItems` equivalent, keeping `Concurrency`) | |

Step 5: `internal/server/handlers/operations*.go`, `handlers/opsv3`, `wire_operations_routes.go`,
`wire_ops_v3_routes.go`, `GET /api/v1/system/logs`, the two event streams. Step 6: 45 SPA files reference
`ops.ts`, `useOperationsStore` or `operationPolling`. Step 7: 3 dashboard/rule files. Step 9: the exemption list
holds one file, `internal/server/server.go`, flagged twice (store-capture at `server.go:573`, `:588`) by HEAD v2
definitions that capture `s.store`; it empties once step 4 deletes those definitions.

## Order (each slice builds and passes its packages; one PR at the end, per 09 §9.2.1)

1. **4a, leaves with no live users after the flip:** `internal/opscatalog` (server boot gate and alias tests),
   `internal/server/legacy_backfill_op.go`, `scheduler_maintenance_window_op.go`, `diagnostics_ops.go`'s v2 def,
   `repairs.plan`/`repairs.apply`. Size: S.
2. **4b, the v2 shells of converted kinds**, one package at a time, in this order: `internal/plugins/{itunes,
   deluge,acoustid,metafetch,dedup}`, `internal/repairs` (re-sign `Fixer` without the v2 reporter),
   `internal/maintenance/jobs`, then `internal/plugins/maintenance` group by group (g1..g7) and `internal/server`'s
   t7 defs. Each shared core folds into its native shell (conversion rule 2). Size: L (the bulk of the 49 defs and
   125 Reporter files).
3. **4c, engine removal:** the activity mirror re-implemented as a books subscriber on
   `core.task.log-appended.v1` (`internal/activity`), then delete `internal/operations/registry`, `childop`,
   `opmode`, the v1 checkpoint helpers, `internal/opsmetrics` (`ops.abandoned_calls` to a books observable, two
   sources), `internal/scheduler`, `internal/maintenance` (root), `internal/walkresume` (g2 kinds onto core
   checkpoints first), `pkg/ops`, `internal/logger/mocks`, `addOpRegistrar` and the `serviceregistry` op wiring.
   Size: L.
4. **5, routes:** mount `taskhttp` at `/api/core/v1/tasks` (needs #5077) and `loghttp` on `CoreGroup()`; un-skip
   F5-19's stage-13 cells (`core/internal/loghttp/permissions_test.go:85`, `routes_test.go:352`); delete the HEAD
   routes and streams listed above; regenerate `core/openapi/core.json` and the api-client. Size: M.
5. **6, SPA:** the Activity page, `useOperationsStore`, MaintenanceTab and the system-log view on the generated
   client, polling until F6. Size: M.
6. **7, metrics:** the executor's `ops_*` families with core's labels; 05-metrics' table applied to the 3
   dashboard/rule files and `alert-rules.test.yml`. Size: S.
7. **8, logging:** start the journal tap; delete `StandardLogger`'s system-log writes, the activity writer's line
   parsing, `internal/logger/retention.go`; drop the operation-record half of `retention-and-hygiene`. Size: S-M.
8. **9 and 10:** delete `tasklint_exempt.d/F5-18.txt`, make the ratchet require the directory empty;
   bookkeeping (`sdkguard` deps, `layerOf`, `.mockery.yaml`, `tygo.yaml`, short-test weights, `sysinfo`). Size: S.

## Parallelism

4b splits cleanly by package: the plugin packages, `repairs`, `jobs` and each maintenance group are disjoint file
sets, so up to 4 workers can run 4b at once on sub-branches of this branch, rebasing in the order above. 4c, 5,
6, 7, 8 are sequential after 4b; 6 and 7 can run beside 5.

## Test strategy

Per slice: build and vet both modules, the touched packages' tests, `internal/arch/...`, and
`TestTasklint_Books`. Before the PR: the whole `make ci`, the e2e suite (steps 5 and 6 change routes the e2e
mocks use), and the brief's acceptance list. Then the prod-copy rehearsal (`rehearse.py`, owner's notes), which
must reach READY before merge, as for F4-08.

## Rollback

Revert the flip PR and `make rollback-restore` (the F4-08 rule: never a plain `make rollback` after a flip).
Every prep row is dark, so reverting the flip leaves them inert.

## Size

About 6 to 9 working days of one builder for 4a-10, or about 3 to 4 days with four workers on 4b. Plus the
rehearsal.

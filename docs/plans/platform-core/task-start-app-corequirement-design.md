<!-- file: docs/plans/platform-core/task-start-app-corequirement-design.md -->
<!-- version: 1.3.0 -->
<!-- guid: b87e569b-e3b4-4bd0-9fb1-e7e465d2b3a7 -->
<!-- last-edited: 2026-11-28 -->

# App co-requirement on task Start (option (c)): design

Status: design only. This note changes no code. The build waits for the owner's
answer to item 20, which may choose a simpler route. If the owner has not
answered by the time this note is reviewed, the build goes ahead on this design.

## Code basis

| What | Ref |
|---|---|
| HEAD (behaviour to keep) | `origin/main` 5f35012b9 |
| F5-18 tasks flip | `agent/platform-core-f5-18-flip-r2` 40fa27eb2 |
| F5-18 B1 fix set, first read (it contains 40fa27eb2) | `agent/platform-core-f5-18-b1-fixset` 9ae4c764b |
| F5-18 B1 start origins, **provisional** (before B1's deep review; not yet on -r2; re-pin when B1 lands on -r2) | `agent/platform-core-f5-18-b1-fixset` 18a4c5f76 |
| W6 precedent | PR #5086 at 557655771 (`agent/platform-core-w6-app-corequirement`) |

Every `file:line` below is at 9ae4c764b unless it is marked HEAD, W6 or **B1**
(18a4c5f76).

**Amendment 1.2.0 (2026-11-28).** This revision applies the coordinator's rulings
on the open questions and the F5-18 lead's origin details. The floor skip is now
keyed on B1's **recorded start origin** (section 4.1). Earlier revisions keyed it on
the actor and on whether a request checker was present. That had two holes:

- a no-principal `Client.Start` takes `req.Actor` as given (B1 `start.go:119-126`),
  so module code could forge `Actor{System: "books"}`;
- a start with no checker skipped the floor entirely.

The rulings log is section 13.

**Amendment 2 (1.3.0, 2026-11-28).** This revision applies three more coordinator
rulings:

- step 6 (no checker, no origin) refuses, and B1 aligns its own Start;
- step 4′ refuses a system actor with no origin and no checker;
- a route-origin plan at approve is unreachable, with a branch that fails closed.

The coordinator also confirmed two of this note's interpretations.

**B1's origin, as read at 18a4c5f76:**

- `starter.origin` (B1 `core/internal/executor/start.go:37`) is unexported.
- Only `startIn` fills it, from a handle minted in `origin.go` (B1
  `start.go:85-101`; `origin.go:111-125`).
- `Client.Start` builds `starter{who: who}` with no origin (B1 `start.go:61`), and
  the plain `StartIn` passes none (B1 `start.go:80`).
- An `rc.Enqueue` carries the parent run's recorded origin as `parentOrigin` (B1
  `attempt.go:345`).
- `recordOrigin` (B1 `origin.go:100-109`) writes `RunRecord.Origin` (B1
  `start.go:210,508`).
- `systemOrigin` (B1 `origin.go:70-72`) is true for `schedule`, `outbox` and
  `child:<run>`. B1 commit 1c adds `service:<module>:<run>`, and F5-18 RouteStarts
  adds `route:<name>`. Neither is pushed yet.

## 1. Summary

- A new app-level table, `app.Options.TaskStartCoRequirements []tasks.StartCoRequirement`,
  gives every registered task kind exactly one row. A row is either a floor (`Need`,
  an AllOf of app scopes) or `None` with a reviewed reason.
- The floor lives **outside** `tasks.Permissions`. `Perms.Start`, `Cancel`, `Approve`
  and the system actor's `systemPerms` never see it. The cancel fallback, the decide
  fallbacks and SEC2-15 are therefore untouched by construction.
- The floor is judged **separately** from `Perms.Start`: two `Satisfies` calls, both
  of which must pass, never one merged AllOf. This is W6's rule, and it has the same
  reason: the auth-disabled checker would otherwise widen.
- It is enforced in one place, the executor's `permitStart`, for **every start whose
  recorded origin is not a minted system origin**. The skip is keyed on B1's
  recorded origin (`starter.recordOrigin`). It is never keyed on `Actor.System`, and
  never on whether a checker is present. With no origin:
  - a child is judged against its parent's admitted requirement (below);
  - a module system actor **with a checker** (a `ModuleClient` start outside a
    request) is judged against its module's system grants, as Start is;
  - any other start with no checker is refused, a system actor's included (section
    4.1, steps 3-6). B1 applies the same rule to Start.
- The system origins `schedule`, `outbox`, `child:<run>` and, from B1 1c,
  `service:<module>:<run>` skip the floor. A `child:<run>` skips whichever module
  the child belongs to; Start's `moduleReach` still applies to it. `route:<name>`
  (F5-18 RouteStarts) also skips it: that start is judged on its arm's `Req` alone.
- An imported or restored row grants nothing through its origin, whatever the
  spelling (section 4.6).
- The task HTTP handlers check the floor again before calling the executor, for the
  answer's shape only. The refusal is a 403 `permission_denied` whose
  `required_permission` names the missing floor scope, plus a `Denied` audit record.
  Start refusals at `startRun` get one too (ruling Q6). `can_start` and
  `can_approve` report false when the floor fails (ruling Q3; reject stays open).
- It never applies to cancel, discard, resume, finish, decide or reject.
- A user's start of a window kind judges **every member's floor** in `permitWindow`.
  Ruling Q4 refuses at P7 a floored kind that declares a `Schedule`, and members are
  always scheduled kinds (`internal/scheduler/window.go:156-178`). So this check is
  defence in depth, and it narrows nothing against HEAD.
- **Enqueue (ruling D1, variant (i)).** A child started under a non-system-origin
  parent is admitted only when its floor is covered by the parent's **admitted
  requirement**: `Perms.Start` plus the floor for a user-started parent, or the arm's
  `Req` for a `route:<name>` parent (fail closed when the arm is missing). HEAD ran no
  per-child permission check (section 4.4 cites it), so (i) is equal to HEAD or
  stricter.
- P7 boot validation follows W6: AllOf only, registered app scopes, no core scope,
  no Sensitive or Confining scope, a known kind, no duplicates. It also refuses a
  floored kind with a `Schedule`, and it checks **completeness**. The table is
  **required whenever tasks boot** (ruling Q1). Boot fails naming every registered
  kind that has no row.
- ABO's table has 134 `books.*` rows (60 `books:scan`, 3 `books:edit`, 71 `None`),
  plus 7 core rows, all `None`. Class D (census, release-holds) ships as `None` with a
  "pending Ruling 1's core gates PR" reason. Its rows are settled in that PR
  (ruling Q9). `core.window.<name>` kinds take core's built-in exemption.
- Cost: core about 3 days, ABO about 0.75 day. The 120 kinds not yet registered get
  their rows in the PR that registers each one, and P7 enforces that.

## 2. The problem, with counts reconciled

The tasks flip drops part of HEAD's start gate on some kinds. HEAD's fresh user start
of these kinds went through a route that asked for `scan.trigger` (`books:scan`).
For the 3 Repairs kinds it asked for `library.edit_metadata` (`books:edit`). The
native `Perms.Start` of each kind keeps only the settings or users scopes. A principal
holding exactly those scopes and nothing more can exist through any of these:

- a custom role;
- a legacy API key holding a subset of its owner's atoms;
- a native core key.

No scope implies `books:scan`. Such a principal can start these kinds natively, but
could not at HEAD.

**Counts.** The F5-18 kinds dump at 40fa27eb2 has **134 rows, all `books.*`**. No
core kind is in it. The class is:

| Group | Kinds | HEAD scope the native Start drops |
|---|---|---|
| A: ABO kinds whose HEAD start was ops v2 / v3 (`scan.trigger`) | 58 | `books:scan` |
| B: native-only batch children (`batch_children.go:120,209,434`) | 3 | `books:scan` (their parent's) |
| C: Repairs kinds (`internal/repairs/kinds.go:194`) | 3 | `books:edit` |
| D: core kinds `core.integrations.release-holds` (Start `core:integrations.manage`, `providerhttp/holds.go:63`) and `core.storage.census` (Start `core:system.manage`, `storagetasks/kinds.go:199`) | 2 | `books:scan`, `books:settings.manage`, and the `core:*` members of the settings.manage expansion |

**Class C, verified at HEAD.** HEAD gated the Repairs plan and apply POSTs at
`library.edit_metadata` on the route (HEAD `internal/server/wire_repairs_routes.go:30-56`).
The handler then also checked each fixer's own permission: settings.manage for
reconcile.missing-files (HEAD `plugins/maintenance/reconcile_fixer.go:200`), and
users.manage for audible-read-status (`audible_read_status_fixer.go:166`) and for
master-list-import (`master_list_import_fixer.go:142`). The native Start keeps only
the fixer's permission, so `books:edit` is the scope that was dropped. The
`/master-lists` routes' own gate (users.manage, roles.view, books:admin.view) belongs
to those routes, not to the fixer.

**Class D cannot be fully restored by a floor.** A floor may not name a `core:*`
scope (section 3.4, row 6). So the `core:*` members of HEAD's settings.manage
expansion that the native Start dropped stay dropped. That residue belongs to
Ruling 1's OperatorRequirement (ruling Q9: it waits for the core gates PR).

That is **64 ABO + 2 core = 66**. The sizing's phrase "66 of the 134 registered
kinds" counts the 2 core kinds inside the 66, although they are not among the 134
dump rows. The brief's phrase "the 66 class kinds plus the 2 core kinds" counts them
twice. This note uses 64 + 2. That leaves **70 ABO kinds outside the class**: 20
Repairs kinds whose Start already names `books:edit`, plus 50 kinds whose HEAD start
was a settings-only route (35 manual, 15 scheduled).

## 3. The API

### 3.1 Type (core, `core/tasks/corequirement.go`, new)

```go
// StartCoRequirement is one row of the app's task-start co-requirement table.
// Exactly one of Need and None is set.
type StartCoRequirement struct {
    Kind Kind
    Need rbac.Requirement // AllOf (or Need) over app scopes: the floor
    None string           // reviewed reason this kind has no floor
}
```

The same file holds the boot sentinels (section 3.4) and one pure validator. Its
signature: `CheckStartCoRequirements(rows []StartCoRequirement, known func(Kind) bool,
registered []Kind, exempt func(Kind) bool, scheduled func(Kind) bool, cat
*rbac.Catalog) []error`. `scheduled` reports a registered kind that declares a
`Schedule` (row 11). Core owns the validator, as W6's `checkCoRequirement` lives in
`httpapi`, so the kernel and `coretest` judge rows the same way.

### 3.2 Where it is declared: `app.Options`, not the Registrar

The table is the **app's**. It goes beside W6's `app.Options.RouteCoRequirements`.

- **It must name app scopes on core kinds.** Two kinds of class D are core kinds.
  Core cannot name `books:*` in its own definitions (the R3 rule enforced at P7,
  `kernel/tasks_checks.go:104-105`), and an app cannot reach core's Registrar
  (`kernel/core_kinds.go:116`). Only an app-level table can give
  `core.storage.census` a `books:scan` floor, if Ruling 1's core gates PR chooses one
  (ruling Q9).
- **A per-module Registrar field would be the hybrid under another name.** A module
  that can state a floor on its own kind can already state it in `Perms.Start`.
  What (c) adds is that the floor sits *outside* Perms, and that the app reviews one
  table covering every module and core.
- **How core knows the kind set:** it reads what P7 already reads.
  - Registered kinds are `k.taskDefinitions()` (`kernel/tasks_checks.go:86-94`):
    enabled modules' `Registrar.Tasks`, plus core's own entry when the flip is on
    (`kernel/core_kinds.go:59-64,99-117`).
  - Known kinds are registered kinds ∪ every manifest's `TaskLedger`, enabled or
    not (the `taskStartProblems` precedent, `kernel/tasks_checks.go:310-319`) ∪ a
    new static list from core, `kernel.CoreTaskKinds()`. That list names every kind
    `registerCoreKinds` can register.
  - The interim kinds (`core_kinds.go:106-114`) are registered only when their
    backend is supplied. The static list lets a row name such a kind while it is
    absent, so the row does not fail boot. Describe, which skips `registerCoreKinds`,
    accepts the same rows for the same reason.

### 3.3 Plumbing, beside W6

| Step | W6 (#5086) | This design |
|---|---|---|
| Type | `httpapi.CoRequirement{Route, Param, Value, Need}` (`core/httpapi/corequirement.go:66-71`, W6) | `tasks.StartCoRequirement{Kind, Need, None}` |
| App field | `app.Options.RouteCoRequirements` (W6 `core/app/options.go:+19`) | `app.Options.TaskStartCoRequirements` |
| App → kernel | `kernelConfig` copies it (W6 `core/app/app.go:383`) | `kernelConfig` copies it (`core/app/app.go:363-384`, next to `Interim`) |
| Kernel config | `kernel.Config.RouteCoRequirements` | `kernel.Config.TaskStartCoRequirements` |
| Validated at | `Router.Build` → `applyCoRequirements` (W6 `corequirement.go:179-232`) | P7 (rows 1-11): new `k.startCoRequirementProblems()`, called from `taskProblems` next to `taskStartProblems` (`kernel/tasks_checks.go:127`); reported as `module.Problem{Kind: ProblemStartCoRequirement}` (new, `core/module/validation.go`) |
| Handed to | `httpapi.Options.CoRequirements` (W6 `kernel/boot.go:323-329`) | `constructTasks` (`kernel/tasks.go:361-439`) builds one validated `map[tasks.Kind]rbac.Requirement` holding floor rows only. It passes the map to `executor.Options.StartCoRequirements` (`tasks.go:376`) and to `taskhttp.Deps.StartCoRequirements` (`tasks.go:421`). |
| Judged by | stage 13, `AuthzRequest.CoPerms`, one `coPermRefusal` per rule after `Perm` (W6 `stage13.go:+142-152`) | `permitStart` (section 4), one more `Satisfies` call after Start's |
| Who is judged | every HTTP request on the route | every start whose recorded origin is not a minted system origin or `route:<name>` (section 4.1); never keyed on the actor |
| Completeness | none (an unlisted route needs nothing) | every registered kind has a row, always armed (ruling Q1; section 3.4) |
| Display | `routeEntry.perm()` + OpenAPI `x-mediacore-co-requirements` (W6 `corequirement.go:134-149`, `internal/openapi/openapi.go:+70`) | `can_start`, `can_approve`, and the same OpenAPI extension on `startTaskRun` with `param: kind` (section 7) |

`executor.New` refuses a map entry that is zero or not AllOf, or that names a kind
missing from `Definitions`. This is defence in depth: the kernel has already
filtered the map.

ABO sets the field in `books.Options` **unconditionally**, beside `TasksBoot`
(`internal/books/options.go:183`). With the flip off, every row still names a known
kind (a `TaskLedger` kind, or a `CoreTaskKinds()` kind), so P7 accepts the table.
Completeness then has nothing registered to cover. Gating the field on the flip would
only add a way to forget it. Ruling Q1 makes core enforce the table (section 3.4),
so ABO's own test (C21) is a second check, not the only one.

### 3.4 Boot validation (P7), each a refusal that names the row

| # | Refused | Sentinel (core/tasks) | W6 twin |
|---|---|---|---|
| 1 | Row names a kind that is not known (not registered, not in any `TaskLedger`, not in `CoreTaskKinds()`) | `ErrStartCoRequirementKind` | `ErrCoRequirementRoute` |
| 2 | Row names a `core.window.<name>` kind (core owns that exemption) | `ErrStartCoRequirementKind` | none |
| 3 | Two rows for one kind | `ErrStartCoRequirementDuplicate` | `ErrCoRequirementDuplicate` |
| 4 | Both or neither of `Need` / `None` | `ErrStartCoRequirementShape` | none |
| 5 | `Need` not AllOf over ≥ 1 scope (AnyOf, legacy, zero) | `ErrStartCoRequirementShape` | `ErrCoRequirementShape` |
| 6 | `Need` is Public / AnyAuthenticated, or names `core:admin` or a reserved (core) namespace | `ErrStartCoRequirementScope` | `ErrCoRequirementScope` |
| 7 | A scope the catalog does not declare, or no catalog | `ErrStartCoRequirementUnregistered` | `ErrCoRequirementUnregistered` |
| 8 | A scope the catalog flags Sensitive or Confining | `ErrStartCoRequirementRestricted` | `ErrCoRequirementRestricted` |
| 9 | **Completeness**: a registered kind with no row, unless it is a `core.window.<name>` kind; one error that lists every such kind | `ErrStartCoRequirementMissing` | none |
| 10 | **Table absent while tasks boot** (ruling Q1): a nil field is an empty table, so row 9 fires for every registered kind. Tasks boot when any kind is registered or a run is stored (`tasksNeeded`, `kernel/tasks.go:151-168`), and a fresh start needs a registered definition, so "a registered kind" is the whole trigger. | `ErrStartCoRequirementMissing` | none |
| 11 | **A floored kind that declares a `Schedule`** (ruling Q4). A `core:tasks.manage` holder could otherwise run it on a timer as the system actor, and a window could include it. | `ErrStartCoRequirementSchedule` | none |

- **Catalog for rows 7 and 8:** `k.executorCatalog()` (`kernel/tasks.go:253-266`),
  which declares core's scopes and every enabled module's `Manifest.Permissions`.
  AuthRequired is allowed, as in W6, because it only narrows the auth-off principal.
- **Completeness is always armed (ruling Q1).** There is no "only when set" mode. An
  app that registers a kind and gives no table fails boot naming every kind (rows 9
  and 10). An app that registers no kind needs no table. Every app that boots tasks
  carries a table: core's `examples/hello` and the `coretest` harness default get
  `None` rows with reasons for the kinds they register. That is part of the core cost (section 10).
- **Window kinds.** `core.window.<name>` is config-driven
  (`kernel/core_kinds.go:105`, `scheduler.WindowDefinition`). Its start is judged
  against every member's `Perms.Start` (`permitWindow`, `start.go:260-278`). Core
  supplies its row as a built-in, stated reason in the validator, so the row is
  explicit, not a silent default. An app row naming a window kind is refused (row 2),
  so nobody believes such a row does something.
- **Describe** runs P7 (`taskProblems` is pure) but not `registerCoreKinds`. It
  checks completeness over module kinds only, and it accepts core-kind rows through
  `CoreTaskKinds()`. A real boot also checks the core kinds. CI's describe run
  therefore catches a missing row for any new ABO kind.

## 4. Evaluation points

### 4.1 The rule (keyed on the recorded origin)

The floor step runs in `permitStart` (B1 `start.go:245-258`), after the existing
Start judgement, for a kind with a floor `F`. It computes `o := s.recordOrigin(actor)`
(B1 `origin.go:100-109`). That is the same pure function, and the same value, that
`prepare` stores in `RunRecord.Origin` after the permit (B1 `start.go:157,210`):

1. **`o` is a system origin** (`schedule`, `outbox`, `child:<run>`, or, after B1 1c,
   `service:<module>:<run>`; `systemOrigin`, B1 `origin.go:70-72`): **no floor.**
   Such an origin is written only through a minted handle or a system-origin parent,
   never from a request (B1 `origin.go:17-37`).
   - `recordOrigin` writes `child:<run>` for a system actor under a system-origin
     parent, with no same-module test (B1 `origin.go:105-106`). The floor skip
     therefore covers a cross-module child of a system-started run as well, which is
     intended: no person is in that chain.
   - Such a child's Start is still judged. `moduleReach` applies, through
     `TaskStarts` and `systemChecker` (B1 `start.go:246-252,298-308`). Only
     `SystemStart`'s exemption is same-module (B1 `origin.go:97`).
2. **`o` is `route:<name>`** (F5-18 RouteStarts, not yet in code): **no floor.** The
   start is judged on `Perms.RouteStarts[name].Req` alone, which replaces
   `Perms.Start` for that arm. The arm exists to keep a HEAD route's reach, so its
   `Req` must equal HEAD's route requirement. F5-18 owns proving that, arm by arm.
3. **`o` is empty and the start is a child** (`s.parent != nil`, an `rc.Enqueue`):
   the D1(i) coverage rule in section 4.4. It reads the **parent's** recorded origin
   (`s.parentOrigin`, B1 `attempt.go:345`), never the child's.
4. **`o` is empty, not a child, the actor is a module system actor, and a checker is
   present.** This is a `ModuleClient` call outside a request, which carries
   `moduleChecker` (`module_client.go:44-46`). The floor is judged against the same
   grants Start is judged against there: the module's system checker,
   `e.systemChecker(m)` (B1 `start.go:347`), which `moduleReach` uses for Start (B1
   `start.go:251-252,298-`). A module system actor holds a floor scope only if one of
   its module's kinds names that scope in its Start (`systemPerms`).

   **4′. `o` is empty, not a child, the actor is a module system actor, and there is no
   checker: refused (ruling, amendment 2).** This is the forged shape: a no-principal
   `Client.Start` (B1 `start.go:119-126`) that names `Actor{System: m}`. A plain
   `StartIn` with no minted origin has the same shape (B1 `start.go:80,91`).
   - It is refused with the typed error, `Missing` = the first scope of `F`.
   - B1's Start applies the same rule.
   - No legitimate caller is affected:
     - a genuine module start outside a request carries `moduleChecker`;
     - the plain `StartIn` callers are S1, S2, S3 and S5, all core, and their kinds
       carry no floor;
     - S5 moves to a `ServiceStager` origin in B1 1c.
   - Without 4′, a forged `Actor{System: "books"}` would pass the `books:scan` floor
     on ABO, because the `books` system actor holds `books:scan` (risk 4).
5. **`o` is empty, not a child, actor not a system actor, and a checker is present**
   (session, API key, auth-off, Approve's apply run): `s.who.Satisfies(F)`.
6. **`o` is empty, not a child, actor not a system actor, and no checker**
   (a no-principal `Client.Start` naming a person or a zero actor): **refused**, with
   the typed error and `Missing` = the first scope of `F`. Nothing can judge the
   floor, so it fails closed (ruling, amendment 2). At 18a4c5f76, B1's Start still
   admits this case (`s.who != nil && ...`, B1 `start.go:254`). B1 aligns its Start to
   the same refusal after listing its real callers; that is F5-18's work.

The refusal is a `*StartCoRequirementError{Kind, Missing, AuthOff}` that unwraps to
`ErrNotPermitted`. `Missing` is the first scope of `F`, in declared order, that the
judging checker's `Has` refuses. `AuthOff` is set when the actor's method is the
auth-disabled one.

**Never keyed on `Actor.System` or on checker presence.** A forged
`Actor{System: "books"}` reaches step 4′, not step 1, and is refused. A missing
checker reaches step 3, 4′ or 6, never a skip. Cells C22 and C23 pin both, each with a mutant (section 9).

**Window kinds.** `permitWindow` (B1 `start.go:272-`) runs only for a start with a
checker. For each current member it already requires the member's Start. The same
loop also requires the member's floor, refusing with the typed error and naming the
member; this is about 5 lines. Members are always kinds with a declared `Schedule`
(`internal/scheduler/window.go:156-178`), and P7 refuses a floored kind with a
`Schedule` (row 11). So no member can carry a floor, and the check is defence in
depth. It narrows nothing against HEAD's settings-only `POST /maintenance-window/run`
(HEAD `wire_operations_routes.go:123`).

### 4.2 Every start path, and whether the floor applies

| # | Path | Recorded origin / judge | Floor? | file:line | Reachable at 9ae4c764b |
|---|---|---|---|---|---|
| P1 | Generic route `POST /definitions/{kind}/runs` → `Client.Start` | none; request checker | **yes** (step 5): handler pre-check (section 4.3) + `permitStart` | `taskhttp/start.go:80-135`; `executor/start.go:53-71` | built, **not mounted**: `kt.server` is assigned at `kernel/tasks.go:437` and never routed. F2-16 mounts it. |
| P2 | Approve accept → apply run → `prepare(modeApprove)` | none (`originNone`, B1 `origin.go:43`); the approving principal's checker | **yes** (step 5): handler pre-check + `permitStart`; a `route:` plan is refused (section 6.4) | `taskhttp/control.go:185-244`; `executor/control.go:419-498` (apply `prepare` at `:470`) | built, not mounted (same) |
| P3 | Repairs plan (a Preview start) and Repairs approve | as P1 / P2 | **yes** (as P1 / P2) | `internal/repairs/kinds.go:194` | only through P1 / P2. HEAD's opsv3 approver (`internal/server/handlers/opsv3/runs.go:454`) is HEAD's own path, not the executor. |
| P4 | Module `Client.Start` (`Deps.Tasks`, `ModuleClient`) inside a request | none; the request principal wins over the module key | **yes** (step 5) | `executor/module_client.go:38-48,105-111` | yes. No ABO caller of `tasks.Client` exists at this tip (grep of `internal/` and `cmd/`). Future owner routes (F5-18 (i) user-merge) and any re-pointed ops route land here. |
| P4b | `ModuleClient.Start` outside a request | none; module system actor with `moduleChecker` | **yes** (step 4), against `systemChecker(m)` | `module_client.go:44-46` | yes |
| P4c | Forged `Actor{System: m}` through a no-principal `Client.Start`; plain `StartIn` with no minted origin | none; module system actor, no checker | **refused** (step 4′) | B1 `start.go:80,119-126` | yes (no legitimate caller starts a floored kind this way) |
| P5 | Core owner route: `core.diagnostics.export` | none; request checker | **yes** (step 5; its row is `None`, section 8) | `kernel/diagnostics_wire.go:127` | yes. `core.updater.*` would be started the same way (`kernel/updater.go:182`), but no code registers those kinds at this tip: `updater/tasks.go:133-177` defines them and nothing calls them. When they register, completeness requires their rows. |
| P6 | User start of a window kind | none; request checker | **window kind: no row** (core exemption). **Members: yes**, each member's floor in `permitWindow` (section 4.1). | B1 `start.go:272-` | via P1 |
| P7 | `rc.Enqueue` under a non-system-origin parent (a user, key, route or no-origin system parent): batch children and every child | child's own is empty; parent's is read | **yes** (step 3): coverage by the parent's admitted requirement (section 4.4) | B1 `attempt.go:321-357`; callers: `maintenance/batch_sweep.go:463` (the 3 `.batch` children), `dedup/kinds_chain.go:91` (`acoustid.fingerprint-rescan`), `:159,161` (dedup children), `maintenance/optimize.go:257` (group-6 children) | yes |
| P8 | No-principal `Client.Start` with a person's or zero actor | none; no checker | **refused** (step 6) | B1 `start.go:55-73,119-126` | yes (kernel-internal and test callers) |
| R1 | F5-18 RouteStarter (`route:<name>`) | `route:<name>`; arm `Req` | **no** (step 2) | F5-18 RouteStarts brief, not in code | after F5-18 RouteStarts |
| S1 | Scheduler | `schedule` (minted `ScheduleStager`) | **no** (step 1) | `internal/scheduler/scheduler.go:455`; B1 `origin.go:53,61` | yes |
| S2 | Window members at run time | `schedule` (B1 `origin.go:44`: "the scheduler's tick or window") | **no** (step 1) | `internal/scheduler/window.go:136` | yes |
| S3 | Outbox target (`ConsumeIntoTask`) | `outbox` (minted `OutboxRuns`) | **no** (step 1) | `core/outbox/consumer.go:97`; B1 `origin.go:54,63` | yes |
| S4 | System Enqueue (child of a system-origin run, same module or through `TaskStarts`) | `child:<run>` (B1 `origin.go:105-106`) | **no** (step 1) | B1 `attempt.go:345` | yes |
| S5 | Core-service `StartIn` (AI batch apply) | `service:<module>:<run>` once B1 1c lands; **until then none** | **no** after 1c; until then step 4′ (refused if the kind were floored; its kinds carry none) | `core/integrations/ai/batchpoll.go:343` | yes |
| S7 | P7 `CheckOutboxStart` | `outbox` | **no** (step 1) | `executor/start.go:305-316` | boot |

**User-drivable `StartIn`.** Every `StartIn` caller in the tree is S1, S2, S3 or S5
(grep at 9ae4c764b: those four call sites and nothing else). The kind each one
starts is fixed by registration, not by the request:

- S1: the kind's own `Schedule`;
- S2: window membership from config;
- S3: the `ConsumeIntoTask` binding, checked at P7;
- S5: the apply kind minted per AI capability (`ai/batch.go:489`).

A request can make one of these happen, for example a write that stages an outbox
message, but it cannot choose the kind. S1, S2 and S3 start through a minted handle
and record a system origin. S5 records one only once B1 1c gives it a
`ServiceStager`. Until then its plain `StartIn` has no origin and falls under step
4′, which affects nothing today, because its apply kinds carry no floor. These are the
system origins the F5-18 lead requires.

**Schedules.** A user cannot point a schedule at a floored kind.
`PATCH /schedules/{kind}` answers 404 `tasks.no_schedule` for a kind with no
configurable schedule (`taskhttp/schedules.go:83-96`). None of the 64 ABO class kinds
declares a schedule (all 64 have `sched=false` in the dump), and P7 now refuses a
floor together with a `Schedule` (ruling Q4, section 3.4 row 11).

### 4.3 The handler checks (shape, not enforcement)

- **`startRun`** (`taskhttp/start.go:93-107`). The floor check goes **between** the
  Start check (`:95-98`) and the `OwnerRouteOnly` answer (`:102-106`). The rule in
  the comment at `:99-101` still holds: a caller short of any part of the permission
  gets the permission answer, and only a caller who may start the kind learns that it
  has an owner route.
- **`approveRun`** (`taskhttp/control.go:226-232`). The check goes after
  `verifiedGate` (`:226`), **only when `!b.Reject`**. Reject is a decision and keeps
  HEAD's gate. Every apply is judged on Start plus the floor against the **approving**
  principal (section 6.4). A plan run whose recorded origin is `route:<name>` is
  refused (defence in depth; section 6.4).
- **`definitionView`** (`taskhttp/definitions.go:54-56`):
  - `CanStart = Satisfies(Start) && Satisfies(floor) && OwnerRouteOnly == ""`;
  - `CanApprove = Satisfies(Approve) && Satisfies(floor)`, because approving starts
    the apply run (ruling Q3). Reject stays open without the floor.
- **`mapError`** (`taskhttp/problem.go:110`). `errors.As(*StartCoRequirementError)`
  goes **before** the `ErrNotPermitted` case, so any executor-side floor refusal (P4,
  P5, or a handler check that drifted) still answers with `required_permission`.

The executor stays the enforcement point. The handlers only shape the answer. A
mutant that deletes a handler check is caught by the shape cells; one that deletes
the `permitStart` check is caught by P4 and the direct-`Approve` cells (section 9).

### 4.4 Non-points, and the enqueue rule (ruling D1, variant (i))

| Not judged | Where | Why |
|---|---|---|
| Cancel / Discard | `executor/control.go:178-206` (`mayCancel` fallback `:202-205`), Discard `:508` | HEAD gated them at settings.manage only. The fallback reads `Perms.Cancel`, else `Perms.Start`, and never the floor. |
| Decide (resume, finish, drop) | executor `control.go:319-343` (fallback `:337-340`); handler `taskhttp/control.go:276-282` | same, and the fallback reads `Approve`, else `Start` |
| Approve **reject** | `executor/control.go:455-458` | a decision, not a start |
| Executor resume sweep, `DecideAs` | `executor/resume.go`, `control.go:355-` | system, or not a fresh start |
| Window members **at run time** | `scheduler/window.go:136` | `schedule` origin (S2). The user's start of the window was judged (P6). |

**HEAD's behaviour for a child enqueued under a user-started parent (the condition
on D1).** HEAD ran **no per-child permission check**. The user's permission was
judged once, at the top-level start:

- The top-level start is checked by the route (`POST /operations/v2` at
  `scan.trigger`, HEAD `internal/server/wire_operations_routes.go:40`) and by the
  def's declared permissions (`defPermissionsHeld`, HEAD
  `internal/server/handlers/operations_v2.go:721`). Only then does the handler
  enqueue, carrying the caller's actor options (`:735`).
- A running op enqueues its children through the registry with no caller and no
  check:
  - dedup lsh-index-build's rescan:
    `p.registry.EnqueueOp(ctx, "acoustid.fingerprint-rescan", ...)` with no
    options (HEAD `internal/plugins/dedup/lsh_index_build.go:163-170`);
  - dedup run-all and label-refinement children: `EnqueueOp` with only
    `WithParent` (HEAD `internal/plugins/dedup/run_all.go:533-548`);
  - library-optimize children: `Enqueue: p.deps.EnqueueOp` (HEAD
    `internal/plugins/maintenance/optimize.go:108-115`) →
    `Server.EnqueueOp` (HEAD `internal/server/server_maintenance_deps.go:564-569`).
- `Registry.EnqueueOp` (HEAD `internal/operations/registry/registry.go:969-`)
  judges no permission:
  - `def.Permissions` is only persisted for display (`:930,948`);
  - the actor options feed only `DedupeSameActorOnly` (`:1083-1088`) and the stored
    `ActorPermissions` (`:1220`). Outside the registry, the stored set is read in two
    places, and neither is a start check. The diagnostics export uses it to narrow
    what a run may read (`opActorHolds`, HEAD
    `internal/server/wire_repairs_routes.go:266-327`, called at
    `diagnostics_ops.go:72`). Bulk metadata fetch reads it to carry the same actor
    onto its next chunk (HEAD `internal/server/metadata_ops.go:701-716,958`). A child
    enqueued with no actor options carries none.
  - `def.Requires` is a data prerequisite, not a permission (`:1151-1160`;
    `types.go:206-211`).
- The 3 `.batch` children have no legacy enqueue site at HEAD. The legacy
  `maintenance.extract-wav-clips` op (HEAD
  `internal/plugins/maintenance/extract_wav_clips.go:37`) does its batches in its own
  run and makes no `EnqueueOp` call (grep: 0 matches in that file). `.batch` kinds
  appear only in the native `batch_children.go:123`.

So variant (i) **stands**. It is equal to HEAD where the rows agree, and stricter
where a child's floor is not covered by its parent's admitted requirement. No
repricing is needed.

**The rule (step 3 of section 4.1).** A child whose own recorded origin is empty is
admitted only when its floor's scopes are a subset of the literal scopes of the
**parent's admitted requirement**. That requirement is read from the **parent's**
recorded origin (`s.parentOrigin`) and the parent's actor:

| Parent | Parent's admitted requirement | Note |
|---|---|---|
| `parentOrigin` is a system origin and the child's `recordOrigin` is `child:<run>` | (step 1: no floor) | B1 writes `child:` only when the actor is a system actor and the parent's origin is a system origin (B1 `origin.go:105-106`) |
| `parentOrigin` = `route:<name>` | `RouteStarts[name].Req` of the **parent's kind** | **Fail closed** when `name` is not a declared RouteStart of the parent's kind (a stale definition after an upgrade). Never fall back to the user-parent rule. `systemOrigin("route:…")` is false, so the child's own origin is `""`, never `child:` (agreed with the F5-18 lead). |
| any other `parentOrigin`, parent actor not a system actor (user, key, auth-off) | parent's AllOf `Perms.Start` ∪ parent's floor | The user-parent case. "Any other" means empty, a system spelling on a person's run (only an imported row can carry one), or an unknown spelling. None of them is a grant. |
| any other `parentOrigin`, parent actor a system actor (a no-origin module start, or a forged actor) | floor judged against `systemChecker(parent.module)`, as step 4 | A forged parent is refused at its own start (step 4′), so it has no children. A no-origin `ModuleClient` parent buys its children nothing beyond its module's grants. |

- **Literal coverage, fail closed.** An AnyOf Start contributes nothing to the
  coverage set. An implied scope does not count unless it is named. A missing parent
  definition is refused.
- **A forged or imported parent cannot reach the skip.**
  - A run's `Origin` is written only by `recordOrigin`, so a forged actor's run
    records `""`. Its children therefore land in the last row.
  - A person's run imported with a forged system origin lands in the third row: B1
    writes `child:` only for a system actor (B1 `origin.go:105`).
  - Two imported cases are left, and both rest on the importer refusal (section 4.6):
    - a run carrying **both** a system actor and a system origin: its children would
      record `child:<run>` and skip;
    - a person's run carrying `route:<name>` for an arm its kind declares: its
      children would be covered by `RouteStarts[name].Req`, though the parent was
      never admitted through that arm.
- **Children reachable today:**
  - the 3 `.batch` children, whose parent carries the same floor (covered);
  - `acoustid.fingerprint-rescan`, queued by dedup lsh-index-build
    (`dedup/kinds_chain.go:84-91`). It is covered only if lsh-index-build's row
    carries `books:scan`, or its Start or RouteStart names it;
  - the dedup and group-6 children.
- **The ABO boot cell (C12b)** lists every known parent → child enqueue pair and
  asserts coverage. A pair that fails is a row decision for the PR that registers the
  parent, before runtime.

### 4.5 Note on the B1 origins

Every origin named by the F5-18 lead is S1-S5 or R1 above. Each has its own bypass
cell in section 9: C11a-e for S1-S5, and C25 for R1. The provisional basis is B1 18a4c5f76. The forged-actor cell
`TestForgedSystemActorIsJudgedOnStartAlone` (B1
`core/internal/executor/service_origin_test.go`) and B1's mutants A1-A3 land in B1
commit 1c, which is not pushed yet. Re-pin the B1 line numbers when B1 lands on -r2.

### 4.6 Imported and restored rows

`nativeImporter.Run` stores a record's `Origin` verbatim (B1
`core/tasks/importer.go:91-96`). **An origin on an imported or restored row is never
a grant for the floor, whatever its spelling** (`schedule`, `outbox`, `child:<run>`,
`service:<module>:<run>`, `route:<name>`).

The coordinator has approved an importer refusal of any non-empty `Origin`, and this
design depends on it.

- **Build order:** the floor build lands after the importer refusal, or in the same
  PR. A stored origin carries no marker of where it came from, so the executor cannot
  tell an imported `schedule` from a native one. Only the importer can refuse it.
- F5-18 adds a books cell showing that M4 never emits an origin.
- Section 4.4's parent table already floors every imported case except two: "system
  actor plus system origin", and "a declared `route:<name>` on a person's run". Both
  are the importer's to refuse.

Cell C24 has three parts:

- an import carrying any origin spelling is refused;
- a run seeded with a person's actor and a forged `Origin: "schedule"` enqueues a
  floored child, and the child is floored, judged as a user parent;
- once RouteStarts lands, an import carrying `route:<name>` is refused like any other
  origin. The seeded case cannot be told apart from a real route run, so the importer
  half is the only cell for it.

## 5. Refusal shape and audit

| Point | Error (Go) | HTTP answer | Audit |
|---|---|---|---|
| `permitStart` | `*executor.StartCoRequirementError{Kind, Missing, AuthOff}`, `Unwrap() == ErrNotPermitted`; message `start <kind>: the app's start co-requirement <F> is not held (missing <scope>)` | via `mapError`: 403 `permission_denied`, `required_permission: <Missing>`; when `AuthOff`, 403 `interactive_required` with no scope, the shape of W6's `AuthOffRefusal` (`core/httpapi/authoff.go:35-37`) | The executor has no audit sink (by design). The calling route audits. For P4, ABO owner routes must map the typed error (risk 9). |
| `startRun` | (pre-check) | 403 `permission_denied`, `required_permission: <Missing>` (the floor's scope, never `Perms.Start.String()`); auth-off as above | **New**: a `Denied` record. Action `core.task.start`, target `core/task_definition/<kind>`, `Permission: <Missing>`, reason `co_requirement_not_held`, through `deny` (`taskhttp/control.go:75-86`), with a target variant for a start that has no run. |
| `approveRun` (accept) | (pre-check) | same | `Denied`: action `core.task.approve`, target the plan run, reason `co_requirement_not_held` (existing `deny`) |
| `can_start`, `can_approve` | n/a | n/a | none (display) |

`startRun` writes no denial record today, even for a Start refusal. Ruling Q6 adds
one for **Start refusals too**: the same action and target, `Permission:
Perms.Start.String()`, reason `permission_denied`. About 0.1 day, in the core cost.

## 6. Interactions

### 6.1 SEC-9 (`StartableByViewers`)

SEC-9 judges `Perms.Start` alone (`viewStartScopes`, `kernel/tasks_checks.go:247`).
The floor does not count toward it and does not change it. A kind whose Start is
view-class still needs `StartableByViewers`, whatever its floor names. A view-class
floor scope is allowed because it only narrows. One cell pins that the floor is
ignored by the SEC-9 check.

### 6.2 `OwnerRouteOnly`

- The generic route answers in this order: Start, then floor, then
  `tasks.owner_route_only` (section 4.3).
- An owner route that calls `Client.Start` under the user principal goes through
  `permitStart`, so **the floor applies inside owner routes too**. An owner-route
  kind's row therefore records what the owner route's HEAD gate asked for beyond
  Start.
- `books.maintenance.user-merge` is in the class (group A), but its row is **`None`**.
  HEAD's only working start was the owner route: users.manage, owner, credential, and
  the admin role in the handler (HEAD `wire_library_routes.go:170-181`, where "Apply
  ... run ... only with a grant these handlers mint"). None of these asks for
  `books:scan`, so a `books:scan` floor would narrow that route. F5-18 (i) closes the
  generic route with `OwnerRouteOnly` and puts HEAD's gate on the owner route. The
  two compose.
- `core.diagnostics.export` (already `OwnerRouteOnly`) is likewise `None`.
  `core.updater.*` would be too, once it is registered.
- **F5-18 RouteStarts (`route:<name>`)** is the general form of an owner route that
  keeps a HEAD route's reach. Its starts skip the floor and are judged on the arm's
  `Req` (section 4.1, step 2). The arm's `Req` must equal HEAD's route requirement,
  and F5-18 proves that per arm. The floor never stacks on top of an arm's `Req`: an arm exists precisely to admit, for example, settings.manage
  without `scan.trigger` where HEAD's direct route did.

### 6.3 `SystemStart` (B1)

The floor skip is keyed on B1's recorded origin (section 4.1), the same input B1's
`admitsSystemStart` reads (B1 `origin.go:86-98`). It differs from B1 in one respect.
For `Perms.SystemStart`, B1 treats `Actor.System` as a necessary condition. For the
floor, the actor plays no part in the skip at all.

- A minted origin skips the floor.
- A forged `Actor{System: ...}` without one is judged (step 4).
- A missing checker never skips (steps 3 and 6).

The F5-18 lead confirmed the origin spellings: `schedule`, `outbox`, `child:<run>`,
`service:<module>:<run>` (B1 1c) and `route:<name>`. Each has a bypass cell in
section 9.

### 6.4 `Perms.Approve`

- The floor is never merged into `Approve`.
- Accept starts an apply run, and `Executor.Approve` already requires `Perms.Start`
  for it through `prepare` (`control.go:417-418,470`). The floor joins it there.
  **Every apply is judged on Start plus the floor against the approving principal**
  (step 5): the apply run has no origin (B1 `origin.go:43`, "Approve: no origin").
- **A route-started plan reaching approve is unreachable.** F5-18's P7 refuses a
  kind that declares both `RouteStarts` and `Approval` (F5-18 RouteStarts brief
  v0.4.0). That exclusivity cell is **F5-18's**. Natively, only the Repairs fixer
  kinds declare `Approval` (`internal/repairs/kinds.go:188`), and no route-arm kind is
  a fixer.
  - **HEAD never approved a run through ops**, route-started or not.
    `POST /ops/runs/:id/approve` (HEAD `internal/server/handlers/opsv3/handler.go:256`)
    checks, in order:
    - a verified method (HEAD `opsv3/runs.go:406-410`);
    - a signed-in user (`:411-415`);
    - the reader check (`:425`);
    - the def's Approver, which defaults to settings.manage (`:428-435`).

    It then answers 501 "approval is not wired to a runner" (`:450-452`), because
    `d.Approver` is nil (HEAD `internal/server/wire_ops_v3_routes.go:53-54`).
  - **Defence in depth, failing closed:** `approveRun`, and `Executor.Approve` under
    it, refuse an accept whose plan run records `route:<name>`. Such a plan is never
    judged on the planner's grants or on the arm's `Req`. Cell C26.
- Reject and decide are not judged.
- For the 3 class-C Repairs kinds, HEAD's plan and apply POSTs both asked for
  `library.edit_metadata` (section 2). The floor restores both: the plan is a start,
  and apply is the accept's apply run. HEAD's Repairs lane has no reject route. HEAD's
  rows read asked for `library.view` plus the fixer's permission. The native `View`
  is the fixer's permission alone (`internal/repairs/kinds.go:194`), which drops
  `books:view`. That is **out of this design** (ruling Q8). The F5-18 lead restores
  `books:view` on the 3 Repairs kinds' `View` as a keep-today precondition
  (`internal/repairs/kinds.go:194`: `AllOf(fixer perm, books:view)`). This design
  stays fresh-Start only.

### 6.5 Auth-off

The floor is judged with its own `Satisfies` call. The auth-disabled checker drops an
AllOf's AuthRequired members and refuses an AllOf made only of them
(`internal/authz/authz.go:294-313`). The consequences:

- (a) **The floor cannot widen.** With Start = AllOf(AuthRequired-only) and floor =
  AllOf(ordinary scope), a merged AllOf would drop the AuthRequired member and admit
  auth-off. Judged apart, Start refuses.
- (b) **A floor made only of AuthRequired scopes refuses auth-off**, which only
  narrows.

`books:scan` and `books:edit` are neither AuthRequired nor Sensitive
(`internal/books/identity_declarations.go:85-105`), so auth-off holds them
(`AuthDisabled`, `authz.go:167-180`) and passes ABO's floors. That is HEAD's
auth-off behaviour. The refusal shape follows W6 (section 5).

## 7. Display

- **Definitions listing** (`GET /definitions`, `/definitions/{kind}`): `can_start`
  and `can_approve` AND the floor (section 4.3). No new DTO field. The DTO's rule
  "the scopes it needs are not listed" (`definitions.go:30-32`) stays.
- **OpenAPI.** taskhttp emits no OpenAPI today because its routes are unmounted.
  When F2-16 mounts `startTaskRun` (`taskhttp/routes.go:187`), it carries W6's
  `x-mediacore-co-requirements` extension (W6 `internal/openapi/openapi.go:+70-92`)
  with one entry per floored kind: `{param: "kind", value: <kind>, permission: <F>}`.
  This is display only. Stage 13 does not judge it: the router does not attach W6
  rules for it, and the handler and executor judge it. About 0.1 day, in F2-16's
  mount PR or here if F2-16 has landed.
- **Describe.** P7 problems (including completeness) are part of Describe's output.
  The OpenAPI document Describe builds picks up the extension once the route is
  mounted.

## 8. ABO's table

**File:** `internal/books/task_start_corequirements.go` (new). It holds a sorted
literal table, a handful of named reason constants, and
`taskStartCoRequirements() []tasks.StartCoRequirement`, which `books.Options` sets
unconditionally (section 3.3).

| Rows | Count | Need / None |
|---|---|---|
| Group A minus user-merge | 57 | `AllOf(books:scan)` |
| Group B (`.batch` children) | 3 | `AllOf(books:scan)`: their parent's floor. A generic start of one is floored even before F5-18 (iii) makes them parent-or-system only. |
| `books.maintenance.user-merge` | 1 | `None`: reasonOwnerRoute |
| Group C (reconcile.missing-files, audible-read-status, master-list-import) | 3 | `AllOf(books:edit)` |
| Repairs kinds whose Start is `books:edit` | 20 | `None`: reasonStartCarriesHEAD |
| Settings-route kinds (35 manual + 15 scheduled; includes F5-18 (ii)'s 16) | 50 | `None`: reasonSettingsRoute |
| `core.storage.census`, `core.integrations.release-holds` | 2 | `None`: reasonPendingCoreGates (class D, ruling Q9, below). HEAD's residue that the core gates PR weighs is `AllOf(books:scan, books:settings.manage)` plus the `core:*` members of the settings.manage expansion. The native Starts are `core:system.manage` (`storagetasks/kinds.go:199`) and `core:integrations.manage` (`providerhttp/holds.go:63`). |
| `core.storage.compact`, `core.tasks.prune`, `core.log.journal.prune`, `core.ai.batch-poll` | 4 | `None`: reasonCoreNotInClass |
| `core.diagnostics.export` | 1 | `None`: reasonOwnerRoute |
| `core.window.<name>` | n/a | core's built-in exemption |

Totals: 134 `books.*` rows (60 floors `books:scan`, 3 floors `books:edit`, 71 `None`)
and 7 core rows (all `None`).

**Class D (ruling Q9).** Class D waits for Ruling 1's core gates PR. That PR moves
the `Start` of release-holds, batch-poll and the AI batch-apply kinds to
`OperatorRequirement` plus `SystemStart`. This note states only the rule:

- A class-D kind's row is settled in that PR, against the kind's new `Start`.
- Until it lands, the #5087 build ships census and release-holds as `None` with
  `reasonPendingCoreGates`. Completeness needs some row, and "waits" means no floor
  is added before that PR (confirmed by the coordinator, amendment 2).
- The #5087 reviewer enumerates the class-D set. This note does not.
- AI batch-apply kinds, when they are registered as their own kinds, get the same
  `None` row in the PR that registers them.
- Row 11 (no floor with a `Schedule`) already shapes it:
  - census declares no `Schedule` (`core/internal/storagetasks/kinds.go:197`, "Operator-run only");
  - release-holds declares none either;
  - batch-poll declares one (`core/integrations/ai/batchpoll.go:90`), so its row
    can only be `None`.

The reason constants are short, reviewed sentences:

- `reasonSettingsRoute`: "HEAD's only fresh start was the settings-only route;
  Start already carries every scope it asked."
- `reasonStartCarriesHEAD`: "Start already names books:edit, HEAD's lane
  permission."
- `reasonOwnerRoute`: "Started only through its owner route, which carries HEAD's
  gate; a floor would narrow it."
- `reasonCoreNotInClass`: "Core kind whose HEAD start asked nothing beyond Start
  (sizing 2026-11-28)."
- `reasonPendingCoreGates`: "core scopes handled by the core gates PR" (the
  coordinator's wording, amendment 2).

Sample rows (shape):

| Kind | Need | None |
|---|---|---|
| `books.acoustid.fingerprint-rescan` | `books:scan` | |
| `books.deluge.link-backfill` | `books:scan` | |
| `books.maintenance.extract-wav-clips.batch` | `books:scan` | |
| `books.maintenance.user-merge` | | reasonOwnerRoute |
| `books.repairs.reconcile.missing-files` | `books:edit` | |
| `books.repairs.duplicate-copies` | | reasonStartCarriesHEAD |
| `books.maintenance.purge-deleted` | | reasonSettingsRoute |
| `core.storage.census` | | reasonPendingCoreGates |
| `core.tasks.prune` | | reasonCoreNotInClass |

**The 120 kinds not yet registered.** P7 completeness fails the boot, and
Describe fails CI, for any registered kind without a row. The PR that registers a
kind therefore adds its row in the same change. F5-18's t7 worker records each new
kind's HEAD start route in the dump format as it builds the kind. That record decides
the row:

- `books:scan` where HEAD's fresh start needed `scan.trigger` and the native Start
  does not carry it;
- `books:edit` likewise for `library.edit_metadata`;
- otherwise `None` with the matching reason.

An ABO unit test cross-checks the table against `taskLedgerKinds` and the static core
list, so the failure shows up before a boot.

**Other apps (ruling Q1).** core's `examples/hello` and the `coretest` harness's
default app carry a table: one `None` row, with a reason, for each kind they register
(for `hello`, "example kind; no app scope exists to floor it"). The harness lets a
test pass its own rows.

## 9. Cells, each with a mutant

The core cells use Batman fixtures: module `gotham`, kinds `gotham.sweep` (floored)
and `gotham.patrol` (not floored), floor scope `gotham:watch`, AuthRequired scope
`gotham:vault`. The ABO cells use real kinds.

| # | Cell | Mutant that must FAIL it |
|---|---|---|
| C1 | `permitStart`, session user with Start, without floor → typed error, `Missing == gotham:watch`, `errors.Is(ErrNotPermitted)` | delete the floor check in `permitStart` |
| C2 | same user with Start + floor → starts | invert the floor test / always refuse |
| C3 | API-key actor (`token`) with Start only → refused; with both → starts | gate the floor on `actor.AuthMethod == "session"` |
| C4 | `ModuleClient.Start` inside a request (P4) → refused | skip the floor when ctx carries the module key |
| C5a | `startRun`: 403 `permission_denied`, `required_permission: gotham:watch`, `Denied` record `core.task.start` | remove the handler check (the executor's answer has no `required_permission`, no record) |
| C5b | `startRun`: the body names the floor scope, not Start's | set `Required = Perms.Start.String()` |
| C5c | `startRun`, short of **Start** → 403 plus a `Denied` record naming `Perms.Start` (ruling Q6) | audit floor refusals only |
| C6 | `startRun` order: short of Start → Start's answer; Start held, floor missing, `OwnerRouteOnly` kind → floor answer, not `owner_route_only` | move the floor check after `:102-106` |
| C7a | `approveRun` accept, Approve + Start held, floor missing → 403 naming `gotham:watch` + `Denied` | remove the approve pre-check |
| C7b | direct `Executor.Approve` (no handler) → typed error | remove the floor from `permitStart` (C1's mutant, via the apply path) |
| C8 | `approveRun` **reject** without the floor → succeeds | apply the floor to reject |
| C9 | `can_start` / `can_approve`: false without the floor, true with it (ruling Q3) | drop the floor from `definitionView` |
| C10 | (Executor-level, since P7 row 11 forbids a floored member at boot.) User starts a window whose member is floored, holding the members' Start but not the floor → refused, naming the member and its floor scope; holding both → starts | drop the floor from `permitWindow` |
| C11a | Scheduler (`schedule` origin) starts a floored scheduled kind → starts. An executor-level cell, since P7 row 11 refuses this kind at boot. | judge the floor whatever the recorded origin |
| C11b | Outbox (`outbox` origin) `ConsumeIntoTask` of a floored kind → starts; P7 `CheckOutboxStart` passes | same |
| C11c | Parent with a system origin, `rc.Enqueue` of a floored child, in the same module and, separately, in another module through `TaskStarts` (both record `child:<run>`) → starts | same |
| C11d | Core-service `StartIn` through B1 1c's `ServiceStager` (`service:<module>:<run>`) of a floored kind → starts. Before 1c, a plain `StartIn` of it is refused at step 4′ (section 4.1). | same; and separately, treat a plain `StartIn` as a system origin |
| C11e | Scheduled window run (`schedule`) starts a floored member → starts (executor-level, as C11a) | same |
| C12a | User parent, `rc.Enqueue` of a floored child whose floor ⊆ parent's AllOf Start ∪ parent's floor → starts; not ⊆ → refused, naming the child (ruling D1(i)) | let children inherit (no check); separately, read the child's own origin (`""`) instead of the parent's |
| C12b | ABO: every known parent → child enqueue pair is covered: the 3 `.batch` children; lsh-index-build → `acoustid.fingerprint-rescan` once lsh-index-build is registered; the dedup and group-6 children | change a child's row to a floor its parent does not carry |
| C12c | Route parent (`route:<name>`), floored child covered by `RouteStarts[name].Req` → starts; not covered → refused; parent's origin names an arm the parent's kind no longer declares → refused. **Owner:** whichever of the #5087 build and F5-18's RouteStarts PR lands second. | fall back to the user-parent rule on a missing arm |
| C13a | Holder of Cancel / Start but not the floor cancels and discards a floored run | fold the floor into `Perms.Start` at registration (the hybrid) |
| C13b | Holder of Approve / Start but not the floor decides resume, finish and drop | same, and separately: add the floor to `Decide` |
| C14a | P7: a registered kind with no row → boot fails naming it (and every other missing kind); **no table at all** with registered kinds → boot fails the same way (ruling Q1); `examples/hello` and the `coretest` default boot clean | skip completeness; separately, arm completeness only when the field is non-nil |
| C14b | P7: a row for an unknown kind; a window-kind row; a duplicate; both or neither of Need/None → each refused | delete each rule (one mutant each) |
| C14c | P7: rows naming conditional core kinds, flip on with no interim backend, and under Describe → no failure | build "known" from the registered kinds only |
| C14d | P7: a floored kind that declares a `Schedule` → refused (ruling Q4) | delete row 11 |
| C15 | P7: AnyOf; Public; AnyAuthenticated; `core:admin`; a `core:*` scope; an unregistered scope; no catalog; Sensitive; Confining → each refused | delete each rule (one mutant each) |
| C16 | `core:admin` principal passes a floored start | judge the floor by literal membership instead of `Has` |
| C17a | Auth-off, Start = AllOf(`gotham:vault`) (AuthRequired-only), floor = AllOf(`gotham:watch`) → refused | judge `Satisfies(AllOf(Start ∪ floor))` |
| C17b | Auth-off, floor = AllOf(`gotham:vault`) → refused with 403 `interactive_required` | answer auth-off with `permission_denied` + scope / admit it |
| C17c | Auth-off, ABO floor `books:scan` → passes (HEAD parity) | add `books:scan` to the AuthRequired set in the fixture catalog |
| C18 | SEC-9: a view-class Start with a manage-class floor is still refused without `StartableByViewers` | let the floor satisfy SEC-9 |
| C19a | ABO: a native custom role holding exactly the settings.manage expansion (8 scopes) → `books.maintenance.title-repair` refused, 403 `required_permission: books:scan` | change that kind's row to `None` |
| C19b | ABO: the same role + `books:scan` → 202 | make the floor `AllOf(books:scan, books:edit)` |
| C19c | ABO: settings role without `books:edit` → `books.repairs.reconcile.missing-files` refused naming `books:edit` | drop the class-C row |
| C20 | ABO table: kinds == `taskLedgerKinds` ∪ static core list; every class A-C kind (except user-merge) floored as above; class D and every non-class kind `None` | delete a row; add `books:scan` to a non-class kind (narrowing against HEAD) |
| C21 | ABO: `books.Options` sets the field with the flip off and on, and both boots pass P7 | gate the field on the flip |
| C22a | `TestStartFloorForgedSystemActorRefused` (core): a no-principal `Client.Start` of `gotham.sweep` with a forged `Actor{System: "gotham"}` → refused at step 4′ | **key the skip on `Actor.System`** (the start passes, so the cell FAILs); separately, drop step 4′ and judge against `systemChecker` (still refused here, so C22b is the cell that kills it) |
| C22b | `TestBooksStartFloorForgedBooksActorRefused` (ABO, required by amendment 2): a no-principal `Client.Start` of a `books:scan`-floored books kind (`books.maintenance.title-repair`) with a forged `Actor{System: "books"}` → refused, `Missing == books:scan` | **key the skip on `Actor.System`** → FAIL; **drop step 4′** (the `books` system actor holds `books:scan`, so it passes) → FAIL |
| C23 | `TestStartFloorNoCheckerNoOriginRefused`: a no-principal `Client.Start` of `gotham.sweep` naming a person (P8) → refused, `Missing == gotham:watch` | **key the skip on "checker absent"** (the start passes, so the cell FAILs) |
| C24 | Imported origins (section 4.6): an import with each origin spelling, `route:<name>` included, is refused; a seeded person's run with a forged `Origin: "schedule"` enqueues `gotham.sweep` → judged as a user parent and refused when not covered | treat a stored system spelling as a grant regardless of the actor |
| C25 | Route start (`route:<name>`) by a holder of the arm's `Req` who lacks `books:scan` (ABO) / `gotham:watch` (core) → admitted. **Owner:** whichever of the #5087 build and F5-18's RouteStarts PR lands second; that PR adds the cell. | apply the floor to route origins |
| C26 | Defence in depth (section 6.4): `approveRun` accept, and direct `Executor.Approve`, on a plan run seeded with `Origin: "route:<name>"` → refused, even when the approver holds Start, the floor and the arm's `Req`. F5-18 owns the P7 cell that makes this unreachable (`RouteStarts` and `Approval` exclusive). | judge the route-origin plan's apply on Start plus floor, or on the arm's `Req` |

## 10. Cost per file

| File | Change | Estimate |
|---|---|---|
| `core/tasks/corequirement.go` (new) + test | type, sentinels, validator | 0.4 d |
| `core/app/options.go`, `core/app/app.go` + test | field, `kernelConfig` copy | 0.1 d |
| `core/module/validation.go` | `ProblemStartCoRequirement` | < 0.1 d |
| `core/kernel/kernel.go`, `tasks_checks.go`, `core_kinds.go` + tests | Config field; `startCoRequirementProblems` (rows 1-11, completeness always armed); `CoreTaskKinds()`; window exemption | 0.55 d |
| `core/kernel/tasks.go` | build the map; pass it to the executor and taskhttp | 0.1 d |
| `core/internal/executor/options.go`, `executor.go`, `start.go`, `errors.go` + tests | Options field; `New` check; origin-keyed floor step in `permitStart` (steps 1-6) and `permitWindow`; typed error; cells C1-C4, C7b, C10-C11, C13, C16-C17, C22a, C23-C24, C26 | 0.75 d |
| `executor/start.go` / `attempt.go` + tests | D1(i): coverage by the parent's admitted requirement, read from the parent's origin; C12a (C12c with RouteStarts) | 0.3 d |
| `core/internal/taskhttp/routes.go`, `start.go`, `control.go`, `definitions.go`, `problem.go` + tests | Deps field; `startRun` / `approveRun` pre-checks + `Denied` for floor **and** Start refusals (Q6); `can_*`; `mapError` | 0.6 d |
| `core/coretest/harness.go`, `core/examples/hello` | rows option plus a default `None` table; `hello`'s `None` rows (Q1) | 0.1 d |
| **Core subtotal** | | **≈ 2.95 d** |
| `internal/books/task_start_corequirements.go` (new) | 141 rows + reason constants | 0.3 d |
| `internal/books/options.go` + `task_start_corequirements_test.go` | unconditional field; C12b pair coverage, C19-C21, C22b | 0.45 d |
| **ABO subtotal** | | **≈ 0.75 d** |
| Later | OpenAPI extension on `startTaskRun` when F2-16 mounts it; one row per new kind | 0.1 d + minutes per kind |

## 11. Risks

1. **B1 is provisional.** The skip reads B1's recorded origin at 18a4c5f76, before
   B1's deep review and before commit 1c (`service:`). Line numbers and the origin
   spellings must be re-pinned when B1 lands on -r2. If B1 renames or adds an origin,
   section 4.1 step 1 and cells C11a-e change with it.
2. **The importer refusal is a build dependency.** Two imported shapes would grant
   through a stored origin (section 4.6). A run with both a system actor and a system
   origin would let its children skip the floor. A person's run carrying a declared
   `route:<name>` would cover its children with the arm's `Req`. The floor build
   must not land before the importer refusal.
3. **Steps 4′ and 6 refuse what B1's Start admits at 18a4c5f76.** A no-principal
   `Client.Start` with no origin passes B1's Start there (B1 `start.go:251-254`), but
   it is refused by the floor. Any kernel-internal or test caller that starts a
   floored kind that way breaks. None exists among the ABO class kinds at 9ae4c764b,
   since no ABO caller of `tasks.Client` exists (section 4.2, P4). B1 aligns its
   Start to the same refusals after listing its real callers (ruling, amendment 2).
   Until it does, Start and floor disagree on these shapes for floored kinds only.
4. **Why step 4′ is needed on ABO.** Without it, a forged `books` system actor would
   pass the `books:scan` floor.
   - Step 4 judges against `systemChecker(m)`, and `systemPerms` is the union of the
     module's kinds' Starts (B1 `start.go:311-341`).
   - `books` kinds name `books:scan` in their Start. The t7 converter maps HEAD's
     `scan.trigger` to `books:scan` (`internal/server/kinds_t7.go:721`, kinds prefixed
     `books.` at `:43`). HEAD defs such as `library_core_ops.go:134` declare
     `scan.trigger`, and a library.view-only list keeps
     `AllOf(books:scan, books:view)` (`:739`).
   - Step 4′ refuses the forged shape (system actor, no origin, no checker) before
     any grant is consulted. C22b pins that on a real `books:scan` kind.
   - The residue is a `ModuleClient` start outside a request (step 4). It is judged
     against the module's own grants, the same reach B1's Start gives it.
5. **D1(i) can narrow where rows disagree.** A child whose floor its parent's
   admitted requirement does not literally name is refused, where HEAD admitted it
   (HEAD ran no per-child check, section 4.4). C12b lists every known pair at boot,
   so the row decision is made in the PR that registers the parent.
6. **taskhttp is unmounted.** P1-P3 are unit-level until F2-16. Until then the only
   live enforcement is `permitStart`, for P4, P5 and P7.
7. **Two checks on approve.** The handler pre-check and `permitStart` can drift.
   C7a and C7b pin both.
8. **Completeness couples core to the app.** A core PR that registers a new core
   kind (`core.backup.*`, `core.updater.*` when they register) fails ABO's boot
   until ABO's row lands. This is intended, and it is the same repo, so the same PR
   adds the row.
9. **Owner-route answer shape.** An ABO owner route that calls `Client.Start` must
   map `*StartCoRequirementError`. Otherwise the floor answers with a generic 403
   (`tasks.actor_not_permitted`).
10. **Class D ships without a floor.** Census and release-holds keep the native Start
    alone (`None`, `reasonPendingCoreGates`) until Ruling 1's core gates PR settles
    them (ruling Q9). Until then they are short of HEAD's `books:*` and `core:*`
    residue (section 2).
11. **Describe sees module kinds only.** A missing core-kind row fails a real boot,
    not CI's describe. C14c and an ABO unit test (C20) close that.
12. **Route arms depend on F5-18's proof.** The floor skips `route:<name>` on the
    premise that each arm's `Req` equals HEAD's route requirement. An arm wider than
    HEAD would widen with no floor to catch it. F5-18 owns that proof, per arm.

## 12. Alternatives

- **The hybrid** folds `books:scan` (`books:edit`) into each kind's `Perms.Start` and
  sets `Perms.Approve` to the settings requirement. It changes the field that four
  other rules read:
  - the cancel fallback (`mayCancel`, `control.go:202-205`), which would need a
    `Perms.Cancel` on all 64 kinds as well;
  - both decide fallbacks;
  - the module system actor's `systemPerms` union (`start.go:321-349`), which would
    start holding `books:scan` and change the SEC2-15 surface;
  - the window member check.

  It is also 64 per-kind edits of two or three fields each. It still cannot reach
  the 2 core kinds, because core cannot name `books:*`, so it needs (c) or (b')
  anyway.
- **(b')** re-points the one surviving v2 route. The kinds then disappear from the
  generic API (`can_start` false), core must make its 2 kinds `OwnerRouteOnly`, and
  only that one HTTP path is gated: `ModuleClient` starts and approve are not. No
  completeness check stops the next kind from forgetting.
- **(c)** is one mechanism, outside `Perms`, judged in one function, and complete by
  construction.

## 13. Rulings log (2026-11-28) and what remains

| Item | Ruling | Where applied |
|---|---|---|
| D1 (enqueue) | Variant (i), on the condition that HEAD ran no per-child check. HEAD ran none (section 4.4), so (i) stands. Coverage is by the parent's **admitted** requirement, read from the parent's origin (F5-18 addenda). | 1, 4.1 step 3, 4.4, C12a-c |
| D2 (windows judged) | Accepted. | 4.1, C10 |
| Q1 | The table is required whenever tasks boot; `hello` gets `None` rows. | 3.3, 3.4 rows 9-10, 8, C14a, C21 |
| Q3 | `can_approve` includes the floor; reject stays open. | 4.3, C8, C9 |
| Q4 | P7 refuses a floored kind that declares a `Schedule`. | 3.4 row 11, C14d |
| Q6 | A `Denied` record on `startRun` Start refusals too. | 5, C5c |
| Q7 | Answered by the F5-18 lead: the skip is keyed on the recorded origin, never on the actor or on checker presence. | 4.1, 6.3, C22, C23 |
| Q8 | Out of scope. The F5-18 lead restores `books:view` on the 3 Repairs kinds' `View` (`internal/repairs/kinds.go:194`). | 6.4 |
| Q9 | Class D waits for Ruling 1's core gates PR; the #5087 reviewer enumerates it. | 8 |
| No checker, no origin (amendment 2) | Refused (step 6); B1 aligns its Start after listing its callers. | 4.1 step 6, risk 3, C23 |
| Step 4′ (amendment 2) | A system actor with no recorded origin and no checker is refused; B1's Start applies the same rule. The cell covers a books kind. | 4.1 step 4′, 4.2 P4c, risk 4, C22a-b |
| Approve of a route-started plan (amendment 2) | Unreachable: F5-18's P7 makes `RouteStarts` and `Approval` exclusive, and F5-18 owns that cell. A defence-in-depth branch refuses it. Every apply is judged on Start plus floor against the approver. | 4.3, 6.4, C26 |
| Class D reason; nil table (amendment 2) | Confirmed: class D gets `None` rows with "core scopes handled by the core gates PR"; a nil table is an empty one. | 3.4 row 10, 8 |
| Origins | `schedule`, `outbox`, `child:<run>`, `service:<module>:<run>` skip; `route:<name>` skips and is judged on the arm's `Req`; imported origins grant nothing. | 4.1, 4.6, C24, C25 |

**Remaining:**

1. **Re-pin:** confirm the `service:` spelling and the `ServiceStager` handle when B1
   1c is pushed, and re-pin every B1 line when B1 lands on -r2. Section 4.2 S5 and
   cell C11d assume them.

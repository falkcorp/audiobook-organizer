<!-- file: docs/plans/platform-core/task-start-app-corequirement-design.md -->
<!-- version: 1.5.1 -->
<!-- guid: b87e569b-e3b4-4bd0-9fb1-e7e465d2b3a7 -->
<!-- last-edited: 2026-11-28 -->

# App co-requirement on task Start (option (c)): design

Status: design only. This note changes no code. The owner answered items 20 and 24
on 2026-11-28 at about 12:30 EST: **require both** (section 2.1). The build goes
ahead on option (c). It waits for B1's R1 to land on B1's tip. It does not wait for
B1's R2 (ruling D6), and it does not wait for F5-18 ordering promise 15 (ruling
R-c, section 4.7).

## Code basis

| What | Ref |
|---|---|
| HEAD (behaviour to keep) | `origin/main` 5f35012b9 |
| F5-18 tasks flip | `agent/platform-core-f5-18-flip-r2` 40fa27eb2 |
| F5-18 B1 fix set: **the basis of this note** | `agent/platform-core-f5-18-b1-fixset` 2c2eb3713. B1's R1 and R2 are **not** on it: `start.go:254` still reads `s.who != nil && !s.who.Satisfies(d.c.Perms.Start)`. |
| F5-18 B1 fix set, first read | `agent/platform-core-f5-18-b1-fixset` 9ae4c764b (only for the re-pins in section 13) |
| W6 precedent | PR #5086 at ade73714e (`agent/platform-core-w6-app-corequirement`) |
| F5-18 RouteStarts | RouteStarts brief v0.5.0. Not in code at 2c2eb3713: `core/tasks/perms.go` has no `RouteStarts` field. |

Every `file:line` below is at 2c2eb3713 unless it is marked HEAD or W6.
`start.go` is unchanged from 18a4c5f76 to 2c2eb3713, so the earlier `start.go`
cites hold; the `origin.go`, kernel and importer cites are re-pinned (section 13).

**Amendment 1.2.0 (2026-11-28).** This revision applies the coordinator's rulings
on the open questions and the F5-18 lead's origin details. The floor skip is now
keyed on B1's **recorded start origin** (section 4.1). Earlier revisions keyed it on
the actor and on whether a request checker was present. That had two holes:

- a no-principal `Client.Start` takes `req.Actor` as given (`start.go:119-126`), so
  module code could forge `Actor{System: "books"}`;
- a start with no checker skipped the floor entirely.

**Amendment 2 (1.3.0, 2026-11-28).** This revision applies three more coordinator
rulings:

- step 6 (no checker, no origin) refuses;
- step 4′ refuses a system actor with no origin and no checker;
- a route-origin plan at approve is unreachable, with a branch that fails closed.

**Amendment 3 (1.4.0, 2026-11-28).** This revision applies:

- the owner's ruling on items 20 and 24 (section 2.1);
- coordinator rulings D1-D6:
  - D1: step 4′ is a floor-only refusal;
  - D2: class D is floored;
  - D3: only the 10 dual-arm cases and the window narrow;
  - D4: depth-2 parents keep variant (i);
  - D5: the `service:` skip requires the stage's declaration;
  - D6: the build does not wait on R2;
- the unified start rule (ruled 13:10 EST) and the `relay-nudge` origin;
- a re-pin of every cite to B1 2c2eb3713.

Revision 1.4.1 corrects cross-references, cites and cell fixtures in that
amendment. It changes no ruling.

**Amendment 4 (1.5.0, 2026-11-28 14:58 EST; R-a applied in 1.5.1).** This revision
applies the coordinator's rulings R-a, R-b (i), R-b (ii) and R-c, and the F5-18 news
below.

- R-a: the row totals are accepted as D2's intended effect: 65 floors and 76 `None`
  out of 141, or 66 and 75 if C30 fails. The earlier "0 of 141 rows change" predated
  D2 and is corrected in sections 2 and 2.1.

- R-b (i): the core gates PR also takes census's six other core scopes, by the same
  rule it applies to release-holds, with a cell (C31). Risk 10's census half is
  closed, and census's residue has an owner (section 2, class D).
- R-b (ii): batch-poll's `None` is accepted **only** with cell C30, which proves
  that, under the flip, batch-poll has no route arm and no generic-route start. If
  either cannot be proven, batch-poll gets a floor instead (section 8). The core
  row count is now conditional: 2 floors and 5 `None`, or 3 floors and 4 `None`.
- R-c: the build does not wait for F5-18 ordering promise 15 (the restore staging
  refusal). The C24 part that depends on it fails until promise 15 lands
  (sections 4.6, 4.7).
- F5-18 news: the owner refused a guard exemption for the schedule kit, and
  `Enqueues` becomes a declared field in `tasks.Common`. Section 4.4 and the
  enqueue rule now say that child admission is a declared `tasks.Common` field, and
  that B1 is re-pinned when R1 lands. This note never assumed a guard exemption for
  schedule kits (a grep of the note for "kit", "guard" and "exempt" finds none), so
  there is nothing to correct on that point. The change is flagged here.
- Scope: R-b (i) moves census's core work into the core gates PR (section 10).

The rulings log is section 13.

**B1's origin, as read at 2c2eb3713:**

- `starter.origin` (`core/internal/executor/start.go:37`) is unexported.
- Only `startIn` fills it (`start.go:85-101`). It takes the origin from a handle
  minted in `origin.go`:
  - `ScheduleStager` (`origin.go:200-206`);
  - `ServiceStager` (`:216-228`);
  - `OutboxRuns` (`:232-238`);
  - all through `stagerHandle.StartIn` (`:138-152`).
- `Client.Start` builds `starter{who: who}` with no origin (`start.go:61`), and the
  plain `StartIn` passes none (`start.go:79-80`).
- An `rc.Enqueue` carries the parent run's recorded origin as `parentOrigin`
  (`attempt.go:345`). The child runs as the parent run's recorded actor
  (`attempt.go:327`), and no option may change it (`attempt.go:335-337`).
- `recordOrigin` (`origin.go:120-128`) writes `RunRecord.Origin` (`start.go:210,508`).
- The recorded spellings are `schedule`, `outbox`, `child:<parent run>` and
  `service:<service>:<core run>` (`origin.go:61-66,69-79`).
- `systemOrigin` (`origin.go:85-87`) is true for the first three only. It leaves
  out `service:` on purpose, so the children of a staged run record `""`
  (`origin.go:124`).
- A service stage keeps its origin only when it is made from a run of core. Outside
  one, the origin is dropped (`origin.go:140-150`).
- Two origins are not in code at 2c2eb3713:
  - `route:<name>` (F5-18 RouteStarts);
  - `relay-nudge`, which the outbox relay's nudge will carry. Its handle is minted
    beside `OutboxRuns` (`origin.go:232`), and the minter list is
    `core/archtest/systemstart_minters.go:30`.
- The importer refuses any non-empty `Origin` (`core/tasks/importer.go:97-99`;
  `core/tasks/importer_origin_test.go`).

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
- **Where it runs.** It is enforced in one place, a separate executor function
  `permitFloor`. `prepare` calls it right after the existing Start judgement
  (`permitStart`), through a small wrapper (section 4.1).
- **What it is keyed on.** It applies to every start that has no floor-skipping
  origin. The skip is a named predicate over B1's recorded origin, `recordOrigin`:
  - `schedule`;
  - `outbox`;
  - `child:<run>`;
  - `service:<service>:<core run>`, only when B1's declaration conditions hold
    (ruling D5);
  - `relay-nudge`, only for its own kind.

  The skip is never keyed on `Actor.System`, and never on whether a checker is
  present. With no skip origin:
  - a child is judged against its parent's admitted requirement (below);
  - a module system actor **with a checker** (a `ModuleClient` start outside a
    request) is judged against the system grants of the actor's module, as Start is;
  - a system actor with no checker is refused by the floor's own step 4′. At
    2c2eb3713 that is **stricter than Start** (ruling D1(a)). Once B1's R1 and R2
    land, Start refuses that shape first;
  - any other start with no checker is refused (step 6). Once R1 lands, Start
    refuses it first (section 4.1, steps 3-6).
- `route:<name>` (F5-18 RouteStarts) skips the floor for the **6 kept arms only**.
  That start is judged on its arm's `Req` alone. The owner dropped the settings arms
  and the window arm (section 2.1).
- An imported row cannot carry an origin, because the importer refuses one. The
  restore path's staging refusal is an ordering promise (section 4.6).
- The task HTTP handlers check the floor again before calling the executor, for the
  answer's shape only. The refusal is a 403 `permission_denied` whose
  `required_permission` names the missing floor scope, plus a `Denied` audit record.
  Start refusals at `startRun` get one too (ruling Q6). `can_start` and
  `can_approve` report false when the floor fails (ruling Q3; reject stays open).
- It never applies to cancel, discard, resume, finish, decide or reject.
- **Windows.** The window's start is judged natively, on `core:tasks.manage` plus
  every member's Start (`permitWindow`). Under the flip, HEAD's settings-only
  `POST /maintenance-window/run` is refused; the owner ruled that narrowing. The
  member-floor loop in `permitWindow` stays as defence in depth.
- **Enqueue (ruling D1, variant (i)).** A child started under a parent that has no
  skip origin is admitted only when its floor is covered by the parent's **admitted
  requirement**:
  - for a user-started parent, `Perms.Start` plus the floor;
  - for a `route:<name>` parent, the arm's `Req` (fail closed when the arm is
    missing);
  - for a module system actor parent, the actor's module grants;
  - for a `relay-nudge` parent, nothing.

  HEAD ran no per-child permission check (section 4.4), so (i) is equal to HEAD or
  stricter. At depth 2 it equals HEAD (ruling D4(i), section 4.4).
- P7 boot validation follows W6: AllOf only, registered app scopes, no core scope,
  no Sensitive or Confining scope, a known kind, no duplicates. It also refuses a
  floored kind with a `Schedule`, and it checks **completeness**. The table is
  **required whenever tasks boot** (ruling Q1). Boot fails naming every registered
  kind that has no row.
- **ABO's table.** It has 134 `books.*` rows: 60 `books:scan`, 3 `books:edit` and 71
  `None`. It also has 7 core rows:
  - class D (census, release-holds) is floored at `AllOf(books:scan,
    books:settings.manage)` (ruling D2);
  - the other 5 are `None`;
  - batch-poll's `None` names its residue, and it holds only while cell C30 proves
    batch-poll has no route arm and no generic-route start (ruling R-b (ii)). If it
    cannot, batch-poll takes a floor and the core rows are 3 floors and 4 `None`.

  `core.window.<name>` kinds take core's built-in exemption. The 50 settings-route
  kinds are `None`, and cell C19d derives that from the HEAD oracle (ruling D3).
- Cost: core about 3.3 days, ABO about 0.75 day. The 120 kinds not yet registered get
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
core kind is in it. `internal/books/task_ledger_kinds.go` still lists 134 kinds at
2c2eb3713, unchanged since 40fa27eb2. The class is:

| Group | Kinds | HEAD scope the native Start drops |
|---|---|---|
| A: ABO kinds whose HEAD start was ops v2 / v3 (`scan.trigger`) | 58 | `books:scan` |
| B: native-only batch children (`batch_children.go:120,209,434`) | 3 | `books:scan` (their parent's) |
| C: Repairs kinds (`internal/repairs/kinds.go:194`) | 3 | `books:edit` |
| D: core kinds `core.integrations.release-holds` (Start `rbac.OperatorRequirement()`, `core/integrations/providerhttp/holds.go:68`) and `core.storage.census` (Start `core:system.manage`, `core/internal/storagetasks/kinds.go:199`) | 2 | `books:scan` and `books:settings.manage`; for census, also the six other `core:*` members of the settings.manage expansion (restored by the core gates PR, ruling R-b (i)) |

**Class C, verified at HEAD.** HEAD gated the Repairs plan and apply POSTs at
`library.edit_metadata` on the route (HEAD `internal/server/wire_repairs_routes.go:30-56`).
The handler then also checked each fixer's own permission: settings.manage for
reconcile.missing-files (HEAD `plugins/maintenance/reconcile_fixer.go:200`), and
users.manage for audible-read-status (`audible_read_status_fixer.go:166`) and for
master-list-import (`master_list_import_fixer.go:142`). The native Start keeps only
the fixer's permission, so `books:edit` is the scope that was dropped. The
`/master-lists` routes' own gate (users.manage, roles.view, books:admin.view) belongs
to those routes, not to the fixer.

**Class D, traced at HEAD (ruling D2).**

- The kinds come from HEAD's `maintenance.throttle-reset` and
  `maintenance.db-census-exact` (HEAD
  `internal/books/cutover/kindrename/map_gen.go:243,147`). Neither HEAD def
  declares `Permissions` (HEAD `internal/plugins/maintenance/throttle_reset.go`,
  `db_census_exact.go`).
- HEAD's fresh start was `POST /operations/v2`:
  - the route asked `scan.trigger` (HEAD `internal/server/wire_operations_routes.go:40`);
  - the def check defaulted an empty list to settings.manage (HEAD
    `internal/server/handlers/operations_v2.go:794-797`).
- HEAD's settings.manage atom grants the seven core scopes plus
  `books:settings.manage` (`internal/books/atoms.go:73`).
- `rbac.OperatorRequirement()` names the seven core scopes and, on purpose, not the
  app's scope (`core/rbac/operator.go`).

So release-holds' residue is `books:scan` plus `books:settings.manage`. Both are app
scopes, so a floor restores both. Census's Start is still `core:system.manage` alone.
A floor restores its two app scopes. The six other core scopes cannot be restored by a
floor, because a floor may not name a `core:*` scope (section 3.4, row 6).

**Ruling R-b (i) (2026-11-28 14:58 EST).** Ruling 1's core gates PR also takes
census's six other core scopes, by the same rule it applies to release-holds. Census's
Start becomes the full seven-scope settings.manage expansion once that PR lands. So
census's core residue has an owner: the core gates PR, which carries cell C31 (a
holder of `core:system.manage` alone is refused). Risk 10 is closed for census.

`books:settings.manage` is a declared catalog scope (`internal/books/atoms.go:73`,
`identity_declarations.go:71-84`). It is not Sensitive, Confining or AuthRequired
(`identity_declarations.go:93-104`), so P7 rows 7 and 8 accept it. Its only special
treatment is that no `DefaultGrants` may name it (`core/rbac/service.go:39,392`),
which does not touch a floor. Auth-off holds it, as auth-off held HEAD's
settings.manage.

That is **64 ABO + 2 core = 66**. The sizing's phrase "66 of the 134 registered
kinds" counts the 2 core kinds inside the 66, although they are not among the 134
dump rows. The brief's phrase "the 66 class kinds plus the 2 core kinds" counts them
twice. This note uses 64 + 2.

That leaves **70 ABO kinds outside the class**:

- 20 Repairs kinds whose Start already names `books:edit`;
- 50 kinds whose HEAD start was settings-gated (35 manual, 15 scheduled).

HEAD's only fresh start of the 50 was settings-gated: either `POST /tasks/:name/run`,
which is refused under the flip, or the schedule. The native Start names that
expansion in full. It becomes the start path once the generic route is mounted. The
ruling on items 20 and 24 does not reach these kinds (ruling D3).

The 10 kinds whose settings arm the owner dropped (section 2.1) are among the 120
kinds not yet registered. None of the 13 arm kinds is registered at 2c2eb3713, and
the F5-18 dump and the t7 native-start table share no kind. So the items 20/24
ruling changes **0 rows**. That count predated D2: D2 floors census and
release-holds, which gives 65 floors and 76 `None` out of 141 (66 and 75 if C30
fails, ruling R-a).

### 2.1 Owner ruling, items 20/24 (2026-11-28, about 12:30 EST)

**Require both.** Starting the settings-arm jobs needs settings **and** "trigger
scans". The owner approved this narrowing for settings-only holders, on those kinds
and on the window. Every other parity rule stands.

- **Dropped: the settings-only start arm on each of these.**
  - `POST /tasks/:name/run` for organize, scan, scan-full, reconcile.scan,
    refresh-relative-dynamic, series-normalize, author-scan, series-prune and
    candidate-fetch. Under the flip it is refused for every name, with a named
    error;
  - `POST /import-paths` for folder-auto-scan. Adding an import path keeps HEAD's
    gate and still succeeds. Its auto-scan, if one is started, is an ordinary request
    start judged on `books:scan`, with no arm;
  - `POST /maintenance-window/run`, refused under the flip with a named error. The
    window starts natively, on `core:tasks.manage` plus every member's Start
    (`permitWindow`).
- **Kept: 6 arms over 6 HEAD routes**, each with its HEAD gate:

  | Arm | HEAD route | HEAD gate | HEAD file:line |
  |---|---|---|---|
  | itunes.import | `POST /itunes/import` | `library.edit_metadata` | `internal/server/wire_media_routes.go:40` |
  | candidate-fetch | `POST /metadata/batch-fetch-candidates` | `library.edit_metadata` | `internal/server/server_lifecycle.go:3127` |
  | openlibrary.download | `POST /openlibrary/download` | `integrations.manage` | `server_lifecycle.go:3161` |
  | openlibrary.import | `POST /openlibrary/import` | `integrations.manage` | `server_lifecycle.go:3162` |
  | author-scan | `POST /authors/duplicates/refresh` | `library.edit_metadata` | `internal/server/wire_dedup_routes.go:104` |
  | series-prune | `POST /series/prune` | `library.edit_metadata` | `wire_dedup_routes.go:130` |

- **Native Starts are unchanged.** The 5 scan kinds keep `books:scan`, and group B
  keeps its fixed Starts. The window keeps `core:tasks.manage` plus `permitWindow`.
  These Starts already require "trigger scans", or every member's Start for the
  window, which is the owner's rule.
- **Rows.** The items 20/24 ruling changes 0 rows (above); the 65/76 totals come
  from D2 (66/75 if C30 fails). The rule for a dropped-arm kind's row,
  when it registers, is in section 8.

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
  `kernel/tasks_checks.go:105,189`), and an app cannot reach core's Registrar
  (`kernel/core_kinds.go:116`). Only an app-level table can give
  `core.storage.census` and `core.integrations.release-holds` their
  `AllOf(books:scan, books:settings.manage)` floors (ruling D2).
- **A per-module Registrar field would be the hybrid under another name.** A module
  that can state a floor on its own kind can already state it in `Perms.Start`.
  What (c) adds is that the floor sits *outside* Perms, and that the app reviews one
  table covering every module and core.
- **How core knows the kind set:** it reads what P7 already reads.
  - Registered kinds are `k.taskDefinitions()` (`kernel/tasks_checks.go:86-94`):
    enabled modules' `Registrar.Tasks`, plus core's own entry when the flip is on
    (`kernel/core_kinds.go:59-64,99-117`).
  - Known kinds are registered kinds ∪ every manifest's `TaskLedger`, enabled or
    not (the `taskStartProblems` precedent, `kernel/tasks_checks.go:361-`) ∪ a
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
| Validated at | `Router.Build` → `applyCoRequirements` (W6 `corequirement.go:179-232`) | P7 (rows 1-11): new `k.startCoRequirementProblems()`, called from `taskProblems` next to `taskStartProblems` (`kernel/tasks_checks.go:135`); reported as `module.Problem{Kind: ProblemStartCoRequirement}` (new, `core/module/validation.go`) |
| Handed to | `httpapi.Options.CoRequirements` (W6 `kernel/boot.go:323-329`) | `constructTasks` (`kernel/tasks.go:361-`) builds one validated `map[tasks.Kind]rbac.Requirement` holding floor rows only. It passes the map to `executor.Options.StartCoRequirements` (`tasks.go:376`) and to `taskhttp.Deps.StartCoRequirements` (`tasks.go:432`). |
| Judged by | stage 13, `AuthzRequest.CoPerms`, one `coPermRefusal` per rule after `Perm` (W6 `stage13.go:+142-152`) | `permitFloor` (section 4.1), a separate function run after `permitStart` passes: one more `Satisfies` call |
| Who is judged | every HTTP request on the route | every start with no floor-skipping origin and no declared `route:<name>` arm (section 4.1); never keyed on the actor |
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
| 10 | **Table absent while tasks boot** (ruling Q1): a nil field is an empty table, so row 9 fires for every registered kind. Tasks boot when any kind is registered or a run is stored (`tasksNeeded`, `kernel/tasks.go:157-`), and a fresh start needs a registered definition, so "a registered kind" is the whole trigger. | `ErrStartCoRequirementMissing` | none |
| 11 | **A floored kind that declares a `Schedule`** (ruling Q4). A `core:tasks.manage` holder could otherwise run it on a timer as the system actor, and a window could include it. | `ErrStartCoRequirementSchedule` | none |

- **Catalog for rows 7 and 8:** `k.executorCatalog()` (`kernel/tasks.go:262-`),
  which declares core's scopes and every enabled module's `Manifest.Permissions`.
  AuthRequired is allowed, as in W6, because it only narrows the auth-off principal.
- **Completeness is always armed (ruling Q1).** There is no "only when set" mode. An
  app that registers a kind and gives no table fails boot naming every kind (rows 9
  and 10). An app that registers no kind needs no table. Every app that boots tasks
  carries a table: core's `examples/hello` and the `coretest` harness default get
  `None` rows with reasons for the kinds they register. That is part of the core
  cost (section 10), and so is a kernel test helper for the existing tests that
  build `kernel.Config` directly.
- **Window kinds.** `core.window.<name>` is config-driven
  (`kernel/core_kinds.go:105`, `scheduler.WindowDefinition`). Its start is judged
  against every member's `Perms.Start` (`permitWindow`, `start.go:272-290`). Core
  supplies its row as a built-in, stated reason in the validator, so the row is
  explicit, not a silent default. An app row naming a window kind is refused (row 2),
  so nobody believes such a row does something.
- **Describe** runs P7 (`taskProblems` is pure) but not `registerCoreKinds`. It
  checks completeness over module kinds only, and it accepts core-kind rows through
  `CoreTaskKinds()`. A real boot also checks the core kinds. CI's describe run
  therefore catches a missing row for any new ABO kind.

## 4. Evaluation points

### 4.1 The rule (keyed on the recorded origin)

**Where it runs.** The floor cannot be appended inside `permitStart`
(`start.go:245-258`). That function returns at `start.go:251-253` for every system
actor, so an appended step would never run for one. The build therefore adds:

- `permitFloor(d, actor, s) error`, a pure function of the def, the actor, the
  starter and the floor map;
- a wrapper that runs `permitStart` and then, only if it passed, `permitFloor`.

`prepare` (`start.go:157`) calls the wrapper where it now calls `permitStart`.
`permitFloor` is also the function the direct cells (C22c, C23d) call.

**The P7 checks.** `CheckSystemStart` (`origin.go:290`) and `CheckServiceStart`
(`:310`) call `permitStart`, the Start judgement only, and they keep doing so. If
the build routes them through the wrapper instead, nothing changes, because every
origin they simulate skips the floor:

- `schedule`;
- `outbox`;
- `child:`, since `CheckEnqueue` gives a system actor a `schedule` parent;
- a declared `service:`.

**The named floor-skip predicate (rulings D5 and the addendum).** The build does not reuse
`systemOrigin`. That function answers a different question: may an `rc.Enqueue`
child be the system's? It leaves out `service:`, and it will leave out
`relay-nudge`. The floor gets its own predicate:

```go
// floorSkip reports whether a start's origin exempts it from the app floor.
// r is s.recordOrigin(actor) (origin.go:120-128), the value prepare stores.
func floorSkip(d *def, s starter, r string) bool {
    switch {
    case r == recordedSchedule, r == recordedOutbox:
        return true
    case strings.HasPrefix(r, recordedChild):
        return true
    case strings.HasPrefix(r, recordedService):
        // B1's declaration conditions, the same expression as origin.go:113.
        o := s.origin
        return o.kind == originService && o.declares != nil && o.parentRun != "" && o.declares(d.kind)
    case r == recordedRelayNudge: // when B1 adds it
        return s.origin.kind == originRelayNudge && s.origin.target == d.kind
    }
    return false
}
```

- An undeclared stage still records `service:`, because `recorded()`
  (`origin.go:69-79`) does not consult `declares`. It gets no skip. It is then the
  shape of a system actor with no checker, and step 4′ refuses it (ruling D5).
- `originRelayNudge`, `recordedRelayNudge` and `target` are placeholder names. B1
  chooses the real ones when it mints the handle.
- `relay-nudge` skips only for the kind its handle was minted for. That is the
  relay's own kind, a core kind with a `None` row, so the skip changes nothing today.
  The comparison is with the minted handle's kind, never with the recorded string,
  so the string on any other start grants nothing. If B1 mints `relay-nudge`
  without naming a kind on the origin, the predicate gives no skip (fail closed).
  The relay kind's row is `None`, so nothing breaks. This is the Recommended
  decision from the addendum. Cell C28 pins it. Whichever of the #5087 build and
  B1's `relay-nudge` handle lands second adds this case and C28.
- The predicate reads the recorded origin, plus the starter's own minted origin for
  `service:` and `relay-nudge`. It never reads `Actor.System`, and never whether a
  checker is present.

**The steps,** for a kind with a floor `F` (in order):

1. **`floorSkip` is true: no floor.** These origins are written only through a minted
   handle or a system-origin parent, never from a request (`origin.go:17-37`).
   - `recordOrigin` writes `child:<run>` for a system actor under a system-origin
     parent, with no same-module test (`origin.go:124-125`). The skip therefore covers
     a cross-module child of a system-started run as well, which is intended: no
     person is in that chain.
   - Such a child's Start is still judged. `moduleReach` applies, through
     `TaskStarts` and `systemChecker` (`start.go:246-252,298-308`). Only
     `SystemStart`'s exemption is same-module (`origin.go:116`).
2. **`o` is `route:<name>` and `name` is a declared arm of the kind: no floor.** This
   covers the 6 kept arms only (section 2.1). There is no settings arm and no window
   arm.
   - The start is judged on `Perms.RouteStarts[name].Req` alone, which replaces
     `Perms.Start` for that arm.
   - An origin that names an arm the kind does not declare is refused.
   - This step lands with RouteStarts, in whichever landing order applies
     (section 4.7).
3. **Child: `s.parent != nil`, with no skip origin** (an `rc.Enqueue`). The D1(i)
   coverage rule in section 4.4 applies. It reads the **parent's** recorded origin
   (`s.parentOrigin`, `attempt.go:345`), never the child's.
   - This step runs **before** steps 4-6. An `rc.Enqueue` has `who == nil` and
     carries the parent run's recorded actor, a person's for a user-started parent
     (`attempt.go:327`; an option cannot change it, `:335-337`). Without this
     ordering it would read as step 6.
   - B1's R1 must exempt the same shape.
   - The child's admission is declared through `Enqueues` in `tasks.Common`
     (section 4.4). B1 is re-pinned when R1 lands.
4. **Not a child; the actor is a module system actor; a checker is present.** This
   is a `ModuleClient` call outside a request, which carries `moduleChecker`
   (`module_client.go:44-46`).
   - The floor is judged against `e.systemChecker(actor.System)` (`start.go:347`):
     the **actor's** module.
   - **Why the actor's module:** Start's system branch judges
     `moduleReach(actor.System, …)` (`start.go:251-252`). Those are the grants that
     vouched for this start.
   - Using the kind's module (`d.module`) or the parent's would credit the grants of
     a module that did not make the start, whenever a module starts another module's
     kind through `TaskStarts`.
   - A module system actor holds a floor scope only if one of its module's kinds
     names that scope in its Start (`systemPerms`, `start.go:314-342`).

   **4′. Not a child; a module system actor; no checker: refused (ruling D1(a)).**
   This is the floor's own refusal. It is fail closed, and at 2c2eb3713 it is
   **stricter than Start**.

   It covers three shapes:
   - the forged one: a no-principal `Client.Start` naming `Actor{System: m}`
     (`stamp` keeps `req.Actor`, `start.go:119-126`);
   - a plain `StartIn` with no minted origin (`start.go:79-80,91`);
   - an undeclared service stage (D5), and a `relay-nudge` start of a kind other
     than its own.

   **What Start does with the forged shape, in two states:**
   - **At 2c2eb3713.** It reaches `moduleReach` and `systemChecker`
     (`start.go:251-252,305`). Start admits it on any kind that module `m`'s system
     grants cover. `TestForgedSystemActorIsJudgedOnStartAlone`
     (`core/internal/executor/service_origin_test.go:328-346`) shows it admitted on
     `gotham.runner`. The floor refuses it.
   - **After B1's R1 and R2** (the unified start rule, ruled 2026-11-28 at 13:10
     EST). Start admits a system actor only when the executor vouches for it:
     - a `ModuleClient` checker for the same module;
     - a minted origin;
     - an `rc.Enqueue` parent.

     A bare `{system, X}` with no origin and no checker is refused by Start ("system
     actor with no origin"). Start then refuses it first, and 4′ is defence in
     depth, as step 6 is under R1. R1 and R2 land in one B1 commit, which is not on
     2c2eb3713. The build does not wait for R2 (D6).

   Further points:
   - The refusal is the typed error, with `Missing` = the first scope of `F`.
   - **No legitimate caller is affected:**
     - S1-S3 start through minted handles.
     - S5's handle, `ServiceStager` (`origin.go:216-228`), is in code, but no service
       is wired to it at 2c2eb3713 (`core/kernel/system_start.go:56-61`; F7-09
       wires the AI poll). Its apply kinds carry no floor.
     - A genuine module start outside a request carries `moduleChecker`.
   - **Why it matters on ABO.** Without 4′, a forged `Actor{System: "books"}` would
     pass a `books:scan` floor once any registered books kind names `books:scan` in
     its Start (risk 4).
5. **Not a child; actor not a system actor; a checker is present** (session, API key,
   auth-off, Approve's apply run): `s.who.Satisfies(F)`.
6. **Not a child; actor not a system actor; no checker** (a no-principal
   `Client.Start` naming a person or a zero actor): **refused**, with the typed error
   and `Missing` = the first scope of `F`. Nothing can judge the floor, so it fails
   closed.
   - At 2c2eb3713, Start admits this shape (`s.who != nil && …`, `start.go:254`).
   - Once B1's R1 lands, R1 refuses it inside the Start judgement, before the floor
     runs, with a plain `ErrNotPermitted`. Step 6 then becomes defence in depth.
     Cell C23 is written to hold in both states, and the direct cell C23d pins
     step 6 itself.

**The refusal.** It is a `*StartCoRequirementError{Kind, Missing, AuthOff}` that
unwraps to `ErrNotPermitted`. `AuthOff` is set when the actor's method is the
auth-disabled one. `Missing` depends on the step:

- steps 4 and 5: the first scope of `F`, in declared order, that the judging
  checker's `Has` refuses;
- steps 4′ and 6: the first scope of `F`;
- step 3: the first scope of the child's floor, in declared order, that is not in
  the parent's coverage set (section 4.4).

**Never keyed on `Actor.System` or on checker presence.** A forged
`Actor{System: "books"}` reaches step 4′, not step 1, and is refused. A missing
checker reaches step 3, 4′ or 6, never a skip. Cells C22 and C23 pin both, each with
a mutant (section 9).

**Window kinds.** Under the flip, HEAD's `POST /maintenance-window/run` (HEAD
`wire_operations_routes.go:123`) is refused. The window starts natively, on
`core:tasks.manage` plus every member's Start (`permitWindow`, `start.go:272-290`).
A settings-only holder is refused when a member's Start names `books:scan`. This is
the owner-ruled narrowing (section 2.1).

`permitWindow` runs only for a start with a checker, and for each current member it
requires the member's Start. The same loop also requires the member's floor,
refusing with the typed error and naming the member; this is about 5 lines. It
stays as defence in depth:

- members are always kinds with an enabled `Schedule` (`core/internal/scheduler/window.go:156-`);
- P7 refuses a floored kind with a `Schedule` (row 11).

So no member can carry a floor.

### 4.2 Every start path, and whether the floor applies

| # | Path | Recorded origin / judge | Floor? | file:line | Reachable at 2c2eb3713 |
|---|---|---|---|---|---|
| P1 | Generic route `POST /definitions/{kind}/runs` → `Client.Start` | none; request checker | **yes** (step 5): handler pre-check (section 4.3) + `permitFloor` | `taskhttp/start.go:80-135`; `executor/start.go:53-71` | built, **not mounted**: `kt.server` is assigned at `kernel/tasks.go:448` and never routed. F2-16 mounts it. |
| P2 | Approve accept → apply run → `prepare(modeApprove)` | none (`originNone`, `origin.go:43`); the approving principal's checker | **yes** (step 5): handler pre-check + `permitFloor`; `Executor.Approve` refuses a `route:` plan (section 6.4) | `taskhttp/control.go:185-244`; `executor/control.go:419-498` (apply `prepare` at `:470`) | built, not mounted (same) |
| P3 | Repairs plan (a Preview start) and Repairs approve | as P1 / P2 | **yes** (as P1 / P2) | `internal/repairs/kinds.go:194` | only through P1 / P2. HEAD's opsv3 approver (`internal/server/handlers/opsv3/runs.go:454`) is HEAD's own path, not the executor. |
| P4 | Module `Client.Start` (`Deps.Tasks`, `ModuleClient`) inside a request | none; the request principal wins over the module key | **yes** (step 5) | `executor/module_client.go:38-48,105-111` | yes. No ABO caller of `tasks.Client` exists at this tip (grep of `internal/` and `cmd/`). Future owner routes (F5-18 (i) user-merge) and any re-pointed ops route land here. |
| P4b | `ModuleClient.Start` outside a request | none; module system actor with `moduleChecker` | **yes** (step 4), against `systemChecker(actor.System)` | `module_client.go:44-46` | yes. On a `books:scan`-floored kind it is **refused today**, because no registered books kind names `books:scan` in its Start. It flips to **admitted** on the day such a kind registers (cell C22b). |
| P4c | Forged `Actor{System: m}` through a no-principal `Client.Start`; plain `StartIn` with no minted origin; undeclared service stage | none (or an undeclared `service:`); module system actor, no checker | **refused** (step 4′). At 2c2eb3713 Start admits the forged shape on kinds `m` covers; after R1+R2 Start refuses it first. | `start.go:79-80,119-126,251-252` | yes (no legitimate caller starts a floored kind this way) |
| P5 | Core owner route: `core.diagnostics.export` | none; request checker | **yes** (step 5; its row is `None`, section 8) | `kernel/diagnostics_wire.go:127` | yes. `core.updater.*` would be started the same way (`kernel/updater.go:182`), but no code registers those kinds at this tip: `updater/tasks.go:133-177` defines them and nothing calls them. When they register, completeness requires their rows. |
| P6 | User start of a window kind | none; request checker | **window kind: no row** (core exemption). **Members: yes**, each member's floor in `permitWindow` (section 4.1, defence in depth). | `start.go:272-290` | via P1 |
| P7 | `rc.Enqueue` under a parent with no skip origin (a user, key, route, relay-nudge or no-origin system parent): batch children and every child | child's own is empty; parent's is read | **yes** (step 3): coverage by the parent's admitted requirement (section 4.4) | `attempt.go:321-357`; callers: `maintenance/batch_sweep.go:463` (the 3 `.batch` children), `dedup/kinds_chain.go:91` (`acoustid.fingerprint-rescan`), `:159,161` (dedup children), `maintenance/optimize.go:257` (group-6 children) | yes |
| P8 | No-principal `Client.Start` with a person's or zero actor | none; no checker | **refused**: by step 6 at 2c2eb3713; by Start (R1) once R1 lands, step 6 then being defence in depth | `start.go:55-73,119-126,254` | yes (kernel-internal and test callers) |
| P9 | `POST /tasks/:name/run` under the flip | n/a | **no start**: refused with a named error for every name (F5-18 legacy stop; the per-kind table is empty) | F5-18 RouteStarts brief v0.5.0 | after F5-18's legacy stop |
| P10 | `POST /maintenance-window/run` under the flip | n/a | **no start**: refused with a named error. The window starts through P6. | HEAD `wire_operations_routes.go:123`; F5-18 legacy stop | after F5-18's legacy stop |
| P11 | `POST /import-paths` auto-scan | none; request checker | the path-add is not a start and keeps HEAD's gate. Its auto-scan, if HEAD's handler starts one, is an ordinary request start judged on `books:scan` (step 5 for its row); **no arm** | F5-18 RouteStarts brief v0.5.0 | after F5-18 |
| RS | F5-18 RouteStarter (`route:<name>`), **the 6 kept arms only** (section 2.1) | `route:<name>`; arm `Req` | **no** (step 2); an undeclared arm is refused | F5-18 RouteStarts brief v0.5.0, not in code | after F5-18 RouteStarts (section 4.7) |
| S1 | Scheduler | `schedule` (minted `ScheduleStager`) | **no** (step 1) | `core/internal/scheduler/scheduler.go:455`; `origin.go:200-206`; wired at `kernel/tasks.go:408` | yes |
| S2 | Window members at run time | `schedule` (`origin.go:44`: "the scheduler's tick or window") | **no** (step 1) | `core/internal/scheduler/window.go:136` | yes |
| S3 | Outbox target (`ConsumeIntoTask`) | `outbox` (minted `OutboxRuns`) | **no** (step 1) | `core/outbox/consumer.go:97`; `origin.go:232-238` | yes |
| S4 | System Enqueue (child of a system-origin run, same module or through `TaskStarts`) | `child:<run>` (`origin.go:124-125`) | **no** (step 1) | `attempt.go:345` | yes |
| S5 | Core-service stage (AI batch apply) | `service:<service>:<core run>` through `ServiceStager`, **only when declared** (D5); a stage outside a core run has none (`origin.go:140-150`) | **no** when declared (step 1); undeclared → step 4′ (its kinds carry no floor) | `core/integrations/ai/batchpoll.go:343`; `origin.go:216-228` | the handle has landed; no service is wired at 2c2eb3713 (`kernel/system_start.go:56-61`) |
| S6 | Relay nudge | `relay-nudge` | **no** for the relay's own kind only; any other kind → step 4′ | to be minted beside `OutboxRuns` (`origin.go:232`) | not in code |
| S7 | P7 `CheckSystemStart`, `CheckServiceStart` | simulated `schedule`, `outbox`, `child:`, declared `service:` | **no** (step 1); they call `permitStart` only | `origin.go:268-311` | boot |

**User-drivable `StartIn`.** At 2c2eb3713 the tree has four `StartIn` call sites,
and nothing else calls it:

- S1 (`core/internal/scheduler/scheduler.go:455`);
- S2 (`window.go:136`);
- S3 (`core/outbox/consumer.go:97`);
- S5 (`ai/batchpoll.go:343`).

The kind each one starts is fixed by registration, not by the request:

- S1: the kind's own `Schedule`;
- S2: window membership from config;
- S3: the `ConsumeIntoTask` binding, checked at P7;
- S5: the apply kind minted per AI capability.

A request can make one of these happen, for example a write that stages an outbox
message, but it cannot choose the kind. S1, S2 and S3 start through a minted handle
and record a skip origin. S5 records `service:` once F7-09 wires the poll to
`ServiceStager`, and it skips only for a declared kind. Until then, its plain
`StartIn` has no origin and falls under step 4′. That affects nothing today, because
its apply kinds carry no floor.

**Schedules.** A user cannot point a schedule at a floored kind.
`PATCH /schedules/{kind}` answers 404 `tasks.no_schedule` for a kind with no
configurable schedule (`taskhttp/schedules.go:83-96`). None of the 64 ABO class kinds
declares a schedule (all 64 have `sched=false` in the dump). Neither class-D kind
declares one either (`holds.go:55-74`; `storagetasks/kinds.go:197`). P7 refuses a
floor together with a `Schedule` (ruling Q4, section 3.4 row 11).

### 4.3 The handler checks (shape, not enforcement)

- **`startRun`** (`taskhttp/start.go:93-107`). The floor check goes **between** the
  Start check (`:95-98`) and the `OwnerRouteOnly` answer (`:102-106`). The rule in
  the comment at `:99-101` still holds: a caller short of any part of the permission
  gets the permission answer, and only a caller who may start the kind learns that it
  has an owner route.
- **`approveRun`** (`taskhttp/control.go:185-244`). The check goes after
  `verifiedGate` (`:219`), **only when `!b.Reject`**. Reject is a decision and keeps
  HEAD's gate. Every apply is judged on Start plus the floor against the **approving**
  principal (section 6.4). The handler makes no origin check: it holds a `RunView`,
  which has no `Origin` field (`core/tasks/client.go:125-`). `Executor.Approve`'s
  refusal of a `route:` plan reaches it through `mapError` (section 6.4).
- **`definitionView`** (`taskhttp/definitions.go:54-56`):
  - `CanStart = Satisfies(Start) && Satisfies(floor) && OwnerRouteOnly == ""`;
  - `CanApprove = Satisfies(Approve) && Satisfies(floor)`, because approving starts
    the apply run (ruling Q3). Reject stays open without the floor.
- **`mapError`** (`taskhttp/problem.go:110`). `errors.As(*StartCoRequirementError)`
  goes **before** the `ErrNotPermitted` case, so any executor-side floor refusal (P4,
  P5, or a handler check that drifted) still answers with `required_permission`. A
  plain `ErrNotPermitted` from Start (R1, R2) keeps Start's answer.

The executor stays the enforcement point. The handlers only shape the answer. A
mutant that deletes a handler check is caught by the shape cells; one that deletes
the `permitFloor` call is caught by P4 and the direct-`Approve` cells (section 9).

### 4.4 Non-points, and the enqueue rule (ruling D1, variant (i))

**How enqueue is declared.** F5-18 makes `Enqueues` a declared field in
`tasks.Common`. Child admission therefore rests on a declared field, not on a guard
exemption: the owner refused a guard exemption for the schedule kit. The enqueue
rule below reads the parent's recorded origin and the child's floor, and nothing in
it depends on how a kind is exempted from a guard. B1 is re-pinned when R1 lands, so
the `attempt.go` and `start.go` cites in this section are re-checked then
(section 13, Remaining).

| Not judged | Where | Why |
|---|---|---|
| Cancel / Discard | `executor/control.go:178-206` (`mayCancel` fallback `:202-205`), Discard `:508` | HEAD gated them at settings.manage only. The fallback reads `Perms.Cancel`, else `Perms.Start`, and never the floor. |
| Decide (resume, finish, drop) | executor `control.go:319-343` (fallback `:337-340`); handler `taskhttp/control.go:276-282` | same, and the fallback reads `Approve`, else `Start` |
| Approve **reject** | `executor/control.go:455-458` | a decision, not a start |
| Executor resume sweep, `DecideAs` | `executor/resume.go`, `control.go:355-` | system, or not a fresh start |
| Window members **at run time** | `core/internal/scheduler/window.go:136` | `schedule` origin (S2). The user's start of the window was judged (P6). |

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

**The rule (step 3 of section 4.1).** A child with no skip origin is admitted only
when its floor's scopes are a subset of the literal scopes of the **parent's
admitted requirement**. That requirement is read from the **parent's** recorded
origin (`s.parentOrigin`, `attempt.go:345`) and from the parent run's recorded
actor. The child carries that actor (`attempt.go:327`), and no option may change it
(`attempt.go:335-337`), so a child cannot choose its row:

| Parent | Parent's admitted requirement (the coverage set) | Note |
|---|---|---|
| `parentOrigin` is a system origin and the child's `recordOrigin` is `child:<run>` | (step 1: no floor) | B1 writes `child:` only when the actor is a system actor and the parent's origin is a system origin (`origin.go:124-125`) |
| `parentOrigin` = `route:<name>`, one of the 6 kept arms | `RouteStarts[name].Req` of the **parent's kind** | **Fail closed** when `name` is not a declared RouteStart of the parent's kind (a stale definition after an upgrade). Never fall back to the user-parent rule. `systemOrigin("route:…")` is false, so the child's own origin is `""`, never `child:` (agreed with the F5-18 lead). Each arm is its own parent requirement: the arm's `Req`, not Start plus floor (C12b). |
| `parentOrigin` = `service:<service>:<core run>`, parent actor a system actor | the floor judged against `systemChecker(actor.System)`, **as step 4** | `systemOrigin` excludes `service:` (`origin.go:85-87`), so the child records `""` (`origin.go:124`) and gets no skip: the stage's authority does not reach what it enqueues. The same row applies whether or not the stage was declared; an undeclared stage of a floored kind never started (step 4′, D5). Cell C11f. |
| `parentOrigin` = `relay-nudge` | **empty**: a floored child is refused | Not a system parent (addendum): `systemOrigin` stays false for it, so the child records `""`, and the nudge confers no parent credit. An unfloored child is unaffected. Cell C28. |
| any other `parentOrigin`, parent actor not a system actor (user, key, auth-off) | parent's AllOf `Perms.Start` ∪ parent's floor | The user-parent case. "Any other" means empty, a system spelling on a person's run, or an unknown spelling. None of them is a grant. **Depth 2:** see below. |
| any other `parentOrigin`, parent actor a system actor (a no-origin module start) | the floor judged against `systemChecker(actor.System)`, **as step 4** | The **actor's** module, for the reason given at step 4. A forged parent is refused at its own start (step 4′), so it has no children. A no-origin `ModuleClient` parent buys its children nothing beyond its module's grants. |

- **`Missing` on a child refusal.** It is the first scope of the child's floor, in
  declared order, that is not in the coverage set. For the two rows judged as step 4,
  it is the first scope that `systemChecker(actor.System).Has` refuses. The error
  names the child's kind.
- **Literal coverage, fail closed.** An AnyOf Start contributes nothing to the
  coverage set. An implied scope does not count unless it is named. A missing parent
  definition is refused.
- **Depth 2 (ruling D4(i)).** Take a parent that is itself a child of a user-started
  run. Its own origin is `""`, and it carries the person's actor.
  - At its own start, its Start was judged against the **enqueuing module's system
    grants** (`start.go:246-249,305`), not against the person. Its floor was judged
    by step 3 against its parent's coverage set.
  - The user-parent row still credits that parent's Start (∪ its floor) to its own
    children.
  - This equals HEAD, which checked nothing at any depth.
  - Cell C27 pins these semantics.
  - Option (ii) is filed as a follow-up and is not an owner question today. Under
    (ii), a parent that is itself a child would contribute its floor only. It needs
    the parent run's own parentage at the child's start, and costs about 0.1 day.
- **A forged or imported parent cannot reach the skip.**
  - A run's `Origin` is written only by `recordOrigin`, so a forged actor's run
    records `""`. Its children therefore land in the last row.
  - A person's run cannot carry a system spelling. B1 writes `child:` only for a
    system actor (`origin.go:124`), and the importer refuses any non-empty `Origin`
    (`importer.go:97-99`; section 4.6).
- **Children reachable today:**
  - the 3 `.batch` children, whose parent carries the same floor (covered);
  - `acoustid.fingerprint-rescan`, queued by dedup lsh-index-build
    (`dedup/kinds_chain.go:84-91`). It is covered only if lsh-index-build's row
    carries `books:scan`, or its Start or RouteStart names it;
  - the dedup and group-6 children.
- **The ABO boot cell (C12b)** lists every known parent → child enqueue pair and
  asserts coverage. A pair that fails **fails the PR and is escalated**. It is never
  fixed by flooring the parent. A D1(i) refusal is a coordinator-ruled narrowing.

### 4.5 Note on the B1 origins

Every origin the F5-18 lead names is one of S1-S6 or RS above. Each has its own
cell in section 9:

- C11a-e and C11f for S1-S5;
- C28 for S6;
- C25 for RS.

At 2c2eb3713, three things are in code:

- the service origin (`ServiceStager`, `origin.go:216-228`);
- the importer refusal (`importer.go:97-99`);
- the forged-actor cell `TestForgedSystemActorIsJudgedOnStartAlone`
  (`service_origin_test.go:328-346`).

Two things are not:

- B1's R1 (the non-system half of the unified start rule);
- B1's R2 (the system half).

Both land in one B1 commit. The build waits for R1 and not for R2 (D6). Sections
4.1 and 9 describe both states of Start for steps 4′ and 6.

### 4.6 Imported and restored rows

**Import.** `nativeImporter.Run` refuses a record that carries any non-empty
`Origin` (`core/tasks/importer.go:97-99`). B1's cell
`TestNativeImporter_RefusesAnOrigin` (`core/tasks/importer_origin_test.go`) pins
that, so a cutover import cannot plant an origin. This note adds no importer cell:
C24 part 1 cites B1's.

**Restore.** Ruling (e) trusts a **native** restore (MAC, digests, owner proof). A
stored origin restored that way is the executor's own record. The remaining path is
a `legacy-abo/0` archive that carries a core-owned keyspace row. Refusing that at
staging is **TO ADD** in B1, after commit 6 (F5-18 ordering promise 15). Until it
lands, "a restored row grants nothing" is not yet true for that archive shape.

- **Ordering promise (ruling R-c, 2026-11-28 14:58 EST):** this note names promise
  15 as the restore half of "a stored origin grants nothing". The floor build does
  **not** wait for promise 15. The C24 part that depends on it (part 4) fails until
  promise 15 lands. That failure is the intended signal, not a defect in the
  build.
- A stored origin carries no marker of where it came from, so the executor cannot
  tell a planted `schedule` from a native one. Only the importer and the staging
  refusal can keep one out.
- F5-18 adds a books cell showing that M4 never emits an origin.

Cell C24 has four parts:

- part 1 cites B1's importer cell; no duplicate;
- part 2 is an executor-package test that seeds a run **through the store** (not the
  importer) with a person's actor and `Origin: "schedule"`. It enqueues a floored
  child, and the child is judged as a user parent's child;
- part 3, once RouteStarts lands, seeds person's runs through the store the same way:
  - one with `route:<name>` naming an arm its kind does not declare. Its floored
    child is refused (fail closed);
  - one with a declared `route:<name>`. Its floored child is admitted only when the
    child's floor is in that arm's `Req`.

  A seeded declared arm cannot be told apart from a real route run, so keeping one
  out rests on the importer refusal and promise 15.
- part 4 (depends on promise 15; ruling R-c): a `legacy-abo/0` archive that carries a
  core-owned keyspace row with a non-empty `Origin` is refused at restore staging.
  It **fails** until promise 15 lands, and the build does not wait for it. Parts 1-3
  do not depend on promise 15, because they seed through the store, past staging.

### 4.7 Landing order with F5-18 RouteStarts

Either PR may land first. Ordering promise 9 says the `route:` floor skip is added by
whichever of #5087 and RouteStarts lands second.

| Item | #5087 lands first | RouteStarts lands first |
|---|---|---|
| `Perms.RouteStarts` field | added by RouteStarts | added by RouteStarts |
| `route:` recorded constant (`origin.go`) | added by RouteStarts | added by RouteStarts |
| Step 2 (route skip, undeclared arm refused) | added by RouteStarts, in `permitFloor` | added by the #5087 build |
| 4.4 route row (arm `Req`, fail closed) | added by RouteStarts | added by the #5087 build |
| C12c, C25 (one case per kept arm, 6 each); C24 part 3; C12b's route-parent arm | added by RouteStarts | added by the #5087 build |
| C26's route branch (`Executor.Approve` refuses a `route:` plan) | added by RouteStarts | added by the #5087 build |
| Mirror cell | #5087 carries C29: it skips while `tasks.Permissions` has no `RouteStarts` field (read through `reflect`), and FAILs (not skips) once the field exists and step 2 does not. | RouteStarts carries its own cell, which skips while the floor symbol is absent and FAILs once the floor exists without the route skip. The #5087 build then makes C29 pass by adding step 2. |

In both orders, the #5087 build ships steps 1 and 3-6, the `service:` predicate
case, and every cell that does not name a route. The `relay-nudge` case follows the
same second-lander rule with B1's handle (section 4.1).

**Dependencies the build does not wait for (ruling R-c).** The build waits for B1's
R1 (D6) and for nothing else named in this note: not R2, and not F5-18 ordering
promise 15, the restore staging refusal. C24 part 4 depends on promise 15 and fails
until it lands. No other cell depends on it. The earlier sentence "whether the floor
build waits for promise 15 is not ruled" is replaced by this ruling.

## 5. Refusal shape and audit

| Point | Error (Go) | HTTP answer | Audit |
|---|---|---|---|
| `permitFloor` | `*executor.StartCoRequirementError{Kind, Missing, AuthOff}`, `Unwrap() == ErrNotPermitted`; message `start <kind>: the app's start co-requirement <F> is not held (missing <scope>)` | via `mapError`: 403 `permission_denied`, `required_permission: <Missing>`; when `AuthOff`, 403 `interactive_required` with no scope, the shape of W6's `AuthOffRefusal` (`core/httpapi/authoff.go:35-37`) | The executor has no audit sink (by design). The calling route audits. For P4, ABO owner routes must map the typed error (risk 9). |
| `startRun` | (pre-check) | 403 `permission_denied`, `required_permission: <Missing>` (the floor's scope, never `Perms.Start.String()`); auth-off as above | **New**: a `Denied` record. Action `core.task.start`, target `core/task_definition/<kind>`, `Permission: <Missing>`, reason `co_requirement_not_held`, through `deny` (`taskhttp/control.go:75-86`), with a target variant for a start that has no run. |
| `approveRun` (accept) | (pre-check) | same | `Denied`: action `core.task.approve`, target the plan run, reason `co_requirement_not_held` (existing `deny`) |
| `can_start`, `can_approve` | n/a | n/a | none (display) |

`startRun` writes no denial record today, even for a Start refusal. Ruling Q6 adds
one for **Start refusals too**: the same action and target, `Permission:
Perms.Start.String()`, reason `permission_denied`. About 0.1 day, in the core cost.

## 6. Interactions

### 6.1 SEC-9 (`StartableByViewers`)

SEC-9 judges `Perms.Start` alone (`kernel/tasks_checks.go:196-202`).
The floor does not count toward it and does not change it. A kind whose Start is
view-class still needs `StartableByViewers`, whatever its floor names. A view-class
floor scope is allowed because it only narrows. One cell pins that the floor is
ignored by the SEC-9 check.

### 6.2 `OwnerRouteOnly`

- The generic route answers in this order: Start, then floor, then
  `tasks.owner_route_only` (section 4.3).
- An owner route that calls `Client.Start` under the user principal goes through
  `permitFloor`, so **the floor applies inside owner routes too**. An owner-route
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
  keeps a HEAD route's reach. After the owner's ruling it covers the 6 kept arms
  only (section 2.1). Their starts skip the floor and are judged on the arm's `Req`
  (section 4.1, step 2). The arm's `Req` must equal HEAD's route requirement, and
  F5-18 proves that per arm. The floor never stacks on top of an arm's `Req`. An arm
  exists precisely to admit what HEAD's direct route admitted without `scan.trigger`:
  for example `library.edit_metadata` (itunes.import, author-scan, series-prune,
  candidate-fetch) or `integrations.manage` (openlibrary.download,
  openlibrary.import).

### 6.3 `SystemStart` (B1)

The floor skip is keyed on B1's recorded origin (section 4.1). That is the same
input `admitsSystemStart` reads (`origin.go:103-117`), and it differs from B1 in one
respect. For `Perms.SystemStart`, B1 treats `Actor.System` as a necessary condition.
For the floor, the actor plays no part in the skip at all.

- A minted origin that `floorSkip` accepts skips the floor.
- A forged `Actor{System: ...}` without one is refused (step 4′).
- A missing checker never skips (steps 3, 4′ and 6).

**The service origin, as landed.**

- It is spelled `service:<service>:<core run>` (`origin.go:65,76`). It names the
  service, not a module.
- It is dropped when the stage is made outside a run of core (`origin.go:140-150`).
- It is **not** a `systemOrigin`; `systemOrigin` excludes it on purpose
  (`origin.go:81-87`). So the children of a staged run record `""` (`origin.go:124`),
  and step 3 judges them (section 4.4).
- The floor skips it only under B1's declaration conditions (`origin.go:113`; D5).
  Those are the same conditions under which `admitsSystemStart` grants the
  `SystemStart` exemption.

The F5-18 lead confirmed the origin spellings:

- `schedule`, `outbox`, `child:<run>` and `service:<service>:<core run>`;
- `route:<name>` (RouteStarts);
- `relay-nudge` (addendum; not a system parent).

Each has a cell in section 9.

### 6.4 `Perms.Approve`

- The floor is never merged into `Approve`.
- Accept starts an apply run, and `Executor.Approve` already requires `Perms.Start`
  for it through `prepare` (`control.go:417-418,470`). The floor joins it there.
- **Every apply is judged on Start plus the floor against the approving principal**
  (step 5): the apply run has no origin (`origin.go:43`, "Approve: no origin").
- **A route-started plan reaching approve is unreachable.** F5-18's P7 refuses a
  kind that declares both `RouteStarts` and `Approval` (F5-18 RouteStarts brief
  v0.5.0). That exclusivity cell is **F5-18's**.
  - Natively, only the Repairs fixer kinds declare `Approval`
    (`internal/repairs/kinds.go:188`), and none of the 6 kept arms is a fixer.
  - **HEAD never approved a run through ops**, route-started or not.
    `POST /ops/runs/:id/approve` (HEAD `internal/server/handlers/opsv3/handler.go:256`)
    checks, in order:
    - a verified method (HEAD `opsv3/runs.go:406-410`);
    - a signed-in user (`:411-415`);
    - the reader check (`:425`);
    - the def's Approver, which defaults to settings.manage (`:428-435`).

    It then answers 501 "approval is not wired to a runner" (`:450-452`), because
    `d.Approver` is nil (HEAD `internal/server/wire_ops_v3_routes.go:53-54`).
  - **Defence in depth, failing closed, in the executor only.**
    `Executor.Approve` (`executor/control.go:419-420`) reads the plan run, and it
    refuses an accept whose plan records `route:<name>`. Such a plan is never judged
    on the planner's grants or on the arm's `Req`.
  - The handler cannot make this check. `approveRun` holds a `RunView`, which has no
    `Origin` field (`core/tasks/client.go:125-`). The handler only maps the
    executor's error. Cell C26 is executor-only, and this branch lands with
    RouteStarts (section 4.7).
- Reject and decide are not judged.
- **The 3 class-C Repairs kinds.** HEAD's plan and apply POSTs both asked for
  `library.edit_metadata` (section 2). The floor restores both: the plan is a start,
  and apply is the accept's apply run. HEAD's Repairs lane has no reject route.
- **Their `View` is out of this design** (ruling Q8).
  - HEAD's rows read asked for `library.view` plus the fixer's permission.
  - The native `View` is the fixer's permission alone
    (`internal/repairs/kinds.go:194`), which drops `books:view`.
  - The F5-18 lead restores `books:view` on the 3 Repairs kinds' `View` as a
    keep-today precondition (`internal/repairs/kinds.go:194`: `AllOf(fixer perm,
    books:view)`).

  This design stays fresh-Start only.

### 6.5 Auth-off

The floor is judged with its own `Satisfies` call. The auth-disabled checker drops an
AllOf's AuthRequired members and refuses an AllOf made only of them
(`internal/authz/authz.go:294-313`). The consequences:

- (a) **The floor cannot widen.** With Start = AllOf(AuthRequired-only) and floor =
  AllOf(ordinary scope), a merged AllOf would drop the AuthRequired member and admit
  auth-off. Judged apart, Start refuses.
- (b) **A floor made only of AuthRequired scopes refuses auth-off**, which only
  narrows.

`books:scan`, `books:edit` and `books:settings.manage` are neither AuthRequired nor
Sensitive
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
| Settings-route kinds (35 manual + 15 scheduled; includes F5-18 (ii)'s 16) | 50 | `None`: reasonSettingsRoute. Cell C19d derives this set from the HEAD oracle (ruling D3). |
| `core.storage.census`, `core.integrations.release-holds` (class D) | 2 | `AllOf(books:scan, books:settings.manage)` (ruling D2). Neither declares a `Schedule` (`storagetasks/kinds.go:197`; `holds.go:55-74`), so row 11 allows the floor. |
| `core.storage.compact`, `core.tasks.prune`, `core.log.journal.prune` | 3 | `None`: reasonCoreNotInClass |
| `core.ai.batch-poll` | 1 | `None`: reasonScheduledResidue (ruling D2), **conditional**: accepted only while cell C30 proves no route arm and no generic-route start (ruling R-b (ii)). Otherwise the fallback floor below. |
| `core.diagnostics.export` | 1 | `None`: reasonOwnerRoute |
| `core.window.<name>` | n/a | core's built-in exemption |

Totals: 134 `books.*` rows (60 floors `books:scan`, 3 floors `books:edit`, 71 `None`)
and 7 core rows (2 floors `AllOf(books:scan, books:settings.manage)`, 5 `None`; the 5
includes batch-poll, which is conditional, see below). That is 141 rows, of which 65
are floors and 76 are `None` if C30 passes. If C30 fails, batch-poll takes the
fallback floor and the counts are 66 floors and 75 `None`, with 3 core floors and 4
core `None`.

**Class D (ruling D2).** Census and release-holds are floored now. Neither waits for
the core gates PR.

- **Release-holds.** Its Start is already `rbac.OperatorRequirement()`
  (`holds.go:68`), which covers HEAD's core scopes. With the floor, it is at HEAD's
  reach (section 2).
- **Census.** Its Start is `core:system.manage` (`storagetasks/kinds.go:199`). The
  floor restores its two app scopes. Its six other `core:*` scopes are restored by
  the core gates PR, which takes them by the same rule it applies to release-holds
  (ruling R-b (i)). After that PR, census's Start requires the full seven-scope
  settings.manage expansion, and cell C31 (owned by the core gates PR) shows a holder
  of `core:system.manage` alone is refused.
- If the core gates PR gives release-holds a `SystemStart`, its system starts carry
  a minted origin and skip the floor. Row 11 bars only a `Schedule`.
- **Batch-poll** declares a `Schedule` (`core/integrations/ai/batchpoll.go:90`), so
  row 11 forbids a floor and its row stays `None`. Its Start lacks
  `books:settings.manage`, which HEAD's settings.manage gate carried:
  - at 2c2eb3713 its Start is `core:integrations.manage` (`batchpoll.go:87`);
  - the core gates PR moves it to `rbac.OperatorRequirement()` plus `SystemStart`.

  Core cannot name an app scope in a Start (the R3 rule), so that app residue stays
  (risk 10). `reasonCoreNotInClass` was wrong for it, because batch-poll is short of
  HEAD.
  - **Ruling R-b (ii) (2026-11-28 14:58 EST), the condition.** The `None` is accepted
    **only** with cell C30, which proves that, under the flip, batch-poll has (a) no
    route arm and (b) no generic-route start. Without a user start path, a person
    cannot reach batch-poll's residue, so no floor is needed.
  - **Fallback if either cannot be proven.** Batch-poll gets a floor, in the class D
    style, that matches its HEAD residue: `AllOf(books:settings.manage)`. That is the
    one app scope its Start lacks (above). **This floor conflicts with P7 row 11**,
    because batch-poll declares a `Schedule`. Taking the fallback therefore needs a
    row 11 exception for this kind, or a change to how batch-poll is scheduled. That
    choice is not made here. It is raised for the coordinator if C30 fails.
- AI batch-apply kinds are `books.*` kinds. Each gets its row in the PR that
  registers it.

The reason constants are short, reviewed sentences:

- `reasonSettingsRoute`: "HEAD's only fresh start asked settings.manage alone; Start
  names that expansion in full; the ruling on items 20/24 does not reach this kind."
- `reasonStartCarriesHEAD`: "Start already names books:edit, HEAD's lane
  permission."
- `reasonStartCarriesScan` (for future rows): "Start already names books:scan, which
  HEAD's fresh start asked; a floor would add nothing."
- `reasonOwnerRoute`: "Started only through its owner route, which carries HEAD's
  gate; a floor would narrow it."
- `reasonCoreNotInClass`: "Core kind whose HEAD start asked nothing beyond Start
  (sizing 2026-11-28)."
- `reasonScheduledResidue`: "Scheduled, so no floor (P7 row 11); its Start lacks
  books:settings.manage, which HEAD's settings.manage gate carried, and core cannot
  name an app scope."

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
| `core.storage.census` | `books:scan`, `books:settings.manage` | |
| `core.ai.batch-poll` | | reasonScheduledResidue |
| `core.tasks.prune` | | reasonCoreNotInClass |

**The 120 kinds not yet registered.** P7 completeness fails the boot, and
Describe fails CI, for any registered kind without a row. The PR that registers a
kind therefore adds its row in the same change. F5-18's t7 worker records each new
kind's HEAD start route in the dump format as it builds the kind. That record decides
the row:

- `books:scan` where HEAD's fresh start needed `scan.trigger` and the native Start
  does not carry it;
- `books:edit` likewise for `library.edit_metadata`;
- **a kind with a dropped settings arm (section 2.1).** It takes its scan arm as
  Start (F5-18 RouteStarts brief v0.5.0, the scan-arm rule) and gets a `None` row,
  `reasonStartCarriesScan`. Example: `books.reconcile.scan`. In that brief's table,
  every one of the 10 dropped-arm kinds has a Start naming `books:scan`:
  - the scan kinds: `books:scan`;
  - group B: `AllOf(…, books:scan)`.

  The build re-checks each kind as it registers, and C20 fails one that does not.
  Two shapes are never allowed:
  - a settings Start with `None`: that widens against the ruling;
  - a settings Start with a `books:scan` floor: that refuses HEAD's scan-only holder
    of the direct route, a narrowing nobody ruled.
- a kept arm (the 6 of section 2.1) adds no row of its own. The kind's row follows
  the rules above, and the arm's starts skip the floor (step 2);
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
`gotham:vault`. C27 adds three kinds: `gotham.beacon` (parent, Start
`gotham:signal`, floor `gotham:cape`), `gotham.lookout` (child, row `None`, Start
`AllOf(gotham:watch)`) and `gotham.rooftop` (grandchild, floor `gotham:watch`). The
ABO cells use real kinds.

**Direct cells.** Some refusals happen in Start once B1's R1 and R2 land: step 6
under R1, step 4′ under R2. A mutant that drops such a floor step then survives
every cell that goes through `Client.Start`. Each of those steps therefore has a
direct cell on `permitFloor` (C22c, C23d) as well as a through-Start cell.

| # | Cell | Mutant that must FAIL it |
|---|---|---|
| C1 | `Client.Start`, session user with Start, without floor → typed error, `Missing == gotham:watch`, `errors.Is(ErrNotPermitted)` | drop the `permitFloor` call from the wrapper |
| C2 | same user with Start + floor → starts | invert the floor test / always refuse |
| C3 | API-key actor (`token`) with Start only → refused; with both → starts | gate the floor on `actor.AuthMethod == "session"` |
| C4 | `ModuleClient.Start` inside a request (P4) → refused | skip the floor when ctx carries the module key |
| C5a | `startRun`: 403 `permission_denied`, `required_permission: gotham:watch`, `Denied` record `core.task.start` | remove the handler check (the executor's answer has no `required_permission`, no record) |
| C5b | `startRun`: the body names the floor scope, not Start's | set `Required = Perms.Start.String()` |
| C5c | `startRun`, short of **Start** → 403 plus a `Denied` record naming `Perms.Start` (ruling Q6) | audit floor refusals only |
| C6 | `startRun` order: short of Start → Start's answer; Start held, floor missing, `OwnerRouteOnly` kind → floor answer, not `owner_route_only` | move the floor check after `:102-106` |
| C7a | `approveRun` accept, Approve + Start held, floor missing → 403 naming `gotham:watch` + `Denied` | remove the approve pre-check |
| C7b | direct `Executor.Approve` (no handler) → typed error | drop the `permitFloor` call (C1's mutant, via the apply path) |
| C8 | `approveRun` **reject** without the floor → succeeds | apply the floor to reject |
| C9 | `can_start` / `can_approve`: false without the floor, true with it (ruling Q3) | drop the floor from `definitionView` |
| C10 | Executor-level, since P7 row 11 forbids a floored member at boot. A user starts a window whose member is floored, holding the members' Start but not the floor → refused, naming the member and its floor scope; holding both → starts. Under the flip, HEAD's `POST /maintenance-window/run` is refused, and the window starts natively on `core:tasks.manage` plus every member's Start (`permitWindow`). A settings-only holder is refused when a member's Start names `books:scan`. This is the owner-ruled narrowing. F5-18's window cells (RouteStarts brief v0.5.0, "Window (WITHDRAWN)", and its mutant 7 replacement) cover the route; this cell does not duplicate them. | drop the floor from `permitWindow` |
| C11a | Scheduler (`schedule` origin) starts a floored scheduled kind → starts. An executor-level cell, since P7 row 11 refuses this kind at boot. | judge the floor whatever the recorded origin |
| C11b | Outbox (`outbox` origin) `ConsumeIntoTask` of a floored kind → starts; P7 `CheckSystemStart(CheckOutbox)` passes | same |
| C11c | Parent with a system origin, `rc.Enqueue` of a floored child, in the same module and, separately, in another module through `TaskStarts` (both record `child:<run>`) → starts | same |
| C11d | `ServiceStager` stage (`service:<service>:<core run>`), made from a core run, of a floored kind that the service's `declares` names → starts. The same stage of a kind `declares` does not name → refused at step 4′, though it records `service:` (D5). A plain `StartIn` of it → refused at step 4′. | skip on the `service:` prefix alone; separately, treat a plain `StartIn` as a skip origin |
| C11e | Scheduled window run (`schedule`) starts a floored member → starts (executor-level, as C11a) | judge the floor whatever the recorded origin |
| C11f | A child of a declared `service:` run (system actor), `rc.Enqueue` of a floored child: covered by `systemChecker(actor.System)` → starts; not covered → refused, naming the child (section 4.4) | give `service:` parents `child:` credit (skip); separately, judge against the kind's module instead of the actor's |
| C12a | User parent, `rc.Enqueue` of a floored child whose floor ⊆ parent's AllOf Start ∪ parent's floor → starts; not ⊆ → refused, naming the child, `Missing` = the first uncovered scope (ruling D1(i)) | let children inherit (no check); separately, read the child's own origin (`""`) instead of the parent's |
| C12b | ABO: every known parent → child enqueue pair is covered: the 3 `.batch` children; lsh-index-build → `acoustid.fingerprint-rescan` once lsh-index-build is registered; the dedup and group-6 children. A route parent's coverage is its **arm's `Req`**, one parent requirement per arm, not Start plus floor. A failing pair **FAILs the PR and is escalated**, never fixed by flooring the parent. A D1(i) refusal is a coordinator-ruled narrowing. | change a child's row to a floor its parent does not carry; separately, credit a route parent with Start ∪ floor |
| C12c | Route parent (`route:<name>`), **one case per kept arm (6)**: floored child covered by `RouteStarts[name].Req` → starts; not covered → refused; parent's origin names an arm the parent's kind no longer declares → refused. **Owner:** per section 4.7. | fall back to the user-parent rule on a missing arm |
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
| C17c | Auth-off, ABO floors `books:scan` and `AllOf(books:scan, books:settings.manage)` → pass (HEAD parity) | add `books:scan` to the AuthRequired set in the fixture catalog |
| C18 | SEC-9: a view-class Start with a manage-class floor is still refused without `StartableByViewers` | let the floor satisfy SEC-9 |
| C19a | ABO: a native custom role holding exactly the settings.manage expansion (8 scopes) → `books.maintenance.title-repair` refused, 403 `required_permission: books:scan` | change that kind's row to `None` |
| C19b | ABO: the same role + `books:scan` → 202 | make the floor `AllOf(books:scan, books:edit)` |
| C19c | ABO: settings role without `books:edit` → `books.repairs.reconcile.missing-files` refused naming `books:edit` | drop the class-C row |
| C19d | ABO (ruling D3). The expected set is **derived from the HEAD oracle**, never a hand list of 50. Read `internal/books/rbacreach/verdicts.json` (its `tasks` and `routes` sections and the settings-only key principal, `key:admin:settings`) together with the atom table (`internal/books/atoms.go`, the settings.manage row). A registered kind belongs to the set when HEAD admitted a settings-only principal to its fresh start and its native Start does not name `books:scan`. **Assert:** every kind in the set has a `None` row, and the set is not empty. The failure prints the set and its size; 50 is a cross-check, not the expectation. **Positive arm:** a settings-only role starts `books.maintenance.purge-deleted` (a `reasonSettingsRoute` kind) → admitted. | floor one row of the set → named FAIL; separately, empty the derivation |
| C20 | ABO table: kinds == `taskLedgerKinds` ∪ static core list; every class A-C kind (except user-merge) floored as above; class D floored `AllOf(books:scan, books:settings.manage)`; every other kind `None`. As each dual-arm kind registers: Start = its scan arm and a `None` row (section 8). | delete a row; add `books:scan` to a non-class kind (narrowing against HEAD); give a dual-arm kind a settings Start with `None`, or a settings Start with a `books:scan` floor |
| C21 | ABO: `books.Options` sets the field with the flip off and on, and both boots pass P7 | gate the field on the flip |
| C22a | `TestStartFloorForgedSystemActorRefused` (core): a no-principal `Client.Start` of `gotham.sweep` with a forged `Actor{System: "gotham"}` → refused, in both states of Start (at 2c2eb3713 by step 4′; after R1+R2 by Start first) | **key the skip on `Actor.System`** (the start passes, so the cell FAILs) |
| C22b | `TestBooksStartFloorForgedBooksActorRefused` (ABO): a no-principal `Client.Start` of a `books:scan`-floored books kind (`books.maintenance.title-repair`) with a forged `Actor{System: "books"}` → refused in both states. **Precondition:** the cell reads whether the real books system checker holds `books:scan`. At 2c2eb3713 it does not, because no registered books kind names `books:scan` in its Start. While it does not, the drop-4′ mutant is blind here: step 4 would refuse anyway. The cell then asserts that the precondition is false, and C22c carries that mutant. When a scan kind registers, the precondition turns true. The cell then FAILs (not skips) until its drop-4′ arm is enabled. P4b flips from refused to admitted that same day. | **key the skip on `Actor.System`** → FAIL; **drop step 4′**: FAIL once the precondition holds (before that, C22c) |
| C22c | Direct cell on `permitFloor`: actor `{system, gotham}`, no checker, no skip origin, `gotham.sweep` → typed error, `Missing == gotham:watch`. This kills "drop step 4′" in both states of Start (after R1+R2, Start refuses first, so only a direct cell sees the floor). | drop step 4′ (judge at step 4 against a `systemChecker` that holds `gotham:watch` in the fixture) |
| C23 | `TestStartFloorNoCheckerNoOriginRefused`: a no-principal `Client.Start` of `gotham.sweep` naming a person (P8) → `errors.Is(err, ErrNotPermitted)`. It asserts only that, so it holds in both states: at 2c2eb3713 step 6 refuses with the typed error; after R1, Start refuses first with a plain `ErrNotPermitted`. It does **not** assert `Missing` through Start, because after R1 that assertion would let the "drop step 6" mutant survive. | **key the skip on "checker absent"** (the start passes, so the cell FAILs) |
| C23d | Direct cell on `permitFloor`: a person's actor, no checker, not a child, `gotham.sweep` → typed error, `Missing == gotham:watch`; the same with `s.parent` set and the parent's Start ∪ floor covering `gotham:watch` → admitted (step 3 runs before step 6) | drop step 6; separately, order step 6 before step 3 |
| C24 | Imported and seeded origins (section 4.6): part 1 cites B1's `TestNativeImporter_RefusesAnOrigin`; parts 2 and 3 seed through the store in an executor-package test: a person's run with `Origin: "schedule"` enqueues `gotham.sweep` → judged as a user parent's child and refused when not covered; with RouteStarts, an undeclared seeded `route:<name>` → child refused, a declared one → child covered by the arm's `Req` only; **part 4 (section 4.6, depends on F5-18 promise 15, ruling R-c)**: a `legacy-abo/0` archive carrying a core-owned row with an `Origin` is refused at restore staging. **Part 4 fails until promise 15 lands; the build does not wait for it.** | treat a stored system spelling as a grant regardless of the actor |
| C25 | Route start (`route:<name>`), **one case per kept arm (6)**, by a holder of the arm's `Req` who lacks `books:scan` (ABO) / `gotham:watch` (core) → admitted; an origin naming an undeclared arm → refused. **Owner:** per section 4.7. | apply the floor to route origins |
| C26 | Executor only (section 6.4): direct `Executor.Approve` on a plan run seeded through the store with `Origin: "route:<name>"` → refused, even when the approver holds Start, the floor and the arm's `Req`. F5-18 owns the P7 cell that makes this unreachable (`RouteStarts` and `Approval` exclusive). **Owner:** per section 4.7. | judge the route-origin plan's apply on Start plus floor, or on the arm's `Req` |
| C27 | Depth 2 (ruling D4(i)): a user holding `gotham:signal` and `gotham:cape` but not `gotham:watch` starts `gotham.beacon`; it enqueues `gotham.lookout` (row `None`; its Start is judged on gotham's system grants, `start.go:246-249`); `gotham.lookout` enqueues `gotham.rooftop`, whose floor `gotham:watch` ⊆ `gotham.lookout`'s Start → **admitted**, though the person never held `gotham:watch`. With the grandchild's floor outside `gotham.lookout`'s Start ∪ floor → refused. | credit only the top-level user parent's requirement (that is option (ii), unruled) |
| C28 | `relay-nudge` (addendum): a relay-nudge start of the kind its handle was minted for → no floor; the same origin on any other floored kind → refused at step 4′; a floored child of a relay-nudge run → refused (no parent credit). **Owner:** whichever of the #5087 build and B1's `relay-nudge` handle lands second adds the predicate case and this cell. | skip on the `relay-nudge` string alone; separately, give `relay-nudge` parents `child:` credit |
| C29 | Mirror cell (section 4.7): skips while `tasks.Permissions` has no `RouteStarts` field (`reflect`), FAILs (not skips) once the field exists without step 2 | (self-pruning: the FAIL forces the un-skip) |
| C30 | Batch-poll's `None` (ruling R-b (ii), section 8). Two assertions, both under the flip. (a) `core.ai.batch-poll` has **no route arm**: it declares no `RouteStarts` arm and is not one of the 6 kept arms. (b) It has **no generic-route start**: the generic start route does not admit a start of it for any principal. Both must hold for the `None` row to stand. Owner: the #5087 build, as an ABO-table cell beside C20; the route half follows section 4.7's second-lander rule. | grant batch-poll a route arm; separately, let the generic route start it. If either assertion cannot be written to pass, the fallback floor of section 8 applies instead. |
| C31 | Census's core residue (ruling R-b (i), section 2). After the core gates PR, `core.storage.census`'s Start requires the full seven-scope settings.manage expansion, and a holder of `core:system.manage` alone is **refused**. **Owner:** the core gates PR. #5087 cites it and adds no duplicate, as C24 part 1 cites B1's importer cell. | leave census's Start at `core:system.manage` alone |

## 10. Cost per file

| File | Change | Estimate |
|---|---|---|
| `core/tasks/corequirement.go` (new) + test | type, sentinels, validator | 0.4 d |
| `core/app/options.go`, `core/app/app.go` + test | field, `kernelConfig` copy | 0.1 d |
| `core/module/validation.go` | `ProblemStartCoRequirement` | < 0.1 d |
| `core/kernel/kernel.go`, `tasks_checks.go`, `core_kinds.go` + tests | Config field; `startCoRequirementProblems` (rows 1-11, completeness always armed); `CoreTaskKinds()`; window exemption | 0.55 d |
| `core/kernel/tasks.go` | build the map; pass it to the executor and taskhttp | 0.1 d |
| `core/internal/executor/options.go`, `executor.go`, `start.go`, `errors.go` + tests | Options field; `New` check; `permitFloor` and its wrapper (steps 1-6); the named `floorSkip` predicate with the `service:` declaration test and the `relay-nudge` case; the floor in `permitWindow`; typed error; cells C1-C4, C7b, C10-C11f, C13, C16-C17, C22a, C22c, C23, C23d, C24, C26, C28, C29 | 0.85 d |
| `executor/start.go` / `attempt.go` + tests | D1(i): coverage by the parent's admitted requirement, read from the parent's origin, including the `service:` and `relay-nudge` parent rows; C12a, C27 (C12c with RouteStarts) | 0.3 d |
| `core/internal/taskhttp/routes.go`, `start.go`, `control.go`, `definitions.go`, `problem.go` + tests | Deps field; `startRun` / `approveRun` pre-checks + `Denied` for floor **and** Start refusals (Q6); `can_*`; `mapError` | 0.6 d |
| `core/coretest/harness.go`, `core/examples/hello` | rows option plus a default `None` table; `hello`'s `None` rows (Q1) | 0.1 d |
| Test fallout from always-armed completeness | Completeness breaks every test that boots a kernel with a registered kind and builds `kernel.Config` directly: at least 7 test files in `core/kernel` and 3 in `internal/books`. Plan a kernel test helper that supplies `None` rows for a test's registered kinds, rather than editing each file by hand. | 0.25 d |
| **Core subtotal** | | **≈ 3.3 d** |
| `internal/books/task_start_corequirements.go` (new) | 141 rows + reason constants; class D's two floors (D2) | 0.3 d |
| `internal/books/options.go` + `task_start_corequirements_test.go` | unconditional field; C12b pair coverage, C19-C21 (C19d's oracle join), C22b, C30 | 0.45 d |
| **ABO subtotal** | | **≈ 0.75 d** |
| Later | OpenAPI extension on `startTaskRun` when F2-16 mounts it; one row per new kind | 0.1 d + minutes per kind |

**Scope moved by ruling R-b (i).** Census's six other core scopes are now work in
the core gates PR, not in #5087. The core and ABO subtotals above are unchanged: this
note's floor on census was already counted, and the six-scope Start is the core gates
PR's cost, which this note does not estimate. C30 and C31 are small cells and fit in
the existing estimates; C31 is the core gates PR's.

F5-18's RouteStarts work (about 1.5 days for the 6 arms) is outside this note. The
route items that move with it (section 4.7) are part of that estimate in whichever
order lands.

## 11. Risks

1. **B1 R1 and R2 are not on 2c2eb3713.** This note is pinned to B1 2c2eb3713. Until
   R1 lands, step 6 is the only refusal of P8. Until R2 lands, step 4′ is the only
   refusal of the forged system actor on a kind its module covers. The build waits
   for R1 (D6); it does not wait for R2. If R1 or R2 lands in a shape other than
   the unified start rule, sections 4.1 and 9 (C22, C23) change with it.
2. **Restore is an ordering promise.** The importer refusal has landed
   (`importer.go:97-99`). A `legacy-abo/0` archive carrying a core-owned keyspace row
   could still restore a run with an origin until B1's staging refusal lands (F5-18
   ordering promise 15, TO ADD). **The floor build does not wait for it (ruling
   R-c).** C24 part 4 fails until promise 15 lands (section 4.6).
3. **Steps 4′ and 6 refuse what Start admits at 2c2eb3713.**
   - A no-principal `Client.Start` with no origin passes Start there
     (`start.go:251-254`), but the floor refuses it on a floored kind.
   - Any kernel-internal or test caller that starts a floored kind that way breaks.
     None exists among the ABO class kinds, since no ABO caller of `tasks.Client`
     exists (section 4.2, P4).
   - Once R1 and R2 land, Start refuses both shapes first, and the two steps become
     defence in depth. Until then, Start and the floor disagree on these shapes for
     floored kinds only.
4. **Why step 4′ is needed on ABO.** Without it, a forged `books` system actor would
   pass the `books:scan` floor **once a books kind naming `books:scan` in its Start
   registers**.
   - Step 4 judges against `systemChecker(actor.System)`, and `systemPerms` is the
     union of the module's kinds' Starts (`start.go:314-342`).
   - The t7 converter maps HEAD's `scan.trigger` to `books:scan`
     (`internal/server/kinds_t7.go:722`, kinds prefixed `books.` at `:45`). A
     library.view-only list keeps `AllOf(books:scan, books:view)` (`:740`).
   - Those t7 kinds are among the 120 not yet registered. Today no registered books
     kind names `books:scan` in its Start (C22b's precondition).
   - Step 4′ refuses the forged shape (system actor, no skip origin, no checker)
     before any grant is consulted. C22b and C22c pin that.
   - The residue is a `ModuleClient` start outside a request (step 4). It is judged
     against its module's own grants, the same reach Start gives it.
5. **D1(i) can narrow where rows disagree.** A child whose floor its parent's
   admitted requirement does not literally name is refused, where HEAD admitted it
   (HEAD ran no per-child check, section 4.4). C12b lists every known pair at boot.
   A failing pair fails the PR and is escalated, never fixed by flooring the parent.
6. **taskhttp is unmounted.** P1-P3 are unit-level until F2-16. Until then the only
   live enforcement is `permitFloor`, for P4, P5 and P7.
7. **Two checks on approve.** The handler pre-check and `permitFloor` can drift.
   C7a and C7b pin both.
8. **Completeness couples core to the app.** A core PR that registers a new core
   kind (`core.backup.*`, `core.updater.*` when they register) fails ABO's boot
   until ABO's row lands. This is intended, and it is the same repo, so the same PR
   adds the row.
9. **Owner-route answer shape.** An ABO owner route that calls `Client.Start` must
   map `*StartCoRequirementError`. Otherwise the floor answers with a generic 403
   (`tasks.actor_not_permitted`).
10. **Core residue that no floor can reach.**
    - **Closed for census (ruling R-b (i)).** Census's floor restores `books:scan`
      and `books:settings.manage`. The core gates PR takes the six other `core:*`
      scopes of HEAD's settings.manage expansion, by the same rule it applies to
      release-holds, and carries cell C31. Owner: the core gates PR. The risk stays
      only as a dependency: until that PR lands, census's Start is
      `core:system.manage` alone.
    - **Conditional for batch-poll (ruling R-b (ii)).** Batch-poll is scheduled, so
      it has no floor. Its Start, even as `rbac.OperatorRequirement()`, lacks
      `books:settings.manage`. The `None` stands only while cell C30 proves no route
      arm and no generic-route start. If it cannot, the fallback floor of section 8
      applies, and it needs a row 11 exception.
11. **Describe sees module kinds only.** A missing core-kind row fails a real boot,
    not CI's describe. C14c and an ABO unit test (C20) close that.
12. **Route arms depend on F5-18's proof, for the 6 kept arms.** The floor skips
    `route:<name>` on the premise that each arm's `Req` equals HEAD's route
    requirement (section 2.1's table). An arm wider than HEAD would widen with no
    floor to catch it. F5-18 owns that proof, per arm. Any arm beyond the 6 is
    refused at step 2.
13. **The 50 `None` rows give parity only if the generic route is mounted with the
    legacy stop** (F5-18 ordering promise 6).
    - Their only HEAD start, `POST /tasks/:name/run`, is refused under the flip.
    - Their native start is the generic route (P1).
    - If the flip ships the legacy stop without mounting the generic route, these
      kinds have no user start at all.
14. **Ruled narrowings: no cell may restore them.** Five narrowings were ruled (by
    the owner or the coordinator), not overlooked:
    - the 10 dropped settings arms (section 2.1);
    - the window's settings-only route (section 2.1);
    - D1(i) refusals of uncovered children (section 4.4);
    - step 4′ at 2c2eb3713 (D1(a));
    - step 6 before R1.

    A cell or a row that re-admits a settings-only holder to any of them widens
    against a ruling. C20's mutants and the reviewer's checklist name them.

## 12. Alternatives

- **The hybrid** folds `books:scan` (`books:edit`) into each kind's `Perms.Start` and
  sets `Perms.Approve` to the settings requirement. It changes the field that four
  other rules read:
  - the cancel fallback (`mayCancel`, `control.go:202-205`), which would need a
    `Perms.Cancel` on all 64 kinds as well;
  - both decide fallbacks;
  - the module system actor's `systemPerms` union (`start.go:314-342`), which would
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
| Q9 | Superseded by amendment 3 D2 for census and release-holds. Batch-poll keeps `None` with a corrected reason, now conditional on C30 (ruling R-b (ii)). | 8 |
| No checker, no origin (amendment 2) | Refused (step 6). Once B1's R1 lands, Start refuses it first and step 6 is defence in depth. | 4.1 step 6, risk 3, C23, C23d |
| Step 4′ (amendment 2, as amended by D1(a)) | A system actor with no skip origin and no checker is refused by the floor. That is a floor-only refusal: at 2c2eb3713 it is stricter than Start, which admits the forged shape on kinds the module covers. After R1+R2, Start refuses it first. The cells cover a books kind and the floor function directly. | 4.1 step 4′, 4.2 P4c, risk 4, C22a-c |
| Approve of a route-started plan (amendment 2) | Unreachable: F5-18's P7 makes `RouteStarts` and `Approval` exclusive, and F5-18 owns that cell. A defence-in-depth branch in `Executor.Approve` refuses it. Every apply is judged on Start plus floor against the approver. | 4.3, 6.4, C26 |
| Class D reason; nil table (amendment 2) | A nil table is an empty one. The class-D `None` reason is withdrawn by D2. | 3.4 row 10, 8 |
| Origins | The floor-skip predicate covers `schedule`, `outbox` and `child:<run>`; `service:<service>:<core run>` only when declared (D5); `relay-nudge` only for its own kind. `route:<name>` skips for the 6 kept arms and is judged on the arm's `Req`. An origin cannot be imported (`importer.go:97-99`); restore staging is promise 15. | 4.1, 4.6, 4.7, C11, C24, C25, C28 |
| Items 20/24 (owner, amendment 3) | Require both. The 10 settings arms and the window arm are dropped; 6 arms are kept; the ruling changes 0 rows (that count predated D2; D2 gives 65 floors and 76 `None` of 141). | 2.1, 4.1, 4.2, 8, C10, C12c, C20, C25, risk 14 |
| D1 (amendment 3) = (a) | Step 4′ is a floor-only refusal, stricter than Start at 2c2eb3713. The claim that B1's Start applies the same rule is removed. Both states of Start are described (addendum). | 1, 4.1 step 4′, C22a-c |
| D2 (amendment 3) | Census and release-holds are floored `AllOf(books:scan, books:settings.manage)`. Batch-poll stays `None` with `reasonScheduledResidue`, conditional on C30 (R-b (ii)). Census's core residue is owned by the core gates PR (R-b (i)). | 2, 8, C17c, C20, C30, C31, risk 10 |
| D3 (amendment 3) | "Require both" narrows only the 10 dual-arm cases and the window. The 50 single-arm settings kinds keep HEAD's rule, and C19d derives that from the HEAD oracle. | 2, 8, C19d |
| D4 (amendment 3) = (i) | At depth 2 the user-parent row credits a child-parent's Start, as HEAD did. Option (ii) is filed as a follow-up. | 4.4, C27 |
| D5 (amendment 3) | The `service:` skip requires B1's declaration conditions. An undeclared stage is refused by step 4′. | 4.1, 6.3, C11d |
| D6 (amendment 3) | The design does not wait on R2. The build waits for R1 on B1's tip. | Status, 4.5, risk 1 |
| R-b (i) (2026-11-28 14:58 EST, coordinator) | The core gates PR also takes census's six other core scopes, by the same rule it applies to release-holds, with a cell: census's Start requires the full seven-scope settings.manage expansion after that PR, and a holder of `core:system.manage` alone is refused. Risk 10's census half is closed. Census's core work moves into the core gates PR. | 2, 8, 10, risk 10, C31 |
| R-b (ii) (2026-11-28 14:58 EST, coordinator) | Batch-poll's `None` is accepted only with a cell proving that, under the flip, it has no route arm and no generic-route start. If either cannot be proven, it gets a class D style floor matching its HEAD residue. Core rows are 2 floors and 5 `None`, conditional on C30. | 8, risk 10, C30 |
| R-c (2026-11-28 14:58 EST, coordinator) | The build does not wait for F5-18 ordering promise 15. The C24 part that depends on it fails until promise 15 lands. Replaces the "not ruled" sentence. | Status, 4.6, 4.7, risk 2, C24 |
| F5-18 news (2026-11-28 14:58 EST, coordinator) | The owner refused a guard exemption for the schedule kit. `Enqueues` becomes a declared `tasks.Common` field. B1 is re-pinned when R1 lands. This note had assumed no guard exemption. | 4.1 step 3, 4.4, Remaining |
| R-a (2026-11-28 14:58 EST, coordinator) | Accepted as written. Question (asked 13:52): row totals changed; applying D2 floors census and release-holds, so the 7 core rows are 2 floors and 5 `None`, and the totals are 65 floors and 76 `None` of 141 (the earlier "0 of 141 changing" predated D2). Ruling: accepted as D2's intended effect. With R-b (ii)'s fallback the totals read 66 floors and 75 `None` if C30 fails. The batch-poll row 11 question stays undecided until C30's result. | Amendment 4, 2, 2.1, 8 |
| Unified start rule (amendment 3 addendum, ruled 13:10 EST) | Start admits a system actor only when the executor vouches for it. Step 4′ stays as the floor's own refusal. | 4.1 step 4′, C22 |
| `relay-nudge` (amendment 3 addendum) | Recommended taken: it skips the floor only for the kind it is minted for, never for another kind, and confers no parent credit. | 4.1, 4.4, 4.2 S6, C28 |

**Remaining:**

1. **B1's R1 lands on B1's tip.** The build starts then. Re-check `start.go:245-258`
   and the step 4′ and step 6 states against the R1+R2 commit.
2. When B1 mints `relay-nudge`, confirm that the handle names its kind (section 4.1).
   If it does not, the predicate gives no skip.
3. When B1's R1 lands, re-pin B1's cites and re-read how `Enqueues` is declared in
   `tasks.Common` (section 4.4).
4. If C30 cannot be proven, decide the batch-poll fallback floor and its row 11
   exception (section 8). Until then the row stays `None`.
5. F5-18 ordering promise 15 is **not** a wait (ruling R-c). C24 part 4 fails until
   it lands.

**Re-pins from earlier bases to 2c2eb3713:**

- `origin.go`:
  - `systemOrigin` 70-72 → 85-87;
  - `admitsSystemStart` 86-98 → 103-117, with the same-module test at :97 → :116;
  - `recordOrigin` 100-109 → 120-128 (:105-106 → :124-125);
  - the handles 111-125 → 133-152;
  - `ScheduleStager` 200-206.
- kernel:
  - `taskStartProblems` 310-319 → 361- (its call :127 → :135);
  - `tasksNeeded` 151-168 → 157-;
  - `executorCatalog` 253-266 → 262-;
  - `taskhttp.Deps` :421 → :432;
  - `kt.server` :437 → :448;
  - SEC-9 (`viewStartScopes`, :247, gone) → `tasks_checks.go:196-202`;
  - the R3 namespace rule → `tasks_checks.go:105,189`.
- `start.go`, from the 9ae4c764b base:
  - `permitWindow` 260-278 → 272-290;
  - `systemPerms` 321-349 → 314-342;
  - `CheckOutboxStart` (start.go:305-316) → `CheckSystemStart` / `CheckServiceStart`
    (`origin.go:268-311`).
- Other files:
  - `holds.go:63` → `:68`;
  - `kinds_t7.go` :43/:721/:739 → :45/:722/:740;
  - the importer now refuses (`importer.go:97-99`).
- W6 cites are unchanged at ade73714e (`corequirement.go:66-71,134-149,179-232`;
  `app.go:383`; `authoff.go:35-37`).

<!-- file: core/docs/README.md -->
<!-- guid: 214107ea-df78-49ba-8a82-f760bcfe3993 -->

# Building an app on mediacore

mediacore (`github.com/falkcorp/mediacore`) is the engine under the audiobook organizer: identity and
permissions, config, an embedded Pebble store, tasks and schedules, events, metrics, logging, backup,
health, the updater, HTTP routing and a React shell. An app is a `main` package that calls `app.New`
with one or more **modules**. A module declares what it owns in a static **manifest** and records what it
contributes in **Register**; core boots, wires and serves the rest.

This guide is for people writing a module or a new app. Two other references sit beside it:

- **[reference/](reference/README.md)**: every config key, permission, storage owner, task kind, event
  topic, metric family and route core registers by itself. It is generated (`make -C core coredoc`) and
  checked in CI, so it is never stale.
- **The design specs** in the app repo's `docs/specs/platform-core/` (06 is the app SDK, 05-* the
  subsystems). This guide cites them as `06 §6.4`; you never need them to build a module.

Status: **v0**. The API can still change between minor versions (see [Upgrading](#upgrading-and-the-compatibility-promise)).

## Contents

1. [Quick start](#quick-start)
2. [The module contract](#the-module-contract)
3. [Lifecycle: what happens at boot](#lifecycle-what-happens-at-boot)
4. [Routes](#routes)
5. [Permissions](#permissions)
6. [Config](#config)
7. [Storage](#storage)
8. [Task kinds](#task-kinds)
9. [Events](#events)
10. [Hooks, workers, health and metrics](#hooks-workers-health-and-metrics)
11. [The web UI: shell slots and the `@mediacore/*` packages](#the-web-ui)
12. [Testing with coretest](#testing-with-coretest)
13. [Upgrading and the compatibility promise](#upgrading-and-the-compatibility-promise)

## Quick start

The smallest complete app is [`examples/hello`](../examples/hello): one module with a keyspace, a
migration, a route, a permission, a task kind and a web page. Copy it.

```sh
cd core
go run ./examples/hello/cmd/hello          # serves on core.http.listen
make hello                                 # the same, with the web bundle built and embedded
go test ./examples/hello/...               # its end-to-end and crash tests
```

An app's `main` builds `app.Options` and hands `app.New` its modules:

```go
a, err := app.New(ctx, app.Options{
    AppID:        "hello",       // [a-z][a-z0-9]{1,15}: env prefix HELLO_, metric and API namespaces
    DisplayName:  "Hello",
    Version:      version,       // your release version, a constant (nothing is linked with ldflags)
    StateDir:     "hello-state", // default; HELLO_CORE_PATHS_STATE_DIR overrides it
    IdentityBoot: true,          // core users, roles, sessions, API keys and audit
    TasksBoot:    true,          // core's executor, scheduler and task routes
    TaskStartCoRequirements: hello.StartCoRequirements(),
    Args:         os.Args[1:],
}, hello.New())
if err != nil { /* a *module.ValidationError lists every problem at once */ }
err = a.Run(ctx) // serves until ctx ends (SIGINT/SIGTERM in main), then stops in reverse order
```

The `*Boot` switches (`IdentityBoot`, `TasksBoot`, `IntegrationsBoot`, `BackupBoot`) and `Updater` turn
on whole core subsystems; [reference/](reference/README.md) is what core registers with all of them on.
`TaskStartCoRequirements` needs one row for every task kind the app can register, core's included
(`app.CoreTaskKinds()`): a row either floors the kind with an extra app permission or says, in `None`,
why it needs none. Boot fails when a kind has no row, so a new kind is never startable by accident.

## The module contract

A module is two methods (`module.Module`):

```go
type Module interface {
    Manifest() module.Manifest           // static: what you own. Pure, no I/O, same answer every call.
    Register(r *module.Registrar) error  // what you contribute, recorded on r. No side effects.
}
```

**Manifest** (`module.Manifest`) declares ownership, so core can validate and reserve it before any code
runs, and keep it reserved while the module is disabled:

| Field | What it declares |
| --- | --- |
| `ID`, `Version`, `DisplayName` | Your module ID (`[a-z][a-z0-9]*`) is your namespace everywhere: routes under `/api/<id>/v1`, permissions `<id>:…`, keyspace `m/<id>/`, config `modules.<id>.…`, task kinds and topics `<id>.…`. |
| `MinCoreVersion` | The lowest `version.Version` you run on. Boot refuses an older core. |
| `DefaultEnabled` | Whether the module runs until an operator sets `core.modules.<id>.enabled`. |
| `Permissions`, `Roles` | Your permission catalog and seed roles ([Permissions](#permissions)). |
| `Settings` | Your config sections, `module.Settings(section)` ([Config](#config)). |
| `Storage` | Your keyspace, its migrations and derived indexes ([Storage](#storage)). |
| `TaskLedger` | Every task kind you can register, so runs stored by an older build are held, not orphaned, while you are disabled. |
| `PublicRoutes` | The reviewed list of route names that answer without sign-in. |
| `UI` | The page, nav and settings-panel IDs your web module fills ([The web UI](#the-web-ui)). |
| `Requires` | Capabilities you need from other modules or the app. |

**Register** records contributions on the `Registrar`. Each call is data: nothing is served, started or
written until boot has validated every module. Return `r.Err()` at the end; the Registrar collects every
problem instead of stopping at the first.

```go
func (m *Module) Register(r *module.Registrar) error {
    d := r.Deps()                                   // logger, metrics scope, storage, secrets, events, config…
    svc := &service{names: d.Storage.Keyspace.Sub("name")}
    registerGreeting(r.HTTP(), svc)                 // routes on your /api/<id>/v1 group
    r.Resources("name")                             // resource kinds your tasks read or write
    r.Tasks(countTask(svc))                         // task kinds
    return r.Err()
}
```

The other `Registrar` methods: `Hook`, `Worker`, `Health`, `StartupSteps`, `Topics`, `Subscribe`,
`OutboxHandler`, `Backup`, `Diagnostics`, `Lanes`, `ChangeSink`, `DerivedIndex`, `Adapter`,
`AICapability`, `AuthMethod`, `LogPathRules`, `MountLegacy`. Their doc comments say what each records.

`r.Deps()` (`module.Deps`) is everything core hands a module: `Log` (a logger with `module=<id>`),
`Metrics` (your metrics scope), `Storage` (your keyspace handles), `Secrets`, `State` (your state
directory), `Config`, `Events` (your publisher), `Outbox`, `Backup`, `Startup`, the narrowed `Auth`
views, `ExtendStart` and `RequestRestart`. Never reach for a process global (`slog.Default`, the global
meter or HTTP mux): core never touches them, and tests boot many apps in one process.

## Lifecycle: what happens at boot

`app.New` runs boot phases P0 to P8 (06 §6.5.1); `Run` starts things. In order:

1. **P0 config.** Resolve the state directory, read the config file, environment and flags.
2. **P1 manifests.** Read every manifest, validate namespaces and collisions, resolve enablement and
   `MinCoreVersion`. Every problem is reported together as a `*module.ValidationError`.
3. **P2-P4 storage.** Open the store, check every owner's claims, run pending migrations (with a
   checkpoint first), build core's stores.
4. **P5 services.** Build core's services: identity, events, tasks, integrations, backup.
5. **P6 Register.** Call each enabled module's `Register`. A disabled module's `Register` is never called.
6. **P7 checks.** Validate the recorded contributions (permissions exist, task kinds are in the ledger
   and have start rows, routes have permissions…).
7. **P8 router.** Build the HTTP handler and the OpenAPI documents.
8. **Run.** Start hooks in module order, then workers, the executor and scheduler, then listen and report
   ready. On shutdown everything stops in reverse, each step bounded by a deadline.

`app.Describe` runs the same phases up to the router without starting anything; it is how
`hello openapi` writes `core/openapi/core.json`.

## Routes

```go
httpapi.Handle(r.HTTP(), httpapi.Route{
    Method:  http.MethodGet,
    Path:    "/greeting",                // relative to /api/<id>/v1
    Name:    "getGreeting",              // lowerCamel, unique in the module; the OpenAPI operationId
    Perm:    rbac.Need(PermRead),        // REQUIRED: the zero value is refused
    Summary: "Greet a name",
}, func(ctx context.Context, in *httpapi.In[GreetingQuery]) (Greeting, error) { … })
```

The request type's fields bind from the path, query and JSON body (strict by default: unknown fields
are a 400 unless `Lenient`); the response is encoded as JSON and documented in OpenAPI. Return
`httpapi.Invalid(httpapi.Field(...))` and the other `httpapi` errors for problem responses. Every route
runs behind core's chain: request ID, logging, rate limiting (`RateClass`), authentication (stage 12) and
permission (stage 13). `Guards` add identity requirements (`Interactive`: no API keys; `Owner`: owner
step-up). `ETag: true` gives conditional GET and `If-Match` writes.

`rbac.Public` makes a route answer without sign-in, and only when its name is in
`Manifest.PublicRoutes`. Use `httpapi.HandleRaw` only when you must own the response stream (downloads,
SSE).

## Permissions

Declare every permission you check in `Manifest.Permissions`; boot refuses a requirement that names an
undeclared one.

```go
Permissions: []rbac.PermissionSpec{
    {Name: "hello:read", Title: "Read greetings", Class: rbac.ClassView, DefaultGrants: []rbac.RoleName{"viewer", "editor"}},
    {Name: "hello:admin", Title: "Run hello maintenance"},
},
```

`Class` is `ClassAction` (default) or `ClassView`. `DefaultGrants` puts it in core's seed roles;
`Implies` grants others in your namespace with it. Mark a permission `Sensitive` when holding it should
need a person's own sign-in (never an API key). `core:admin` holds everything. In a handler,
`rbac.RequireAll(ctx, perms...)` checks extra permissions beyond the route's own. Core's permissions are
in [reference/permissions.md](reference/permissions.md).

## Config

A config section is a Go struct with defaults, declared once and listed in the manifest:

```go
type Settings struct {
    Greeting string        `json:"greeting"`
    Limit    int           `json:"limit" reload:"restart"`
    APIKey   string        `json:"api_key" secret:"" protect:"admin"`
}

var settings = config.Define[Settings]("modules.hello", Settings{Greeting: "Hello", Limit: 64},
    config.Docs(map[config.Path]string{"modules.hello.greeting": "The word before the name."}))

// Manifest: Settings: []module.SettingsSection{module.Settings(settings)}
// Register:  h := module.Setting(r, settings); h.Get().Greeting; h.OnChange(func(ctx, prev, next *Settings) {…})
```

Keys live under `modules.<id>`. Tags: `reload:"restart"` or `reload:"boot"` (default: live, the handle
updates in place); `protect:"interactive|admin|owner|operator"` for who may change it; `secret:""` for a
value kept in the secrets store and never returned. Operators set keys in the config file, as
environment variables (`<APP>_HELLO_GREETING`) or flags, and admins through the settings API.
Core's keys are in [reference/config.md](reference/config.md).

## Storage

Declare a keyspace and get handles scoped to `m/<id>/`; you cannot read or write any other owner's keys.

```go
Storage: storage.Spec{
    Keyspace: true,
    Migrations: []storage.Migration{
        {Version: 1, Name: "seed-names", Compat: storage.Additive, Seed: true, Up: seedNames},
    },
},
```

`d.Storage.Keyspace` is a `storage.Keyspace`: `Get`, `Set`, `Delete`, `Scan`, `Sub(prefix)` and batches.
Migrations are versioned and run at boot, after a checkpoint, in version order; `Compat` says whether an
older binary can still read the data (an incompatible step raises the owner's reader level so a
rollback refuses to start on it). Mark prefixes `Serialized` when every write there must carry an
expectation (compare-and-set). Derived indexes (`Spec.Derived` plus `Registrar.DerivedIndex`) are
rebuilt by a task when their definition changes. Keep per-module files under `d.State`, never loose in
the state directory. Core's owners are in [reference/storage.md](reference/storage.md).

## Task kinds

Long or scheduled work is a task kind, never a goroutine you start. The executor gives you persistence
across restarts, cancellation, progress, permissions, a run history and parallelism.

```go
tasks.Task("hello.count", tasks.TaskSpec[CountParams, CountResult]{
    Title:   "Count recorded names",
    Help:    "Sums the per-name counters. Read-only.",
    Effects: tasks.ReadOnly(tasks.Res("hello", "name")),
    Perms:   tasks.Permissions{Start: rbac.Need(PermAdmin), Manage: rbac.Need(PermAdmin)},
    Resume:  tasks.ResumeFromZero,
    Run: func(rc *tasks.RC, p CountParams) (CountResult, error) {
        res, err := tasks.RunItems(rc, tasks.CPU(), items, perItem, tasks.ItemsOptions[Item]{})
        …
    },
})
```

`Effects` names the resources a run reads or writes, so conflicting runs are serialized. `Resume` says
what happens to a run the process stopped in the middle of: every kind must choose. `tasks.RunItems`
fans a collection out over a bounded worker pool (`tasks.CPU()` for CPU-bound work); use it for any
loop over a large collection instead of a plain `for`. `Schedule` (via `tasks.ScheduleFromConfig`) is a
kind's one timer. Other shapes: `tasks.Fixer` (needs `Approval`) and `tasks.Batch`. List every kind in
`Manifest.TaskLedger` and give it a row in the app's `TaskStartCoRequirements`. Core's kinds are in
[reference/tasks.md](reference/tasks.md).

## Events

Topics are versioned, typed, declared and permission-gated:

```go
var Greeted = events.NewTopic[GreetedPayload]("hello.name.greeted.v1")

r.Topics(Greeted.Spec(events.TopicSpec{Permission: rbac.Need(PermRead)}))
events.Publish(d.Events, ctx, Greeted, name, GreetedPayload{Name: name})   // never blocks, never errors
r.Subscribe(events.On(Greeted, "hello.audit", func(ctx context.Context, e events.Envelope[GreetedPayload]) { … }))
```

Names are `<id>.<noun>[.<qualifier>].<verb-past>.v<N>`; a breaking payload change is a new `vN+1`
topic. The bus is in-process and best-effort. For an event that must not be lost, declare the topic
`Durable` and write it through `d.Outbox` in the same batch as the change it describes; a registered
`OutboxHandler` consumes it at least once. `Realtime` exposes a topic to the web UI's `useTopic`;
`Notify` lets users subscribe notifications to it. Core's topics are in
[reference/events.md](reference/events.md).

## Hooks, workers, health and metrics

- **Hook** (`Name`, `Start`, `Stop`): one-time start and stop work. Call `d.ExtendStart(step)` per real
  step of a long start so the service manager does not kill it.
- **Worker** (`Name`, `Run`, `Policy`): a supervised long-running loop that must return when its context
  ends. `Policy` says what an early exit means: `DegradeOnExit` marks it unhealthy and keeps serving,
  `StopAppOnExit` shuts the app down.
- **Health** checks feed `/api/core/v1/health` and readiness; `StartupSteps` report boot progress.
- **Metrics**: create instruments on `d.Metrics.Meter()`. Names must start with the scope's prefix
  (`<namespace>.<id>.`), histograms need a unit and a declared `d.Metrics.View`, and counters must not
  end in `total` (the exporter adds `_total`). Core's families are in
  [reference/metrics.md](reference/metrics.md).
- **Logging**: use `d.Log`. Values that may carry secrets are redacted by core's redactor; add
  `LogPathRules` for paths with user data in them.

## The web UI

The browser side is three packages, versioned in lockstep with the Go module:

| Package | What it is |
| --- | --- |
| [`@mediacore/shell`](../web/packages/shell/README.md) | The app shell: `createShell`, `defineModule`, routing, auth, realtime, toasts, settings forms and the Vite presets. |
| [`@mediacore/api-client`](../web/packages/api-client/README.md) | A typed client generated from core's OpenAPI document. |
| [`@mediacore/ui-kit`](../web/packages/ui-kit/README.md) | The theme factory and presentational components. |

A web module fills the slots its Go manifest declared in `Manifest.UI`. The manifest's TypeScript twin,
`manifest.gen.ts`, is generated from `Manifest()` (`ui.WriteManifestTS`), so the IDs cannot drift:

```ts
export const helloModule = defineModule(manifest, {
  routes: [{ id: 'greeting', path: 'greeting', lazy: () => import('./GreetingPage'), title: 'Greeting' }],
  nav: [{ id: 'hello', label: 'Hello', icon: WavingHandIcon, to: 'greeting', goKey: 'e' }],
  settingsPanels: [{ id: 'hello', label: 'Hello', lazy: () => import('./HelloSettings') }],
});

createShell({ app: { id: 'hello', displayName: 'Hello' }, modules: [helloModule] }).mount('#root');
```

Inside a page use the shell's hooks: `useApi`, `usePermission`, `useAction`, `useTask`, `useTopic`,
`useToast`, and `SchemaForm` for a settings panel driven by your section's JSON schema. The Go side
serves the built bundle through `app.Options.UI` (`ui.Bundle`); `examples/hello/ui_embed.go` embeds it
behind the `embed_frontend` build tag.

## Testing with coretest

`coretest` boots a real App in process (in-memory store, temp state directory, no listener):

```go
h := coretest.New(t,
    coretest.WithModules(hello.New()),
    coretest.WithUser("viewer", "hello:read"),        // a user holding exactly these permissions
)
var g hello.Greeting
if code := h.As("viewer").GetJSON(t, "/api/hello/v1/greeting?name=ada", &g); code != 200 { … }

coretest.AssertPermission(t, h, "GET", "/api/hello/v1/greeting", "hello:read") // denied without it
coretest.AssertRoutesHavePermissions(t, h)
res := h.RunTask(t, "hello.count", hello.CountParams{})                       // runs to completion
```

Also: `WithDisabled` and `AssertModuleInert` (a disabled module touches nothing), `Reboot` (restart over
the same store), `WithRuns` (seed stored runs), `coretest.NewStore` for storage-only tests, and fakes for
AI, downloads, mail, notify and providers. Each harness owns its logger and state, so tests can run in
parallel. `coretest/crashmatrix` breaks a boot at every durable write, rename and fsync
and checks what the next boot makes of it.

## Upgrading and the compatibility promise

- **v0 (now):** no compatibility promise. Incompatible changes bump the minor version and carry a
  changelog entry that starts with `BREAKING:`. Additive changes bump the minor; fixes bump the patch.
- **v1 and later:** semantic versioning. A deprecated Go identifier gets a
  `// Deprecated: use X; removed in vN+1.0.0` line and stays for at least two minor releases and 90 days;
  `staticcheck` flags its use in your CI. Bad releases are retracted in `go.mod`, never deleted.
- **Outside every promise:** `kernel/`, `internal/` and `examples/`. Do not import them.
- **Versions:** `version.Version` is the running core's version; `Manifest.MinCoreVersion` is checked
  against it at boot. The npm packages always carry the same version as the Go module.
- **Updating:** `go get github.com/falkcorp/mediacore@vX.Y.Z` and bump the three `@mediacore/*`
  packages to the same version together. Regenerate anything generated from core
  (`manifest.gen.ts`, the API client) and read the changelog's `BREAKING:` entries.

## Working on core itself

`make -C core ci` is the merge gate. When you add, remove or change a config key, permission, storage
owner, task kind, event topic, metric or route in core, run `make -C core coredoc` and commit the
regenerated [reference/](reference/README.md); `coredoc-gate` fails CI otherwise.

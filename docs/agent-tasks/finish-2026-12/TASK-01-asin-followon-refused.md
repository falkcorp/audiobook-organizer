<!-- file: docs/agent-tasks/finish-2026-12/TASK-01-asin-followon-refused.md -->
<!-- guid: 3cd76d75-e14d-4dbb-a83a-ed349b998ac4 -->

# TASK-01: the ASIN backfill that follows a metadata apply is refused

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Topic:** `asin-followon-start`

Start with the shared start block in [README.md](README.md).

## Problem

After a metadata apply, books still missing an ASIN or ISBN are queued for a live
`books.metafetch.asin-backfill` run. On production (2026-12-17, five times in three
minutes, build v0.235.14) every one of those starts was refused:

```text
enqueue metafetch.asin-backfill for N book(s) failed; they wait for the scheduled walk:
executor: actor not permitted: module books's system actor does not hold
books.metafetch.asin-backfill's start requirement
```

Effect: the follow-on never runs, so applied books wait for the scheduled walk.

## Why it happens (verify each point before you change anything)

1. The queue is `internal/metafetch/asin_backfill_queue.go` (books-side debounce,
   30 s). Its flush calls `asinBackfillOnCore.start` in
   `internal/server/asin_backfill_on_core.go`, which calls `startLiveOnCore`:
   `client().Start(ctx, kind, tasks.StartRequest{Mode: live, Trigger: manual})` with the
   **module's** task client, so the actor is the books system actor.
2. The kind's start requirement is `kindStartRequirement()` in
   `internal/plugins/metafetch/kinds.go`: `rbac.AllOf(settingsManageScopes...)`, which
   includes `core:system.manage`.
3. Core refuses in `moduleReach` (`core/internal/executor/start.go`): the system actor's
   checker is built by `systemPerms`, which drops every scope the catalog marks
   AuthRequired. `core:system.manage` is AuthRequired, so the system actor can never hold
   `settings.manage`. The only way past is `Perms.SystemStart` with an origin that
   `admitsSystemStart` (`core/internal/executor/origin.go`) accepts.
4. A plain module-client start has origin `originNone` and no parent. The only
   `originNone` case `admitsSystemStart` accepts is the **arrival of a kind that declares
   `Debounce`**, by its own module's system actor.
5. `wireDedupRescoreStarter` in the same file uses `startLiveOnCore` for
   `books.dedup.rescore` the same way. Check whether it has the same failure.

## Finding (2026-12-19): Debounce cannot go on the existing kind

`core/tasks/definition.go` refuses **Debounce with a Schedule**, and
`books.metafetch.asin-backfill` is scheduled (the nightly walk). So the steps below
apply to a **new, unscheduled kind**, e.g. `books.metafetch.asin-backfill-books`,
that runs the same body (`asinBackfillCore`) on the held book ids. Copy
`checkBookNative` in `internal/plugins/dedup/kinds_check_book.go`: it uses
`taskkit.SetDebounce` (sets `Debounce` and the reviewed `DebouncedStartReason`
together) with `ParseSubjects`, and reads the ids from `params.Subjects`. Params are
`tasks.DebounceParams{Subjects: []entity.Ref}` with book refs. Adding a kind touches the
hand-kept kind tables (grep the repo for `dedup.check-book` to find every list a kind
appears in: about 40 files, mostly goldens and tests). Budget for that. Then point
`asinBackfillOnCore.start` at the new kind (Live only: a Debounce start is Live-only)
and drop the books-side status check, since a held start makes no run.

## What to build (the intended design; review it adversarially first)

Move the debounce into core instead of keeping a books-side timer:

1. On the new kind's definition (`asinBackfillNative` in
   `internal/plugins/metafetch/kinds.go`) set `c.Debounce` (read
   `core/tasks/definition.go` for the field and its rules; the window is 30 s,
   `metafetch.DefaultASINBackfillDebounce`) and `c.Perms.SystemStart` to a reviewed reason
   string. Copy the style of `systemStartReason` in `internal/plugins/deluge/kinds.go`.
   `definition.go` refuses Debounce without SystemStart, so both go together.
2. Check how a Debounce kind merges the held starts' params (book ids). If core merges
   subjects rather than params, make the params carry what the merge needs, or derive the
   book list from the subjects. Read `core/internal/executor/debounce.go`.
3. Make the queue's flush (or the apply path directly) start the kind once per apply; core
   then holds and merges. Delete the books-side timer only if core's debounce fully
   replaces it, including the "don't start while one is queued" status check
   (`asinBackfillOnCore.status`). If you keep the books timer, say why in the PR.
4. Do the same for `books.dedup.rescore` if step 5 above shows it is refused too.
   If it is not refused, explain why in the PR.
5. A person's manual start from the UI must still require `settings.manage`.
   `SystemStart` only applies to the system actor.

If core's Debounce cannot carry a per-start book list, stop and write up the options in
the PR description instead of inventing a new core origin. Adding a new origin to
`core/internal/executor/origin.go` needs the owner.

## Do not edit

- `core/internal/executor/origin.go` and `start.go` (core's permission rules).
- `internal/server/batch_apply_*.go` (TASK-02 and the save-first apply own them).

## Tests

- A test in `internal/server` that builds the real module task client (copy the rig
  from an existing `*_on_core_test.go`), starts the ASIN follow-on as the queue does, and
  asserts it is accepted. Run it on `main` first and confirm it fails with
  `actor not permitted`.
- A test that a person without `settings.manage` is still refused.
- `go test ./internal/plugins/metafetch/... ./internal/metafetch/... ./internal/server/ -run 'ASIN|Rescore'`
- `make -C core ci-gates` is not needed unless you touch `core/`.
- `go test ./internal/arch/...` (the enqueue-site and kind tables are hand-kept).

## Done when

- The follow-on start is accepted in the new test, and the refusal is gone.
- `changelog.d/` fragment (headerless). Check this row off in `HANDOFF.md`.

<!-- file: docs/agent-tasks/scan-side-by-side/TASK-01-core-per-item-writes.md -->
<!-- guid: b397098c-32b0-424c-887f-21607eb200bb -->

# TASK-01 — Core: per-item writes and held subjects

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Depends on:** none

## ⛔ START HERE

```bash
REPO=/path/to/audiobook-organizer   # adjust to your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/scan-side-core" -b agent/scan-side-core origin/main
cd "$REPO/.worktrees/scan-side-core"
```

Read [README.md](README.md) first (design, holes H4, H5, H7, H9).

## Goal

Let a run with a kind-wide write that it only touches under per-item ref locks
dispatch beside runs that hold ID refs of the same kind, without ever letting
two writers touch the same row at once.

## Changes (all under `core/`)

1. **Declare per-item writes.** Add to `core/tasks/effects.go`:
   `func (e Effects) PerItem(refs ...entity.Ref) Effects`. Each ref must be a
   kind-wide ref already in `writes` (construction problem otherwise, same style
   as `definition.go`'s `d.problem`). Expose it to the executor's `def` the way
   `writes` is today. Doc comment states the promise: *every write to that kind
   happens inside an item or `LockRefs` call that holds the entity's ID ref, and
   an item takes all its refs in one call and never nests (README H4).*
2. **Hold ID subjects for the run.** In the claim path
   (`core/internal/executor/dispatch.go` `claim`, and wherever `a.writes` is
   set), for every ID ref in the run's dispatch write set, take the refs in
   `e.refs` with a new non-blocking `tryLock` on `refTable` (same overlap rule,
   returns `ok=false` instead of waiting). Release with the attempt's other locks
   (`releaseLocks`). Kinds with no ID subjects take nothing (no behaviour change).
3. **Defer instead of blocking.** If `tryLock` fails, don't claim: defer with a
   new reason `deferRefLock = "reflock"` (add it next to `deferWriteSet` and to
   the reason list the metrics/run view use). The dispatcher never waits on a
   lock.
4. **New overlap rule at dispatch.** Replace the `overlapsSet(a.writes, ws)`
   checks in `gate` and at `dispatch.go:~760` with one helper that skips a pair
   `(x, y)` when `x` is a per-item ref of its run and `y` is an ID ref (either
   direction), or when both are per-item refs. Everything else is
   `tasks.Overlaps` as before. Keep `overlapsSet` for callers that need the old
   meaning (`rc.Await`'s self-block check must use the new helper too, or it
   will report false self-blocks; check `ErrAwaitSelfBlocked`).
5. **Make the fallback visible (H7).** In `dispatchOnce`, when
   `e.writeSet` errors and the code falls back to `c.d.writes`, log once per run
   with the error and count it (`e.ins`), so a broken Subjects func stops being
   silent.

## Tests (`core/internal/executor`, table style like the existing dispatch tests)

- Per-item kind-wide run + ID-subject run of the same kind: both claimed in one
  pass.
- Same, but a per-item item holds `books#X` via `LockRefs` and the queued run's
  subjects include `books#X`: queued run deferred `reflock`; claimed after the
  item releases.
- Two plain kind-wide runs: still exclusive (regression).
- Per-item + per-item on the same kind: both run.
- A per-item item calling `LockRefs(books#X)` waits while the ID-subject run
  holds `books#X`, and proceeds when that run ends.
- `Effects.PerItem` on a ref not in `writes`, or on an ID ref: construction
  problem.
- Run `go test -race ./core/...`.

## Don't

- Don't change `tasks.Overlaps`; the ref table and other callers rely on it.
- Don't add a stored claim flag.
- Don't opt any books kind in here (TASK-02..04 do).

## Done when

`make ci` green, PR merged, HANDOFF row 26a checked.

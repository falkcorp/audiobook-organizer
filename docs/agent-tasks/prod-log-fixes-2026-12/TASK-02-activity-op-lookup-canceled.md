<!-- file: docs/agent-tasks/prod-log-fixes-2026-12/TASK-02-activity-op-lookup-canceled.md -->
<!-- guid: fe60b6fe-07e4-4ce6-84a5-34ee6b89abf8 -->

# TASK-02: Stop the activity feed logging 'operation lookup failed ... context canceled'

**TODO id:** `ACTIVITY-OPLOOKUP-CANCELED` · **Priority:** P1 · **Effort:** S

## Start here

```bash
REPO=/path/to/audiobook-organizer   # your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/prodlog-task-02-activity-op-lookup-canceled" -b agent/prodlog-task-02-activity-op-lookup-canceled origin/main
cd "$REPO/.worktrees/prodlog-task-02-activity-op-lookup-canceled"
```

Read `CLAUDE.md` first (worktree discipline, file headers are `file` + `guid`
only, changelog and TODO go through `changelog.d/` and `todo.d/` fragments, the
concurrency rule). Re-verify every file and line named below with `grep`
before editing: line numbers drift. Prod evidence comes from the 2026-12-16 log
inventory (journal 2026-12-02 to 2026-12-16, 5.9M lines): the summary is
`/mnt/project-files/log-inventory/2026-12-16-prod-log-inventory.md`, the full
per-group file is on the owner's Mac at
`/Users/jdfalk/repos/ai/log-inventory-2026-12-16.md`.

Do not deploy. Open a PR (draft is fine), add a `changelog.d/` fragment, and
check off the matching `TODO.md` entry (grep `TODO.md` for the TODO id below; if
the `todo.d/` fragment has not been assembled yet, delete it in your PR).

## Problem

127k WARN lines in 14 days, 124,906 of them on 2026-12-16 alone (2,066 on
12-09): `operation lookup failed; judging its rows by type and tags ...:
operation_id=...: context canceled`, from
`internal/server/handlers/activity.go` (~:505-540).

## Background (verify before editing)

- The code already returns early for `isRequestGone(err)`, so the canceled
  context reaching the Warn is **not** the request's own: find whose context it
  is (a cache refresh, a per-request lookup with its own timeout, a
  `context.WithoutCancel` gone wrong). Also find why the volume jumped ~60x on
  12-16 (v0.234.1/v0.235.0 deployed 09:28 and 12:03 EST that day): is the SPA
  polling the activity feed far more often now (the F9-03 shell flip), and does
  each poll fan out one lookup per row?
- Lead to check first: the operations store (`web/src/stores/useOperationsStore.ts`,
  `startLiveUpdates`) polls at the fast live cadence whenever any run is live,
  and `core.outbox.relay` was always live once the events flip shipped, so the
  bell polled at the fast rate all day. The relay is now hidden (Background), so
  measure the rate again after that ships before changing anything else.
- The 'warn once per request' guard (`v.warned`) does not cap the total across
  requests, so a hot poll loop is a log flood.

## Steps

1. Reproduce with a test: a lookup whose context is canceled by something
   other than the request; assert what is logged.
2. Treat any `context.Canceled`/`DeadlineExceeded` as not-a-failure (Debug at
   most) wherever it comes from, and fix whatever cancels the lookup's context
   early if that is a bug.
3. If the poll rate rose with the shell flip, file or fix the SPA side (poll
   interval, or the SSE stream it should be using).

## Done when

- Test pins the behaviour. Explain in the PR the 12-16 spike's cause with
  evidence.

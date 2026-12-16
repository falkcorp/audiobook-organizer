<!-- file: docs/agent-tasks/prod-log-fixes-2026-12/TASK-01-job-logs-and-notices.md -->
<!-- guid: b2758d5c-da4c-4889-8415-240b0bbac91d -->

# TASK-01: Every job a person can see logs its progress and announces how it ended

**TODO id:** `JOB-LOGS-NOTICES-AUDIT` · **Priority:** P1 · **Effort:** M

## Start here

```bash
REPO=/path/to/audiobook-organizer   # your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/prodlog-task-01-job-logs-and-notices" -b agent/prodlog-task-01-job-logs-and-notices origin/main
cd "$REPO/.worktrees/prodlog-task-01-job-logs-and-notices"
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

The owner keeps finding jobs that show up in the jobs list (the bell and the
Activity page) with no log lines and no completion notification: first
`core.outbox.relay` (fixed separately, see below), then `memdb.build`. Fix this
as a class, not one kind at a time.

## Background (verify before editing)

- `core.outbox.relay` is now `tasks.Common.Background` (PR from the thread
  "Inventory prod logs and errors"): hidden from a person's run list, timeline
  and counts unless the query names the kind, and cancellable only with
  `core:system.manage`. Read `core/tasks/definition.go` (`Background`),
  `core/internal/executor/control.go` (`hiddenBackground`, `mayCancelKind`).
  That is the pattern for any other always-on system loop.
- Find `memdb.build`: `grep -rn '"memdb.build"\|memdb\.build' --include=*.go .`
  and read how its body reports (does it call `rc.Log`, `rc.Progress()`?).

## Steps

1. List every registered task kind with its shape, whether its body ever
   calls `rc.Log`/`rc.Logf` (or the module logger bound to the run), whether it
   reports progress (`rc.Progress()`), and its `Notify` setting. Put the table
   in the PR description. A small `go test` or archtest that walks the
   registered definitions is the right tool; don't do it by hand.
2. Classify each kind: **user job** (a person starts it, or its result matters
   to a person) or **system loop** (always-on plumbing, restarts itself, nobody
   acts on it). Only core kinds may be Background (the kernel refuses it on a
   module kind), so a module loop that should be hidden needs a decision the
   PR must name; don't widen the rule silently.
3. User jobs: each must log at least a start line, a periodic progress line on
   long work (count done / total) and a final summary line, and must have a
   completion notice (success and failure) through `Notify`. Fix the gaps.
   `memdb.build` is the known case.
4. Add an archtest (core/archtest or the books module's) that fails when a
   non-Background kind declares no notification, so this cannot regress.
5. The admin escape hatch the owner asked for already exists: an admin with
   `core:system.manage` can list hidden runs with
   `GET /api/core/v1/tasks/runs?kind=core.outbox.relay` and cancel one with
   `POST /api/core/v1/tasks/runs/{id}/cancel`; the relay's `Every(1m)` schedule
   starts a fresh run within a minute, so cancel is also the restart. Verify it
   end to end in a test, and document it in the tasks API docs. Do **not** add
   a maintenance job that restarts hidden jobs: the schedule already does, and
   a second restarter races the first.

## Done when

- Table of every kind in the PR. Every user job logs and notifies. The archtest
  is in place and passing. `memdb.build` shows log lines and a completion
  notice on a test server.

<!-- file: docs/agent-tasks/prod-log-fixes-2026-12/TASK-03-auto-organize-fails-every-run.md -->
<!-- guid: f20528ee-b9d8-488e-9516-258bd91c3ff4 -->

# TASK-03: Auto-organize after a scan fails every time, with a self-contradicting message

**TODO id:** `AUTO-ORGANIZE-ALWAYS-FAILS` · **Priority:** P1 · **Effort:** M

## Start here

```bash
REPO=/path/to/audiobook-organizer   # your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/prodlog-task-03-auto-organize-fails-every-run" -b agent/prodlog-task-03-auto-organize-fails-every-run origin/main
cd "$REPO/.worktrees/prodlog-task-03-auto-organize-fails-every-run"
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

426 ERROR lines (~40/day, still at 11:38 on 12-16): `Auto-organize failed
for 996 book(s): organize failed for all 2 books attempted (of 26 total); see
the organize_summary operation change for per-book errors`. Logged by
`internal/server/server.go` (~:1784), message built by `organizeOutcomeError`
in `internal/organizer/service.go` (~:667).

## Background (verify before editing)

- Three different counts in one line: 996 ids handed in, 26 total, 2
  attempted. Find why 996 becomes 26 becomes 2 (filtering by
  `RequireReadableAudio`? already-correct books not counted as attempted?).
- `organizeOutcomeError` calls it a failure when every *attempted* book failed,
  even if 24 others were already correct and skipped; check whether
  `AlreadyCorrect` is counted for books skipped before attempt.
- Read the per-book errors in the organize_summary change on prod (owner's
  server; ask the coordinator for a thread with ssh) to learn why the 2 fail:
  the 'destination occupied by a file not proven to be this book's' WARN
  (9,077 lines) is the likely cause.

## Steps

1. Make the message say what happened in one consistent set of numbers
   (handed in, skipped and why, attempted, organized, failed).
2. Fix the real failure for the recurring books, or, if they are legitimately
   blocked (occupied destination), report them as skipped-with-reason, not as
   an ERROR every scan. A book that fails the same way every scan should be
   flagged once (a review item), not logged 40 times a day.
3. Tests for the count bookkeeping.

## Done when

- No ERROR line on a scan where nothing new failed. The PR explains the 996 /
  26 / 2.

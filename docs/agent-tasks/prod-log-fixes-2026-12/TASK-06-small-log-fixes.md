<!-- file: docs/agent-tasks/prod-log-fixes-2026-12/TASK-06-small-log-fixes.md -->
<!-- guid: a0de6443-830b-4c4e-8b88-232e778545ba -->

# TASK-06: Small log and error-status fixes from the 2026-12-16 inventory

**TODO id:** `PROD-LOG-SMALL-FIXES` · **Priority:** P2 · **Effort:** S

## Start here

```bash
REPO=/path/to/audiobook-organizer   # your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/prodlog-task-06-small-log-fixes" -b agent/prodlog-task-06-small-log-fixes origin/main
cd "$REPO/.worktrees/prodlog-task-06-small-log-fixes"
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

A bundle of small, independent fixes. Each is one commit.

## Steps

1. **Version on start.** The binary never logs its version at start, so 41 of
   43 restarts in the journal can't be tied to a version. Log one INFO line at
   boot with version, commit, build date and the release track.
2. **Metadata review list 500 on client cancel.** When a browser drops its
   request to the metadata review list, the server logs a 500 instead of a
   client cancel (seen on the R4 deploy, 2026-12-16). Map a canceled request
   context to 499/no-error-log, as the other handlers do (grep `isRequestGone`).
   The same deploy flagged the review query as slow: measure it.
3. **Canceled scan logged as ERROR.** `library scan failed: scan canceled:
   context canceled` (29 times, twice on 12-16). A cancel (by a person or a
   shutdown) is not a failure: INFO with who canceled.
4. **identity_stale gate blocks** (most of v0.235.0's first 124 non-INFO lines)
   and the **author-books-index reconcile failure** at boot: read them on prod,
   decide whether they are expected after the R4 migration (then INFO and
   once) or bugs (then fix).

## Done when

- One PR, a test per item where there is behaviour.

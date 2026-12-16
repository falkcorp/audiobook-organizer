<!-- file: docs/agent-tasks/prod-log-fixes-2026-12/TASK-04-missing-scan-folder.md -->
<!-- guid: 064505ca-e6fc-49dc-a9de-e084e901ec05 -->

# TASK-04: A configured scan folder that doesn't exist logs ~20k warnings a day

**TODO id:** `SCAN-FOLDER-MISSING-FLOOD` · **Priority:** P2 · **Effort:** S

## Start here

```bash
REPO=/path/to/audiobook-organizer   # your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/prodlog-task-04-missing-scan-folder" -b agent/prodlog-task-04-missing-scan-folder origin/main
cd "$REPO/.worktrees/prodlog-task-04-missing-scan-folder"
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

217,928 WARN lines `Folder does not exist: <path>` (about 20k every day)
from `internal/scanner/service.go` (`scanFolder`, ~:557). That rate means a
missing folder is being scanned every few seconds, not once per library scan.

## Background (verify before editing)

- Find the folder path(s) in the full inventory file or prod journal, and the
  caller that scans so often (folder auto-scan? a watcher? the import path
  scanning each file's parent?).
- Decide with evidence: is the folder a stale import path or library folder in
  settings, or a path the code builds wrongly?

## Steps

1. Fix the caller that loops (if a bug).
2. Report a missing configured folder once (per process, or on change) and as
   a health/settings warning the owner can see, not a WARN per scan.
3. Test.

## Done when

- The flood is gone; a missing folder is visible once in health or settings.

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
[`INVENTORY.md`](INVENTORY.md) in this folder, the full
per-group file is kept outside the repo by the owner
(not public).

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

## Production findings (2026-12-19)

Read by Claude from the production journal, read-only. `/library/` is the library root,
`/import-a/` an import path.

**What the folders are:** not one missing configured folder. They are **per-book folders**
under the library root (`/library/<Author>/<Series>/<Book>`, ~99.8%) and a few under an
import path (38 lines). 19,774 distinct folders in the 12-17 scan; 20,205 distinct in
12-02..12-16. The configured import paths (2) and the library root all exist.

**Where they come from: the scan's dirty-folder merge.** Each daily library scan (about
14:19Z) adds the folder of every book flagged `needs_rescan` (`GetDirtyBookFoldersContext`,
`internal/books/store/pebble_store_scancache.go:507`: the directory of `book.FilePath` and of
every book file of a dirty book), merged in at `internal/scanner/service.go:315-323`:

```text
Dirty-folder scope: dropped 59 of 39273 dirty folders (59 under no enabled import path, library root or iTunes root …)
Found 39414 folders with dirty books: 39355 in scope, 39353 added to this scan   (12-19)
```

About half of those ~39k folders no longer exist (book moved or renamed by organize, merged
or trashed, path never updated). The scan walks the list one folder at a time, which is why
the WARNs come every few seconds over ~10 hours; no folder is rescanned in a loop. A missing
folder is never processed, so its book keeps `needs_rescan` and the same folders come back
in every scan.

**Daily counts** of `Folder does not exist`:

| Day | Lines |
| --- | --- |
| 12-02 | 1,627 (partial day of journal) |
| 12-04 / 05 / 06 / 07 / 08 / 09 | 20,508 / 20,193 / 15,881 / 23,689 / 19,875 / 19,838 |
| 12-03, 12-10 – 12-12 | 0 (scans did not reach the folder phase; not checked why) |
| 12-13 / 14 / 15 | 15,244 / 19,805 / 19,882 |
| 12-16 | 3,953 |
| 12-17 | 19,736 |
| 12-18 | 38 (old process, before the 03:57Z restart) |
| 12-19 | 0 |

**PR #5433 was not deployed** as of 2026-12-19: production ran v0.235.18 (`6b24a417e933`,
built 12-18 03:43Z), which predates it.

**The flood did not stop; it changed shape.** Since the v0.235.18 boot the same scan logs,
at **ERROR**, `Cannot verify scan root /library/… (walk error: open …: no such file or
directory, audio files: 0)` from `internal/scanner/fast_scan.go:205`: **3,023 lines on 12-18
and 3,023 on 12-19** (2,619 distinct folders; 20 of them have walk error `<nil>` and 0 audio
files). Why that path reports ~3k instead of ~20k was not determined.

**What is still to fix.** #5433's per-outage dedup cuts the WARN to once per folder per
process, but not the cause. The remaining work:

1. Clear (or re-point) `needs_rescan` for a book whose folder is gone, or drop such folders
   from the dirty merge, and report the count once (health or settings), not per folder.
2. Treat a gone per-book folder in `fast_scan.go` the same way: not an ERROR per folder.
   A missing per-book folder is not a missing scan root.
3. Test with a dirty book whose folder was removed: one scan clears it, the next scan
   does not list it.

Not determined: which task run starts the daily ~14:19Z scan (logged by the legacy
`operation` subsystem with no run id).

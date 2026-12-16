<!-- file: docs/agent-tasks/prod-log-fixes-2026-12/TASK-05-scanner-log-noise.md -->
<!-- guid: 7c2808fa-7fd4-4dba-93e2-882780778194 -->

# TASK-05: Turn per-file scanner warnings into per-scan summaries and stop re-hashing

**TODO id:** `SCANNER-LOG-NOISE` · **Priority:** P2 · **Effort:** M

## Start here

```bash
REPO=/path/to/audiobook-organizer   # your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/prodlog-task-05-scanner-log-noise" -b agent/prodlog-task-05-scanner-log-noise origin/main
cd "$REPO/.worktrees/prodlog-task-05-scanner-log-noise"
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

Per-file WARNs dominate the journal:
- 89,554 `suspicious file (n bytes, threshold n)` (`internal/scanner/scanner.go` ~:1799)
- 19,062 `scan-cache write-backs skipped because no book row exists` (~:2327): those files are re-hashed every scan
- 17,179 metadata `both parsers failed ... falling back to filename parsing`
- 17,123 `dhowden/tag failed: no tags found`, 4,559 `invalid content type`, 4,007 `unhandled implicit content type for atom covr`
- 4,993 `scanner.ProcessFile: tag read failed: no tags found`
- 10,854 `audiobook_service failed to extract metadata: stat: no such file`
- 1,600 TagLib stderr lines

## Background (verify before editing)

- Most are the same files on every scan. Group by file in the full inventory
  to confirm.
- The scan-cache skip means files with no book row (non-book files, or books
  deleted from the DB but still on disk) get re-hashed forever: that's real
  CPU, not just noise.

## Steps

1. Aggregate per scan: one summary line per category with a count and the
   first N paths; Debug for the per-file line.
2. Make the scan cache remember files that have no book row (keyed by path,
   size, mtime) so they are not re-hashed; check
   `internal/books/store/pebble_store_scancache.go` comments for the earlier
   attempt (prod 2026-08-24).
3. `stat: no such file`: find why metadata extraction runs on paths that are
   gone (stale rows?). Fix or report as a data-repair item.
4. Fall back from dhowden/tag to TagLib quietly; only WARN when both fail.
5. Capture TagLib's stderr into the logger at Debug.

## Done when

- A full library scan logs summaries, not per-file WARNs. Re-scan of an
  unchanged library hashes nothing new (test).

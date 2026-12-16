<!-- file: docs/agent-tasks/library-scan-split/TASK-02-deep-process-kind.md -->
<!-- guid: 5d12ef88-7fb7-4daf-828b-450a89fd3114 -->

# TASK-02 — `books.library.scan-process`: drain pending folders

**Priority:** P1 · **Effort:** L · **Depends on:** TASK-01

## ⛔ START HERE

```bash
REPO=~/repos/github.com/jdfalk/audiobook-organizer   # adjust to your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/scan-split-deep-process" -b agent/scan-split-deep-process origin/main
cd "$REPO/.worktrees/scan-split-deep-process"
```

Read [README.md](README.md) in this folder first: it lists the design holes
this task must not reopen.

## Goal

A native kind that takes pending folders, does all the slow work the scan used
to do inline, and deletes each pending row once its folder is done. Other jobs
only wait on it when they touch the same book.

## Where the slow work lives today

`internal/scanner/service.go` `scanFolder`: `ScanDirectoryParallel` (walk +
group files into books, reads tags), `ProcessBooksParallel` (tags, hashes, AI
parse, `saveBookToDatabase`, dedup), then `ss.AutoOrganizeFn`, then
`updateImportPathBookCount`. Reuse these; do not write a second pipeline.
Run setup the same way `performScanInternal` does (retired-hash scope,
scan-cache acquire, works lookup cache, file-failure/organize/deferral tallies).
Factor that setup into a helper both paths call instead of copying it.

## Design

- Kind `books.library.scan-process`, registered next to the scan kinds in
  `internal/server/library_core_ops.go` (`t7KindList` or the list the scan kinds
  are in; tasklint's unregistered-kind rule must pass).
- Params: `{ "ids": [...] }` optional. Empty = claim up to N oldest pending
  rows (N = 200 folders, config key alongside `ConcurrentScans`).
- `Effects`: the scan's table list + `ResScanPending`.
  `Subjects`: `books/scan_pending#<id>` for each claimed id, plus
  `books/books#<id>` for each book that already owns a file in those folders
  (look up by path prefix before claiming). NOT `books/library_scan`: a deep
  batch must not block a fast scan. Keep `Yields` (stand-down) like the scan.
  Because Subjects is computed from params, the enqueuer (TASK-03) passes the ids.
- `DedupeQueuedRuns` only for the empty-params form.
- Per folder: re-stat files; if any changed since the row was written or is
  inside the rescan-age gate (`rescanGateNow`), release the row back to
  `pending` and skip it. Otherwise `ScanDirectoryParallel(folder)` ->
  `ProcessBooksParallel` -> `AutoOrganizeFn` -> `DeleteScanPending`. On error,
  `ReleaseScanPending(id, err)`; after 5 attempts leave it `failed` (visible in
  the Library, TASK-04) and stop retrying automatically.
- Concurrency (CLAUDE.md rule): folders are disjoint, so process them with a
  bounded pool; `ProcessBooksParallel` is already parallel inside a folder, so
  the outer pool is small (2–4). Say in a comment why disjoint folders cannot
  touch the same book row (and what the scanlock still guards).
- Checkpoint: the set of finished ids; on restart re-claim the rest
  (`ReclaimStaleScanPending` first).
- Progress, in files: `total = sum(FileCount)` of claimed rows,
  `current += FileCount` as each folder finishes; message
  `"Processed X of Y new or changed files (folder: …)"`.
- Result: folders done / released / failed, files, books created/updated,
  organize tally, file failures (reuse the scan's result keys).
- When it finishes and pending rows remain, enqueue the next batch (so the
  backlog drains in batches of N, each a short run).
- Schedule/startup: a cheap check (e.g. every 15 min and at boot after
  readiness) that enqueues the empty-params form if `CountScanPending` > 0.

## Tests

- A folder with a new chapter file next to an existing book's files attaches
  the file to that book (no new book). Hole 3.
- A folder moved on disk (old path missing, new path pending) relinks the
  existing book instead of creating a duplicate. Hole 4.
- A file modified after the row was written is released, not processed. Hole 6.
- Two runs given overlapping ids: each folder processed once (claim).
- Restart mid-batch resumes without re-processing finished folders.
- Write-set: a `books/books#X` apply is not deferred by a batch on other books
  (use `tasks.Overlaps` like `internal/server/library_scan_subjects_test.go`).

## Done when

Tests above + `go test -race` on `internal/scanner` and `internal/server`
(run targeted `-run` patterns; the server package is large), changelog
fragment, PR admin-merged.

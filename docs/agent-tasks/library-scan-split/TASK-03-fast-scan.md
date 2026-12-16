<!-- file: docs/agent-tasks/library-scan-split/TASK-03-fast-scan.md -->
<!-- guid: 7ea17ce7-186b-4704-900c-2d803b5adc76 -->

# TASK-03 — `books.library.scan` becomes a fast walk that exits

**Priority:** P1 · **Effort:** M–L · **Depends on:** TASK-01, TASK-02 merged

## ⛔ START HERE

```bash
REPO=~/repos/github.com/jdfalk/audiobook-organizer   # adjust to your clone
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/scan-split-fast-scan" -b agent/scan-split-fast-scan origin/main
cd "$REPO/.worktrees/scan-split-fast-scan"
```

Read [README.md](README.md) in this folder first: it lists the design holes
this task must not reopen.

## Goal

The scan walks the disk, compares with what we know, writes pending folders,
enqueues the deep job, and exits, in minutes rather than hours.

## Design

- New `ScanService.PerformFastScan(ctx, req, log) (FastScanResult, error)` in
  `internal/scanner/fast_scan.go`. `libraryScanCore` calls it instead of
  `PerformScan` for `books.library.scan`, `books.library.scan-full` and HEAD's
  `library.scan` def. `library.import` and the folder auto-scan keep the old
  inline path (single folders, user is waiting on them).
- Folders: same set as today (`determineFoldersToScan` + `mergeDirtyFolders`
  + unfinished-torrent skip from `withScanDeferrals`).
- Walk with `filepath.WalkDir`, **stat only**: no tag reads, no hashing, no
  grouping. Skip `isExcludedPath`; keep only `config.AppConfig.SupportedExtensions`
  (+ cue/m3u if grouping needs them later). Parallel over top-level
  subfolders with a bounded pool (NumCPU; it is I/O bound, so cap at 8).
- Classify each audio file against the scan cache
  (`GetScanCacheMapContext`, path -> mtime/size/needs_rescan):
  unchanged (cache hit, same size+mtime, not needs_rescan), changed, dirty
  (needs_rescan), new (no cache entry). Full sweep (`scan-full`): everything
  is `changed`. Missing = cache paths under the walked roots that the walk did
  not see.
- **Leftover is computed by set membership, not subtraction** (README hole 1):
  `leftover = new + changed + dirty`. Result fields: `total_on_disk`,
  `known_unchanged`, `new`, `changed`, `dirty`, `leftover`, `missing`,
  `pending_folders`.
- **Empty-root guard** (hole 5): if a root that has known files walks to zero
  audio files, or the walk of a root errors at its top, log an error, record
  nothing for that root (no pending rows, no missing count), and mark the result
  `root_unreadable: [...]`.
- Group leftover files by parent folder -> `UpsertScanPending` (skip
  `ErrScanPendingBusy`). Do not create or modify books. Do not touch missing
  files (hole 11): only count them.
- Write set: Effects = `ResLibraryScan`, `ResScanPending`, `ResActivity`;
  Subjects = `books/library_scan` + `books/scan_pending`. The fast scan writes
  nothing else now, so drop the table list from its Effects. Keep `Yields`.
- At the end enqueue `books.library.scan-process` with the pending ids in
  batches of N (TASK-02), then return.
- Progress: indeterminate while walking with message
  `"Walked X files (Y new or changed)"`, ending at
  `UpdateProgress(total_on_disk, total_on_disk, "Found L new or changed files of T; processing queued")`.
- Checkpoint: per root folder done (the walk is cheap; re-walking a root is fine).
- Delete the per-chunk resume plumbing from the fast path only if nothing else
  uses it (library.import still does; check).

## Tests

Classification table test (each class incl. needs_rescan and full sweep);
leftover never negative and equals new+changed+dirty with missing paths
present; empty-root guard; pending rows grouped by folder; no book writes
(MockStore expects none); enqueue called with every pending id; timing test on
a synthetic tree of 20k files stays well under a second per 10k files.

## Done when

Tests pass, `docs/` page for the scan (if one exists, grep "library scan")
updated, changelog fragment, executive summary
(`docs/executive-summaries/`, wide blast radius), PR admin-merged.

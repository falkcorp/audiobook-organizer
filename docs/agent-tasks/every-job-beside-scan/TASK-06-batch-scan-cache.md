<!-- file: docs/agent-tasks/every-job-beside-scan/TASK-06-batch-scan-cache.md -->
<!-- guid: 35d27f14-99be-4a1b-8a6d-dd5cf6a54b06 -->

# TASK-06: A scan batch loads only its own folders' scan cache

**Model:** Opus · **Priority:** P2 · **Depends on:** nothing

## Why

Prod 2026-12-21: every `books.library.scan-process` batch spends ~70 s of its
~90 s median in `withScanSetup` (`internal/scanner/service.go`) loading the
WHOLE scan cache (`GetScanCacheMapContext` walks every book_file row, 495
loads = 9.7 h a day) to process 200 folders. Cutting that is a 3-4x faster
drain.

## The trap (why this is not a two-line change)

The cache is a process-global (`globalScanCache`, `AcquireScanCache`,
`internal/scanner/scanner.go`), shared by every concurrent run: the first
run's map wins, and `AcquireScanCache(nil)` means "full run" and blanks it for
everyone. Installing a 200-folder subset there would make a concurrent
library scan treat every other file as new and re-read the library; passing nil
would force the concurrent scan to a full re-read.

## Do

1. Carry a per-run cache on ctx: `withRunScanCache(ctx, m)` and
   `scanCacheFor(ctx)` that prefers the ctx value, else the global. Switch the
   four read sites (`scanner.go` incremental skip ~L1726,
   `group_ownership.go` deferGroupsToOwnership, `incremental_digest.go` (add a
   ctx parameter), and any new one `grep -n globalScanCache` finds).
2. For a pending batch (`batch != nil`), build the subset: `os.ReadDir` each
   batch folder (direct children only, as the batch walks them), and for each
   regular file look up its book_file row by path (add a store method
   `GetScanCacheEntries(ctx, paths)` that reads the path index, live row
   preferred over retired as `GetScanCacheMapContext` does). Put it on ctx; do
   NOT call AcquireScanCache for the batch.
3. Test: a batch run concurrently with a full-cache run leaves the global map
   untouched; a batch skips an unchanged sibling file in its folder; the load
   for a 200-folder batch reads only those paths.
4. Measure on prod (TASK-05): "Loaded scan cache" time per batch before/after.

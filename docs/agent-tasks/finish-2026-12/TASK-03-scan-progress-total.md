<!-- file: docs/agent-tasks/finish-2026-12/TASK-03-scan-progress-total.md -->
<!-- guid: 9e9b9dde-894d-439a-be4e-ea73e035a881 -->

# TASK-03: deep scan progress counts every pending file, not one batch

**Model:** Sonnet · **Priority:** P2 · **Effort:** S · **Topic:** `scan-progress-total`
**TODO id:** `SCAN-PROGRESS-ESTIMATE`

Start with the shared start block in [README.md](README.md).

## Owner's ask (2026-12-16)

"Make the items-left estimate a plain count: total files in the directory minus files the
library already knows = files left to process; progress is processed / that number."

## What exists now (verify)

- The fast scan (`internal/scanner/fast_scan.go`) walks the library and puts every new or
  changed folder in the pending store. Its total is the walk itself, so that part is done.
- The deep job (`runPending` in `internal/server/scan_process.go`) drains pending folders in
  batches of up to `pendingBatchSize` (default 200 folders) and re-enqueues itself for the
  next batch. Its progress is `state.Files` of `state.Total`, and `DrainPending`
  (`internal/scanner/pending_queue.go`) sets `Total` to **this batch's** files only. So with
  5,000 pending files the user sees "Processed 40 of 120", then a new job "0 of 118", and so on.
- `CountScanPending(ctx)` (`internal/books/store/scan_pending.go`) returns
  `(folders, files, err)` for everything still pending.

## Steps

1. In `runPending`, read `CountScanPending` once when the run starts (after
   `ReclaimStaleScanPending`) and keep `overallLeft := files`.
2. Change the progress message to show both numbers, for example:
   `Processed 40 of 120 files in this batch; 4,880 files left in the scan queue`.
   The progress bar (`env.progress(current, total, msg)`) stays per batch: a bar that
   jumps back between chained jobs is worse than a bar per job.
3. Put `files_left_after` (a fresh `CountScanPending` after the drain) in the run's `out`
   map so the Activity page shows it.
4. Do not add a second walk or a per-file store read. `CountScanPending` once or twice per
   run is the whole budget. If it turns out to scan the whole store, say so in the PR and
   read it only once.
5. Check `TODO.md` for `SCAN-PROGRESS-ESTIMATE` and tick it in the same PR.

## Do not edit

- `internal/scanner/fast_scan.go` and the pending store's claim logic.

## Tests

- Extend the existing `runPending` test in `internal/server` (grep for `runPending` in
  `*_test.go`) to assert the message contains the overall count and `out` has
  `files_left_after`.
- `go test ./internal/server/ ./internal/scanner/ -run 'Pending|ScanProcess' -race`

## Done when

Tests pass, `changelog.d/` fragment, TODO item ticked, row checked off in `HANDOFF.md`.

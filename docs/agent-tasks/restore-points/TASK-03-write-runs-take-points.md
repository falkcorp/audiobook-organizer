<!-- file: docs/agent-tasks/restore-points/TASK-03-write-runs-take-points.md -->
<!-- guid: cdedeceb-7408-4958-b48e-337954fa9f12 -->

# TASK-03: each write run takes one restore point

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Topic:** `restore-points-runs`
**Depends on:** TASK-01 merged.

## Build

1. A small books helper (e.g. `internal/restorepoint`) wrapping `Deps.RestorePoints`:
   `Begin(ctx, runID, reason) *Handle`, `Handle.End(failed bool)`. A guard refusal or
   no service logs a warning and the run continues (never fail a run for a missing point).
2. Take one point **before the first write** of a run of:
   - organize started by a person (`internal/server/library_core_ops.go` organize kind);
   - batch apply / save-first apply (`internal/server/batch_apply_op.go`);
   - dedup merge job (`books.dedup.candidate-merge`, `internal/server/duplicates_ops.go`);
   - bulk write-back (`internal/server/library_writeback_op.go`);
   - repairs that write books (`internal/repairs/engine.go`, apply mode only, not preview).
3. Scan: the per-batch auto-organize (`server.go`, the post-scan organize hook, and the
   deep scan's `runPending` in `internal/server/scan_process.go`) shares **one point per
   scan run**. The point id goes in the scan run's checkpoint state so a resumed run
   (restart) reuses it rather than taking another.
4. Store the point name on the run's result (`restore_point`) so TASK-04 and the UI find it.
5. Remember `CLAUDE.md`'s concurrency section: take the point once, outside any worker pool.

## Tests

Each listed kind takes exactly one point per run and releases it on success; a scan of 50
batches takes one; a resumed scan reuses its point; a guard refusal lets the run finish.

## Done when

Tests pass, `changelog.d/` fragment, row checked off in `HANDOFF.md`.

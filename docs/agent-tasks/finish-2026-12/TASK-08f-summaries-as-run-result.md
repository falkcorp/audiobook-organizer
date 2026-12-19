<!-- file: docs/agent-tasks/finish-2026-12/TASK-08f-summaries-as-run-result.md -->
<!-- guid: c459ef31-0194-43e7-9a9b-8f169e844215 -->

# TASK-08f: job summaries become the run's Result

**Model:** Sonnet · **Priority:** P3 · **Effort:** S · **Topic:** `summaries-as-run-result`
**Depends on:** nothing (plan approved 2026-12-19). **Can run beside:** 08b, 08c, 08g.

Plan: [`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md).
Read it first, especially section 1 (inventory) and the owner decisions. The owner
approved the plan on 2026-12-19 (D1, D2 and D3: yes to all three). Start with the shared
start block in [README.md](README.md).

## Do

1. Three jobs write `SaveOperationSummaryLog`. Nothing reads it.
   - `internal/maintenance/jobs/backfill_book_files.go` (around l.195)
   - `internal/maintenance/jobs/recompute_book_aggregates.go` (around l.273)
   - `internal/maintenance/jobs/backfill_file_hashes.go` (around l.1467)
   Return the same summary struct (or a small JSON-tagged copy) as the kind's `Run`
   result instead. Check it fits in `rc.ResultLimit()`.
2. Remove `SaveOperationSummaryLog`, `GetOperationSummaryLog` and
   `ListOperationSummaryLogs` from the store, its interfaces, the
   `plugins/maintenance/deps_jobs.go` wrapper and the mocks (`make mocks`).
3. Tests: each job's run record carries the summary in `Result`. Fix or delete the
   store tests of the removed methods.

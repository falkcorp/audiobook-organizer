<!-- file: docs/agent-tasks/finish-2026-12/TASK-08d-results-on-core-rows.md -->
<!-- guid: 12f83eeb-c60f-4eed-82bd-cf65b7171088 -->

# TASK-08d: per-book results as core run rows

**Model:** Sonnet · **Priority:** P3 · **Effort:** M · **Topic:** `results-on-core-rows`
**Depends on:** 08b and 08c merged.

Plan: [`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md).
Read it first, especially section 1 (inventory) and the owner decisions. **Do not start
until the plan's row in `HANDOFF.md` says the owner approved it.** Start with the shared
start block in [README.md](README.md).

## Do

1. Add a books adapter (e.g. `internal/books/runrecords/`) with:
   - `Put(rc *tasks.RC, r *database.OperationResult) error` → `rc.PutRow(tasks.Row{ID: bookID,
     Subjects: []entity.Ref{book ref}, Class: status, Data: resultJSON})`.
   - `Results(ctx, runID) ([]database.OperationResult, error)`: core rows first (through
     08b's `RunRecords` reader), then `taskresult:`, then `op_result:`, and a book already
     seen wins, the same rule as `GetOperationResults` today. Also read whatever
     08a found for M4-imported v1 history.
2. Switch every writer in plan section 1 (`taskresult:` table, "writes own run") to
   `Put` with the kind's `RC`. Thread `rc` (or a `func(Row) error` built from it) through
   the env structs that already carry the op ID (`kinds_t7.go` `OpID: string(rc.RunID())`,
   `plugins/dedup/env.go`, `maintenance/jobs/kinds.go`). If a writer turns out to write
   another run's rows, stop and move it to 08c's family. Do not write it to core.
3. Switch every reader to `Results`. Keep the method name `GetOperationResults` on the
   narrow interfaces if that keeps the diff small, but back it with the adapter.
4. Delete `GetOperationResultsPage`, which has no caller.
5. Tests: a fetch writes N rows into core and none into `taskresult:`; a run with rows
   only in `taskresult:` is still read; a restart test: interrupt a candidate fetch
   after K books, restart on the new code, resume, and get no refetch of the K books
   and no lost book.

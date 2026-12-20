<!-- file: docs/agent-tasks/finish-2026-12/TASK-08i-retire-side-record-families.md -->
<!-- guid: e61a9e2b-04dc-4277-a780-9c4d0f60242a -->

# TASK-08i: convert and retire the side-record families (store-level change)

**Model:** Opus · **Priority:** P3 · **Effort:** M-L · **Topic:** `retire-side-record-families`
**Depends on:** 08c, 08d, 08e, 08f, 08g merged and deployed. **Raises the books store
level, so it needs a prod-copy rehearsal (TASK-08j) before release.**

Plan: [`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md).
Read it first, especially section 1 (inventory) and the owner decisions. The owner
approved the plan on 2026-12-19 (D1, D2 and D3: yes to all three). Start with the shared
start block in [README.md](README.md).

## Do

1. A new books data step at the next books level. Copy how M4 is declared in
   `internal/books/flipshape/stepids.go` and the cutover machinery in
   `core/kernel/cutover_importers.go`. Work in chunks with a persisted cursor per
   family, resumable, with a dry-run mode that reports counts only:
   - `taskresult:` / `op_result:` → core rows of the same run via
     `tasks.Importer.RunData{Rows: …}` (`Row.Data` = the JSON, `Class` = status,
     `Subjects` = the book). Rows with status `applied` / `rejected` also write
     08c's decision. A row whose run is gone is deleted.
   - `taskstate:` / `opstate:` of an open run → named checkpoint `books.state`
     (`:params` → `books.state.params`). Terminal or missing run → deleted.
   - `tasksummary:` / `opsummary:` → deleted (decision D3).
   - Each chunk deletes exactly the source rows it converted, in the same batch.
   - Last, after every family above is converted (and the imported `head-v1-result:`
     checkpoints are converted or deleted, so no fetch result lives outside core rows),
     call `tasks.SubjectIndex.RebuildSubjectIndex` on core's run store in the same
     level step. It files every row under its subjects and marks the rows-by-subject
     index complete (TASK-08h). Only then does
     `metabatch.LatestFetchResults` read the index instead of scanning every fetch
     run. It must run in the level step and nowhere else: an older build writes rows
     without index entries, so the complete mark is only safe behind the new level.
2. After the step, the `taskresult:` / `taskstate:` / `tasksummary:` claims refuse
   every Set, like the HEAD families. Remove the fallback reads added by 08d and 08e,
   the legacy constants in `pebble_store_operations.go`, and the `opstate:` part of the
   retention sweep in `retention_and_hygiene.go`.
3. Tests: the crash matrix for the step (kill after each chunk, re-run, same result).
   Dry-run counts equal real counts. A corpus case in `internal/books/testdata/r2corpus`
   with answers. After the step, the review screen shows the same rows for every run
   as before.

## Do not

Run it on prod. Release goes through TASK-08j.

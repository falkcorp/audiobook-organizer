<!-- file: docs/agent-tasks/finish-2026-12/TASK-08b-core-run-records-api.md -->
<!-- guid: 506dd829-e0d5-4668-b5b8-6bbc1a1ce4d9 -->

# TASK-08b: core run-record API (row payload, one-row put, reader, named checkpoints)

**Model:** Opus · **Priority:** P3 · **Effort:** M · **Topic:** `core-run-records-api`
**Depends on:** nothing (plan approved 2026-12-19). **Can run beside:** 08c, 08f, 08g.

Plan: [`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md).
Read it first, especially section 1 (inventory) and the owner decisions. The owner
approved the plan on 2026-12-19 (D1, D2 and D3: yes to all three). Start with the shared
start block in [README.md](README.md).

## Why

Books needs to keep per-book results and job state in core's run storage. Core lacks
three small, app-neutral pieces (plan section 2: G1, G2, G4). All work is in `core/`.
Books code does not change in this task.

## Do

1. **G1 row payload and one-row put.** Add ``Data json.RawMessage `json:"data,omitempty"` ``
   to `tasks.Row` (`core/tasks/source.go`), with a size bound as a named constant
   (start at 64 KiB, and adjust to 08a's largest value if it has run). Add an
   optional capability interface in `core/tasks/stores.go`, next to `KindCounter`:
   `RowPutter { PutRow(ctx, b *storage.Batch, id RunID, r Row) error }`. It upserts by
   `r.ID`, refuses with the same closed-ledger error as `ReplaceRows` once the run is
   terminal, and refuses an empty ID or an oversize `Data`. Implement it on the native
   store (`core/tasks/native.go`). Expose it to kinds as `rc.PutRow(Row) error` in
   `core/tasks/rc.go`, staged through the attempt so fencing applies.
2. **G4 named checkpoints.** Add `rc.CheckpointAs(name string, v any) error` and
   `rc.RestoreAs(name string, v any) (bool, error)` over the existing
   `h.Checkpoint(name, v)` / `h.Restore(name, v)`. Refuse names that clash with the
   executor's own (see `storedName` in `core/internal/executor/attempt.go`), and
   document the `app.` namespacing the books side will use (`books.state`).
3. **G2 reader.** Add an optional reader on the tasks client:
   `RunRecords { Rows(ctx, id) iter.Seq2[Row, error]; Row(ctx, id, rowID) (Row, bool, error);
   Checkpoint(ctx, id, name) ([]byte, bool, error) }`. It checks the caller may view the
   run, using the same rule as the run-view routes, and needs no batch.
4. Tests: a case for each in `core/tasks/taskstest/storesuite.go` (put, upsert, refused
   when terminal, oversize refused, reader order, named checkpoint survives an attempt
   restart and fencing rejects a stale attempt). Run `make -C core ci-gates`, then
   `make -C core coredoc` and commit the output. Update the API-stability golden if the
   gate asks for it. Every change must be additive.

## Do not

Change `RunStore` itself (frozen), touch books code, or add a store level.

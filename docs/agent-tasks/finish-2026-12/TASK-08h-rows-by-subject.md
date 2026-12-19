<!-- file: docs/agent-tasks/finish-2026-12/TASK-08h-rows-by-subject.md -->
<!-- guid: 918a4071-a401-4589-9654-319c1363887b -->

# TASK-08h: rows-by-subject index for "latest result per book"

**Model:** Opus · **Priority:** P3 · **Effort:** M · **Topic:** `rows-by-subject`
**Depends on:** 08d merged, and 08a's census showing the scan takes over 2 s. Skip this
task and check it off if 08a measured it under 2 s.

Plan: [`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md).
Read it first, especially section 1 (inventory) and the owner decisions. **Do not start
until the plan's row in `HANDOFF.md` says the owner approved it.** Start with the shared
start block in [README.md](README.md).

## Do

1. Core (app-neutral): when `PutRow` / `ReplaceRows` / the importer write a row with
   `Subjects`, also write an index entry `subject → (kind, run, row)` in the same batch,
   and delete it with the run (`Delete`, `Prune`). Add an optional capability
   `RowsBySubject(ctx, ref, kind) iter.Seq2[RunRow, error]`, newest run first. This
   adds a core key family, so declare its claim. No store level is needed, because
   there are no old entries to convert: older rows fall back to the scan.
2. Books: `metabatch/candidates.go` (latest per book) and the list-fetches path in
   `server/metadata_batch_candidates.go` use `RowsBySubject` when available and fall
   back to today's scan.
3. Tests: storesuite cases (index written, removed on prune, order). Books test: the
   same answer from index and scan on a fixture. A benchmark on a 10,000-book
   fixture.

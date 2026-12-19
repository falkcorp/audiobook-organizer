<!-- file: docs/agent-tasks/finish-2026-12/TASK-08-side-records-to-core-plan.md -->
<!-- guid: 3cc3cf3d-04a5-4d05-a42c-9b4b753228fc -->

# TASK-08 (plan only): move per-run side records onto core's run storage

**Status (2026-12-19): plan written and approved by the owner (D1-D3 yes).** See
[`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md)
and its follow-up tasks TASK-08a to TASK-08j in [README.md](README.md).

**Model:** Opus · **Priority:** P3 · **Effort:** M (writing) · **Topic:** `side-records-plan`
**TODO id:** `TASK-SIDE-RECORDS-TO-CORE` · **Output:** one plan document, no code.

Start with the shared start block in [README.md](README.md).

## Background

The tasks flip (F5-18) re-homed some per-run records into three books key families so the
flip could ship fast: `taskresult:` (per-book results), `taskstate:` (job state and
journals) and `tasksummary:` (summaries). The owner decided on 2026-12-09 to ship that
first and later move them onto core's run storage: per-book results as run rows, state and
journals as run checkpoints, summaries as the run result.

Writers and readers include the metadata candidate fetch and its review and apply screens,
revert-metadata-fetch, metabatch, backfill-file-hashes and recompute-book-aggregates. The
history M4 imported as `head-v1-result:` checkpoints must stay readable from the review
screen.

## Write

`docs/plans/2026-12-side-records-to-core.md` (with a `file`/`guid` header), covering:

1. **Inventory:** every reader and writer of the three families. Get it with
   `grep -rn 'taskresult:\|taskstate:\|tasksummary:' --include=*.go .` and follow each to
   its callers. A table: family, file:function, reads or writes, which kind.
2. **Core capacity:** what core's run storage offers today (`core/tasks/` run rows,
   checkpoints, results). For each use in the inventory, say which core feature replaces
   it, or that core lacks one. A missing core feature must be app-neutral (mediacore).
3. **Migration:** how existing records move (a data migration raises the store level and
   needs a prod-copy rehearsal), or why they can be left to age out.
4. **Order of PRs:** small steps, each shippable alone, each with its tests. Mark which
   step needs a store-level change.
5. **Risks:** the review screen's history, resume after restart (owner rule: every job
   survives a restart), and the read cost on a library of about 10,000 books.

## Do not

Write code, or change any of the families. The owner approves the plan first.

## Done when

The plan PR is open and ready (docs only, so you may merge it), and its row says
"plan written, waiting on the owner".

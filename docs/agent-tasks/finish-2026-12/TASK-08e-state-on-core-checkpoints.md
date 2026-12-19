<!-- file: docs/agent-tasks/finish-2026-12/TASK-08e-state-on-core-checkpoints.md -->
<!-- guid: 8871eeb5-94a3-4624-9409-34261a0ec12e -->

# TASK-08e: job state and journals as named core checkpoints

**Model:** Sonnet · **Priority:** P3 · **Effort:** M · **Topic:** `state-on-core-checkpoints`
**Depends on:** 08b merged. **Can run beside:** 08d (different files) if you rebase carefully.

Plan: [`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md).
Read it first, especially section 1 (inventory) and the owner decisions. **Do not start
until the plan's row in `HANDOFF.md` says the owner approved it.** Start with the shared
start block in [README.md](README.md).

## Do

1. `internal/operations/state.go` is the choke point. Give `SaveCheckpoint`,
   `LoadCheckpoint` and `ClearState` a core-backed path: when the context carries the
   running kind's checkpoint functions, write `rc.CheckpointAs("books.state", state)`.
   Read core first, then `taskstate:`, then `opstate:`. `ClearState` clears both. Put
   the functions in the context at the kind boundary (`maintenance/jobs/kinds.go` next to
   `maintenance.WithOperationID`, plus the t7 and dedup env builders), so the call sites
   in itunes, dedup, organizer, recompute-book-aggregates and metadata bulk write-back
   don't change.
2. `maintenance/jobs/backfill_file_hashes.go` chunk journal (`SaveOperationState` /
   `GetOperationState` on `r.journalID`, around l.774 and l.1170) →
   `rc.CheckpointAs("books.state.params", …)`, with the same read fallback.
3. Leave `metabatch/upgrade.go` alone (TASK-08g) and the retention sweep alone
   (TASK-08i removes what it was for).
4. Tests: each converted kind resumes from a core checkpoint; a run whose state exists
   only in `taskstate:` resumes (deploy in the middle of a run); a stale attempt cannot
   overwrite a newer attempt's checkpoint.

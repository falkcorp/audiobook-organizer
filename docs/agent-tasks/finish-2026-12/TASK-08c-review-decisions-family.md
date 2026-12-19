<!-- file: docs/agent-tasks/finish-2026-12/TASK-08c-review-decisions-family.md -->
<!-- guid: a9321f84-d251-4544-bf9c-feda09a68546 -->

# TASK-08c: keep review decisions (applied / rejected) in their own books family

**Model:** Sonnet · **Priority:** P3 · **Effort:** S-M · **Topic:** `review-decisions-family`
**Depends on:** owner approval (decision D1). **Can run beside:** 08b, 08f, 08g.

Plan: [`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md).
Read it first, especially section 1 (inventory) and the owner decisions. **Do not start
until the plan's row in `HANDOFF.md` says the owner approved it.** Start with the shared
start block in [README.md](README.md).

## Why

The review screen marks a book applied or rejected by rewriting the finished fetch
run's result row. Core will not accept writes to a finished run's rows. A review decision
is per-book books state, so it gets its own family, and the fetch result stops changing.

## Do

1. Add a books family `candreview:<run id>:<book id>` → `{status, at, actor}`. Declare
   it in `internal/books/store/keyfamilies.go` and give it a claim like its neighbours.
   Add `SetReviewDecision`, `ReviewDecisions(runID) map[bookID]decision` and a delete
   to the store and to any gate wrapper the compiler asks for.
2. Change the writers to call `SetReviewDecision` instead of rewriting the result row:
   - `internal/server/metadata_batch_candidates.go`: the reject handler (around the
     `cr.Status = "rejected"` block) and the mark handler below it.
   - `internal/server/apply_when_scanned_op.go`: the `cr.Status = "applied"` block.
3. Change every reader of fetch results that looks at `status` (`metadata_batch_candidates.go`
   list and review paths, `metabatch/candidates.go`, `bulk_apply_preview.go`,
   `revert_metadata_fetch.go`) to overlay the decision on the row. Put the overlay in one
   helper, e.g. `metabatch.WithReviewDecisions(results, decisions)`, so none of them
   repeats it.
4. Existing rows already marked `applied` / `rejected` keep working, because the
   overlay only adds. TASK-08i copies them into the new family.
5. Tests: reject then reload shows rejected; apply-when-scanned then reload shows
   applied; the fetch run's result row is unchanged after both.

## Done when

`grep -n 'Status = "rejected"\|Status = "applied"' internal/server` finds no rewrite of a
result row.

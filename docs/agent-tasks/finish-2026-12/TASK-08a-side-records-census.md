<!-- file: docs/agent-tasks/finish-2026-12/TASK-08a-side-records-census.md -->
<!-- guid: 0736280f-a9fb-414d-9f3f-8940c9ac339d -->

# TASK-08a: census of per-run side records on a prod copy (read-only)

**Model:** Claude (needs a prod copy) · **Priority:** P3 · **Effort:** S · **Topic:** `side-records-census`
**Depends on:** nothing. This one may run before the owner approves the plan, because it
only reads.

Plan: [`docs/plans/2026-12-side-records-to-core.md`](../../plans/2026-12-side-records-to-core.md).

## Do

On a ZFS clone of the prod store, never the live store, count and report:

1. Keys and total value bytes under `taskresult:`, `taskstate:`, `tasksummary:`,
   `op_result:`, `opstate:`, `opsummary:`. Also the number of distinct runs in each
   family, the largest single value, and the run with the most rows.
2. For the runs named in those families: how many exist in core's run store, and how
   many of those are terminal and how many are open.
3. Where M4's imported v1 history keeps per-book results. List the checkpoint names and
   row prefixes on imported v1 runs in `c/tasks/`, and settle whether anything called
   `head-v1-result:` exists. If the results are in core, say whether the review screen
   can see them today. It reads only the books families.
4. Time `metabatch.CandidateFetchOps` plus the per-run `GetOperationResults` loop in
   `internal/metabatch/candidates.go` against the clone. This decides whether TASK-08h
   is needed (the threshold is 2 s).
5. Count `taskresult:` rows with status `applied` or `rejected`. These are the review
   decisions TASK-08c moves.

## Output

Put the numbers in a new section "Census (TASK-08a)" of the plan document, and open a
docs PR. Keep hostnames, IPs and local paths out, because the repo is public.

<!-- file: docs/agent-tasks/scan-side-by-side/TASK-06-dedup-merge-per-item.md -->
<!-- guid: 9cba28a6-192b-46a1-8a5e-c22e34d3d9f1 -->

# TASK-06 — Dedup merge job runs beside the scan

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Depends on:** TASK-01 merged (#5526)

Read [README.md](README.md) first, then TASK-04's "Done" note: it is the pattern.

## Done (2026-12-20)

Built by Claude in the scan-side-by-side thread. Not as separate items: the run
body is the dedup handler's merge loop, so the handler got a lock hook
(`SetMergeBookLocks`) and the server's `lockBooksForMerge` takes, for each
merge (one pair, or one whole cluster), `books#<id>` core refs via
`tasks.LockRefs` and then `scanlock.Books.LockSet` on the same IDs: the books
and every member of their version groups (`applyBookLockSet`, groups over 32
fall back to the book alone, as the bulk apply does). Released before the next
merge, so a run never holds two sets. Outside a run (merge in the request) only
the scan lock is taken. A lock that fails (run cancelled while waiting) is a
counted failure and the pair stays pending. A vanished book was already a stale
skip (MAYDEPLOY-B2). The kind declares `PerItem(books/books)` only. It takes no
scan stand-down. Rows a merge writes: keeper, loser, the loser's version-group
members (group redirect), all inside the set.

## Goal

`books.dedup.candidate-merge` (the review-queue merge job, `internal/server/dedup_merge_job_on_core.go`)
runs while `scan-process` batches drain, waiting only on the books a batch holds.

## Steps

1. Each merge is one item. Its `ExclusiveRefs` are `books#<id>` for both books
   of the pair and every member of their version groups, all in one set; inside
   the item, take `scanlock.Books.LockSet` on the same IDs before any write, and
   release after. List every book row the merge writes (keeper, loser, version
   siblings, any book a file is moved to) in the PR body and check each is in
   the set.
2. A book gone when the item starts (merged or deleted since the list was made)
   is a skip, counted, not a failure.
3. Declare `Effects.PerItem` for `books/books` only. Every other kind-wide write
   stays plain.
4. Check whether the job takes the scan stand-down. If it does, say in the PR
   whether it can stay (it only quiesces the full scan and folder scans).
5. Tests: a merge whose book a scan batch holds waits, then runs; a merge of
   two other books runs at once; a vanished book is a skip.

## Done when

`make ci` green, PR merged, HANDOFF row 26f checked.

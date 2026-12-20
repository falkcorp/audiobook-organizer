<!-- file: docs/agent-tasks/scan-side-by-side/TASK-02-scan-locks-what-it-writes.md -->
<!-- guid: a26c7a5c-e950-463d-9656-8bd982ca24b4 -->

# TASK-02 — Scan batches lock every book and name they write

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Depends on:** TASK-01 merged

## ⛔ START HERE

```bash
REPO=/path/to/audiobook-organizer
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/scan-side-scan" -b agent/scan-side-scan origin/main
cd "$REPO/.worktrees/scan-side-scan"
```

Read [README.md](README.md) first (holes H2, H3, H4).

> **Resolved without code (2026-12-20).** The scanner already holds the
> per-book scan lock (`internal/scanlock`) over every book row it reads and
> writes, version group and rows found mid-save included (`requireHeld` in
> `internal/scanner/scan_book_lock.go` restarts a book with the wider set
> before any write). Author, series and narrator create is resolve-or-create
> under the store's name-index locks. A per-item job closes H2 by taking the
> scan lock of each book it writes, after its core ref locks (TASK-04 does).
> Adding blocking core `LockRefs` calls inside the scanner, as the steps below
> ask, would be wrong: a worker holding a scan lock and waiting on a core ref
> held by an item that waits on that scan lock is a deadlock. Kept below for
> the record only.

## Goal

After TASK-01, a `books.library.scan-process` batch holds its subject books for
the whole run. This task makes that **complete**: the batch must hold the lock
on every existing book it writes, and on every author/series name it
finds-or-creates, so per-item jobs running beside it never write the same row.

## Steps

1. **Find every book write in the deep pipeline.** Start at
   `internal/server/scan_process.go` (`runPending` → `s.scanService.ProcessPending`)
   and follow into `internal/scanner`. List every place that updates or deletes
   an *existing* book row (attach file, metadata merge, ASIN/title match to a
   book outside the folder, any merge or dedup step). Put the list in the PR
   body with file:line.
2. **One choke point.** Route those writes through one helper that, given the
   run's context, calls `tasks.LockRefs(ctx, books#<id>)` for a book not already
   held and keeps the release until the run ends (the attempt releases leftovers
   on end; you don't need to release early). If a write touches two existing
   books (merge), lock both in **one** call. New books need no lock (fresh IDs).
3. **Name locks for shared rows (H3).** Wrap the scan's author and series
   find-or-create in `tasks.LockRefs(ctx, books/authors#name:<normalized>)` /
   `books/series#name:<normalized>`, using the same normalisation the lookup
   uses (find it; don't invent a new one). Export one helper per kind from the
   package that owns the lookup so TASK-03 uses the identical key.
4. **Tests.** Unit-test the choke point with a fake RC that records LockRefs
   calls: a file matched into a book outside the subjects locks that book; a
   merge locks both in one call; author create locks the name ref.

## Don't

- Don't opt `scan-process` into `PerItem` — it holds ID refs, it isn't a
  kind-wide walker.
- Don't touch the scan's `Subjects` func except to fix a real miss you find in
  step 1 (say so in the PR).
- Don't change batch size or the chain's priority (already `PriorityLow`).

## Done when

`make ci` green, PR merged, HANDOFF row 26b checked.

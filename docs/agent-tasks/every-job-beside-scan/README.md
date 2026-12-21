<!-- file: docs/agent-tasks/every-job-beside-scan/README.md -->
<!-- guid: 8d3ed46c-3341-4659-aa7d-cb121d394f91 -->

# Every job runs beside every other job (per-book locks)

Owner's ask (2026-12-21): all jobs, the library scan included, run at the same
time as long as they touch different books. Two fixers that want the same book
must not race: one locks it, the other waits, and the check-and-lock is atomic.

Read this whole file before any task here. Earlier work this builds on:
[scan-side-by-side/README.md](../scan-side-by-side/README.md) (core PerItem,
subject ref locks, lock order).

## Where things stand

- Core already supports it: a kind that declares `Effects.PerItem(books)` is
  dispatched beside runs that hold book IDs (scan batches) and beside other
  per-item runs, on the promise that every book it writes is locked first.
- Only 3 kinds keep that promise today: `books.metadata.batch-apply-cached`,
  `books.dedup.candidate-merge`, `books.maintenance.credits-backfill`.
- Per-book locking is the default for every kind that writes `books/books`: a
  kind declares `Effects.PerItem(books)`, or declares `Effects.WholeKind(reason)`
  where the kind is defined, saying why it holds the whole resource for its run
  (a whole-index pass, a journal revert). A whole-kind writer blocks every scan
  batch (and every other such job) for its whole run. The guard
  `TestBookLockGuard_PerBookIsTheDefault` in `internal/books/book_lock_guard_test.go`
  fails CI for a books writer with neither, for one with both, and for a
  `WholeKind` reason on a kind that does not write books. The count of
  `WholeKind` kinds is capped (`maxWholeKindBookWriters`) and may only go down.
- Prod check 2026-12-21: these locks were NOT why the scan queue stalled (that
  was a queue-head jam, fixed in #5572). This work is about letting jobs run
  together at all.

## The one helper: `internal/booklock`

`booklock.Hold(ctx, ids...)` takes, for the whole set in ONE call: core ref locks
`books/books#<id>` (inside a run), then the per-book scan lock
(`internal/scanlock`). Both are sorted all-or-wait sets, so two jobs wanting
overlapping books never deadlock and never both proceed. `booklock.Tracker`
does the same and remembers what the run holds, so a run's shared writer can
refuse a write to a book nobody locked (`booklock.ErrNotHeld`).

## Converting a kind (the recipe)

1. Find every book the kind writes per unit of work (a book, a pair, a group,
   a row). Include version-group members if it touches them
   (`Server.applyBookLockSet` expands a book to its group).
2. Wrap each unit in `booklock.Hold(ctx, thatUnitsBooks...)` (or the item's
   `ExclusiveRefs` = `booklock.Refs(set)` plus `scanlock.Books.LockSet`,
   which is what Hold does). **Re-read the book after the lock is held**, change
   it, write it, release. Never hold two Holds, never call Hold while holding a
   store/path lock.
3. A book that is gone when re-read under the lock is a skip, counted in the
   result, not a failure.
4. If the unit can discover more books mid-way (a merge finds a twin), release,
   Hold the larger set, and start the unit over.
5. Declare `.PerItem(t7Res(ops.ResBooks)...)` (or the package's equivalent) on
   the kind's Effects, remove its `.WholeKind(...)` reason and its const, and
   lower `maxWholeKindBookWriters` in `internal/books/book_lock_guard_test.go`.
6. Test: a test that runs the kind while another goroutine holds one of its
   books with `booklock.Hold` and shows the kind waits for that book only
   (see `internal/server/batch_apply_scan_side_test.go` for the shape).
7. Leave a kind kind-wide only with `Effects.WholeKind(reason)` at its
   definition (for example, it rewrites every book in one pass with no
   per-book unit). Say why in the reason.

Do not touch the scan-stand-down holds while converting: they cover full-scan
coordination, a separate concern. Remove one only if the task says so.

## Tasks

| Task | Kinds | Model |
| --- | --- | --- |
| [TASK-01](TASK-01-repairs-engine.md) | 26 `books.repairs.*` fixers, one engine | Opus |
| [TASK-02](TASK-02-maintenance-kinds.md) | 77 `books.maintenance.*` | Opus (split 02a/02b by file group) |
| [TASK-03](TASK-03-dedup-acoustid-deluge.md) | 17 dedup / acoustid / deluge | Opus |
| [TASK-04](TASK-04-library-metadata-other.md) | the rest (library, metadata, metafetch, entities, ai, ...) | Opus |
| [TASK-05](TASK-05-prod-check.md) | prod check after deploys | Claude only |
| [TASK-06](TASK-06-batch-scan-cache.md) | scan batch loads only its folders' cache (~70 s of every ~90 s batch) | Opus |

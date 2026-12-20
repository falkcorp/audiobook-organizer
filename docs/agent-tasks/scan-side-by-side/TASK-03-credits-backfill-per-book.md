<!-- file: docs/agent-tasks/scan-side-by-side/TASK-03-credits-backfill-per-book.md -->
<!-- guid: 007bc165-e74a-4834-b769-cdfa534c7070 -->

# TASK-03 — Credits backfill locks per book and runs beside the scan

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Depends on:** TASK-01 and TASK-02 merged

## Done (2026-12-20), by a different route

Built by Claude in the scan-side-by-side thread. The backfill is a
whole-library planner (spellings settled across every book, narrator records
created and the unused ones deleted again), so it cannot honestly write
"beside" a scan that creates and links narrators: hole 2 below has no
store-level fix, because a book's narrator link is written under the book's
stripes, not the narrator name lock, so a delete-if-unlinked check cannot
stop a scan worker linking the record between the check and the commit.

What landed instead:

- The kind declares `PerItem(books/books)`, so it is **dispatched** beside a
  running `scan-process` batch instead of waiting for a gap between batches
  (which, with batches chaining, it rarely got).
- Each cohort write is one item whose `ExclusiveRefs` is `books#<id>`
  (`t6g3ItemsOpts.Refs`), which keeps the PerItem promise against the other
  per-item writers (bulk apply, dedup merge).
- A live apply stands down `books.library.scan-process` as well as
  `books.library.scan` (`t6g3Deps.ScanProcessKey`, set by books from
  `scanProcessStandDownKey`). The running batch yields (it declares `Yields`,
  restarts from its pending rows) and no new batch starts until the apply
  releases. So the three holes cannot open: no scan writes during the plan,
  the creates or the cleanup. Every `Writer.Do` and item start renews both
  holds. A dry run holds nothing and runs fully beside the scan.

Trade-off: imports pause for the length of a live apply (planning plus the
cohort's writes). The fuller fix, if that pause ever matters, is a narrator
link lock that the scan's linking writes take, plus `MintNarrator`, so the
cleanup can be checked-then-deleted safely; the plan staleness (hole 3) is
already safe through the CAS write.

## ⛔ START HERE (original task, kept for reference)

```bash
REPO=/path/to/audiobook-organizer
git -C "$REPO" fetch origin
git -C "$REPO" worktree add "$REPO/.worktrees/scan-side-credits" -b agent/scan-side-credits origin/main
cd "$REPO/.worktrees/scan-side-credits"
```

Read [README.md](README.md) first (holes H1, H3, H4, H6).

## Goal

`books.maintenance.credits-backfill` (`internal/plugins/maintenance/credits_backfill.go`)
runs while scan batches drain, waiting only on the books a batch holds.

## Holes found 2026-12-20 (close these first)

The backfill holds the scan stand-down (`books.library.scan`) for its whole
apply and is written around that: nothing else creates or links narrators
while it runs. `scan-process` batches do not honour that key, and opting the
kind into `PerItem(books)` lets them run beside it. Three places then break:

1. **Created vs resolved narrators.** `cbRun.createNarrator` calls the store's
   resolve-or-create `CreateNarrator`. A record the scan created after the run
   started comes back as if this run made it (not in the start index, created
   after `startedAt`), so `deleteUnusedCreated` may delete it. Fix: a
   `MintNarrator` that reports whether this call minted the row (as
   `MintAuthor` does for authors); only minted rows are claimed as created.
2. **The count-then-delete window** in `deleteUnusedCreated` (documented
   there as accepted under the stand-down) is live with the scan running: a
   scan worker that resolved the record can link it between the count and
   the delete. Fix: a store-level delete-if-unlinked under the narrator
   name-index lock, or hold a stand-down of the `scan-process` key for the
   cleanup pass only (seconds).
3. **Changed since plan.** The write is already a CAS (`errCreditsBackfillChanged`),
   so a book the scan changed is not clobbered; it fails as
   `cbChangedSincePlan`. Beside the scan this gets common. Consider one
   re-plan of that book inside its item before failing it.

Item locking: each cohort write is one item with `ExclusiveRefs`
`books#<id>` (plus its version group, as `server.applyBookLockSet`) and the
book's scan lock taken inside the item, in that order (see
`internal/server/batch_apply_op.go`, `underScanLock`). Opt in only
`PerItem(books/books)`: the scan's dispatch set names no other kind.

## Steps

1. **Per-book items.** Every pass of the backfill that writes a book runs its
   writes inside an item whose `ExclusiveRefs` (or one `ic.LockRefs` call at the
   item's start) is exactly `books#<id>` plus that item's author name refs from
   TASK-02's helper. All refs in one call; never lock again inside the item
   (README H4). Find every write path, including the narrator-file pass and the
   apply of the cohort; list them in the PR body.
2. **Book gone = skip (H6).** If the book is missing when the item starts
   (merged or deleted by the scan since the run listed IDs), count it in the
   result (`skipped_gone`) and return nil.
3. **Opt in.** Declare `Effects.PerItem(books/books, books/authors)` (and any
   other kind-wide write only if every write to it is now under an item ref;
   otherwise leave it exclusive and say why in a comment). Keep `Effects.Writes`
   unchanged.
4. **Concurrency rule from CLAUDE.md** still holds: keep `Concurrency` set on
   `registry.RunItems` / the native pool.
5. **Tests.** An item for a book another holder has locked waits and then runs;
   a vanished book is a skip; the definition declares PerItem for exactly the
   refs you claim; `go test -race` on the package.

## Don't

- Don't make items skip locked books (README: items wait).
- Don't change credit-matching logic.

## Done when

`make ci` green, PR merged, HANDOFF row 26c checked.

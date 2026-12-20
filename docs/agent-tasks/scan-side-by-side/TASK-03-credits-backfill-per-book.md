<!-- file: docs/agent-tasks/scan-side-by-side/TASK-03-credits-backfill-per-book.md -->
<!-- guid: 007bc165-e74a-4834-b769-cdfa534c7070 -->

# TASK-03 — Credits backfill locks per book and runs beside the scan

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Depends on:** TASK-01 and TASK-02 merged

## ⛔ START HERE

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

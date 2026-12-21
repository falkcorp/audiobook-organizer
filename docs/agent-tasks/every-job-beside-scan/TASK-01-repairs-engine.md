<!-- file: docs/agent-tasks/every-job-beside-scan/TASK-01-repairs-engine.md -->
<!-- guid: 6073391b-fa83-4083-bfee-5c7a10d0b823 -->

# TASK-01: Repairs fixers lock their rows' books

**Model:** Opus · **Priority:** P2 · **Depends on:** README read

All 26 `books.repairs.*` kinds run through one engine
(`internal/repairs/engine.go`, `RunApply` -> `applyOne`) and share
`ConcurrencyKey books.repairs.apply` (one repairs run at a time; keep that).
Each planned row names its books (`Row.BookIDs`).

## Do

1. In `applyOne`, before the guards and `Replan`: `hold := tracker.Hold(ctx,
   lockSet(planned.BookIDs))` where lockSet adds version-group members. If
   `fresh.BookIDs` adds books, release, Hold the union, re-run guards +
   Replan once; a second growth is `OutcomeChangedSincePlan`.
2. One `booklock.Tracker` per `RunApply`. Install a book check on the
   repairs `Writer` (and through it `opswriter.Writer`): every write that
   names a book (Modify, ModifyCredits, SetPrimaryAuthor, Journal/Step with a
   BookID, RepointBookFile, MoveBookFiles, Recompute, LockFields,
   SetTrackNumber, AddBookTag, SetUserState) refuses a book the tracker does
   not hold with `booklock.ErrNotHeld` wrapped in `ErrRetryLater`, so the row
   is retried, never half-applied silently. Log the fixer ID and book.
3. `Writer.Beat` callers that write through store helpers directly
   (`versionprimary.EnsureSinglePrimary`, `merge.FollowAbsorbedJournaled`):
   check the books those helpers write are in the row's set; add them to the
   lock set up front.
4. Run every fixer's existing tests with the check installed; any
   `ErrNotHeld` is a fixer writing outside its row: widen that fixer's
   `Row.BookIDs` at plan time, do not loosen the check.
5. Declare `PerItem(books)` on the repairs kind's Effects
   (`internal/repairs/kinds.go`, the `tasks.Writes(books, series)` line) and
   delete the 26 rows. `books/series` stays kind-wide.
6. Tell the "Group fixers into a few operations" work (books.fix.<group>
   parents) that repairs children are now per-item.

## Kinds

- `books.repairs.consolidation-leftovers` (reasonNotConverted)
- `books.repairs.dedup.series-prune` (reasonNotConverted)
- `books.repairs.duplicate-copies` (reasonNotConverted)
- `books.repairs.folder-books` (reasonNotConverted)
- `books.repairs.fragment-consolidation` (reasonNotConverted)
- `books.repairs.maintenance.added-at-from-source` (reasonNotConverted)
- `books.repairs.maintenance.audible-read-status` (reasonNotConverted)
- `books.repairs.maintenance.author-named-series` (reasonNotConverted)
- `books.repairs.maintenance.auto-filled-status` (reasonNotConverted)
- `books.repairs.maintenance.import-library-state` (reasonNotConverted)
- `books.repairs.maintenance.merge-cleanup` (reasonNotConverted)
- `books.repairs.maintenance.partial-download-copies` (reasonNotConverted)
- `books.repairs.maintenance.refetch-lost-candidates` (reasonNotConverted)
- `books.repairs.maintenance.relink-pre-fix-imports` (reasonNotConverted)
- `books.repairs.maintenance.repair-combined-author-credits` (reasonNotConverted)
- `books.repairs.maintenance.repair-junk-authors` (reasonNotConverted)
- `books.repairs.maintenance.repair-junk-titles` (reasonNotConverted)
- `books.repairs.maintenance.repair-swapped-title-author` (reasonNotConverted)
- `books.repairs.maintenance.reparse-folder-names` (reasonNotConverted)
- `books.repairs.maintenance.scan-title-revert` (reasonNotConverted)
- `books.repairs.maintenance.tag-franchise` (reasonNotConverted)
- `books.repairs.maintenance.version-twin-metadata` (reasonNotConverted)
- `books.repairs.master-list-import` (reasonNotConverted)
- `books.repairs.reconcile.missing-files` (reasonNotConverted)
- `books.repairs.retired-versions` (reasonNotConverted)
- `books.repairs.version-group-primary-repair` (reasonNotConverted)

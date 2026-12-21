<!-- file: docs/agent-tasks/author-index/TASK-02-author-conflict-resolver.md -->
<!-- guid: 4b3f68b6-b8f8-4bef-8e43-95944d70b3cc -->

# TASK-02: a fixer that decides which author wins

**Model:** Opus · **Priority:** P1 · **Effort:** L · **Topic:** `author-conflict-resolver`

Read [README.md](README.md) first. The evidence rule and its holes there are the spec.

## Why

The credits backfill refuses to choose between two authors. That keeps about 2,100
books out of the author-books index (2026-12-21 counts):

| Backfill class | Count | The disagreement |
| --- | --- | --- |
| `author_id_snapshot_conflict` | 1,028 | `Book.AuthorID` vs the `Book.Author` snapshot |
| `author_id_not_primary` | 460 | AuthorID is credited but another credit is first |
| `author_id_duplicate_name_in_join` | 352 | the same name credited twice, under two records |
| `author_id_dangling` | 252 | AuthorID or a join row names no record |
| `author_id_tombstoned` | 22 | AuthorID or a join row names a merged-away record |

## Group rule (2026-12-21): extend first, then add one member

Fixes are now grouped operations (`internal/fixgroups`, design
`docs/plans/2026-12-21-grouped-fix-operations.md`, CLAUDE.md "Adding a Fixer"). This task
is two members of **Fix authors and narrators**, not one new catch-all fixer:

- **Extend `books.maintenance.author-id-repair`** for `author_id_dangling` and
  `author_id_tombstoned`. It already repairs dangling and duplicate author ids, but its
  dangling phase picks the next author by join position (`next_author_by_position`),
  which the README evidence rule forbids. Replace that choice with the evidence rule,
  follow a tombstone to its merge target, and keep the placeholder fallback only for a
  dangling id with no evidence at all. Keep its params and its dry-run default.
- **Add the new fixer below** only for the classes nothing covers today:
  `author_id_snapshot_conflict`, `author_id_not_primary` and
  `author_id_duplicate_name_in_join`. In the same PR, list it in
  `internal/fixgroups/fixgroups.go` under `Authors`, right after
  `books.maintenance.author-id-repair`, as `on(rp("maintenance.resolve-author-conflicts"))`.
  `TestFixGroups_EveryKindIsListed` fails until you do.

Both write through the same evidence scorer: put it in one place
(`internal/authorcredit` or a new small package) and call it from both.

## What to build

A new Repairs-lane fixer, `maintenance.resolve-author-conflicts` (books kind
`books.maintenance.resolve-author-conflicts`). Register it the way
`combined_author_fixer.go` is registered (kind map, start requirements, Repairs-lane
listing). One row per book.

1. **Plan.** For each book in the classes above, gather the candidates (AuthorID, each
   author-role join row, the snapshot's id) and score them with the README rule. Use
   the same readers the backfill uses. Don't add a second definition of "the book's
   authors".
2. **Write**, only when one candidate wins outright:
   - make it position 0 of the join and `Book.AuthorID` (through
     `Writer.SetPrimaryAuthor`, which keeps the organizer's filing author in step);
   - `duplicate_name`: when both records carry the same ASIN, or neither has one and
     the name folds to exactly those two records, it's one person: repoint the book to
     the winning record. Don't merge the author records here; list the pair under
     the informational class `author_records_to_merge` for `author-duplicate-merge`.
   - `dangling` / `tombstoned` (in `author-id-repair`, see the group rule above): a
     tombstone resolves to its merge target. Follow it
     (`FindAuthorByASIN`'s tombstone rule). A dangling id with a live join leaves the
     join's winner. A dangling id with no evidence is left alone (author-id-repair
     owns the placeholder fallback).
3. **Hold**, with a reason, on: a tie, no evidence, a combined candidate
   (`skipped_combined`, TASK-01's), the placeholder, a user lock, owner-manual books,
   and a winner that disagrees with an unlocked file tag. That last one is still
   written, but the reason says "tag disagrees" so TASK-03 can watch for scan
   reversions.
4. **Apply** like the combined fixer: re-plan under the scan stand-down, compare-and-set
   on the exact credit list and AuthorID, one journal row per book
   (`undo.ChangeTypeJunkAuthorCredits` shape or a new type with a revert), revert via
   the operation. Workers: bounded pool partitioned by book id (no two workers touch
   one book), per CLAUDE.md.
5. Search identity: a primary-author change invalidates metadata candidates. Report
   the count (`books_to_reidentify`) like the backfill does.

## Tests

- One fixture per class and per evidence tier: ASIN wins over tag, applied metadata
  wins over tag, tag alone wins over nothing, tie held, namesake held (two live
  records, different ASINs), undone apply ignored, user lock held, placeholder never
  chosen.
- Revert restores the exact join and AuthorID.
- After apply, the credit census on the fixture no longer lists the book in
  `author_id_join_empty` / `author_id_not_in_join`, and
  `pebble_store_author_books_index.go`'s reconcile counts it as trusted.

## Done when

- One PR; preview by default; HANDOFF row 30b checked off.

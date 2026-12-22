<!-- file: docs/agent-tasks/author-index/README.md -->
<!-- guid: dcd71e5c-a3af-459d-af27-713cdaf02a39 -->

# Make the author-books index trustworthy

Every boot, the author-books index reconcile reports `author-books index not trusted:
N listable book(s) carry an AuthorID their credit row does not name`, so author book
lists fall back to the slow scan for the life of the process. The credits backfill
(`books.maintenance.credits-backfill`) was meant to close the gap. It does not: it
writes only the cases it can prove, and files the rest to review. This folder fixes
what it leaves.

Since 2026-12-22 uncovered books no longer keep the index untrusted: the reconcile
keeps their links in memory (`docs/decisions/2026-10-30-author-books-index.md`). The
wrong authors on those books are still worth fixing for their own sake.

Tasks: TASK-01 and TASK-02 can run in parallel (different files; both touch only
author credits, and TASK-02 skips what TASK-01 owns). TASK-03 is Claude only (prod).

## Production facts (2026-12-21, v0.235.6x)

- Credits backfill apply `01MABDP8K7Z5XZ6C7EAZWTT4G4`: 6 books written of 65,618. The
  big 2026-12-19 apply (`01MA7NVEVARRS3CASSTEJ730VR`, 45,270 written) already did the
  easy cases.
- Credit census before/after (`01MA9RQEP7MHR8MVY8J4EMPFA0` / `01MABDPS5ER5P88JAWWR586FZ8`):
  `author_id_join_empty` 1,003 -> 1,000, `author_id_not_in_join` 2,900 -> 2,895. The boot
  check counts only listable books: 1,987 on 2026-12-20.
- Where the backfill sent them (class key: count). These are the review classes
  defined in `internal/plugins/maintenance/credits_backfill.go`; read each class's
  text there.
  - Combined names: `author_source_combined` 1,280, `author_join_combined` 1,073
    (TASK-01)
  - `author_id_snapshot_conflict` 1,028: the main author (`Book.AuthorID`) disagrees
    with the author name on the book (`Book.Author` snapshot) (TASK-02)
  - `author_id_not_primary` 460: AuthorID is credited, but not first (TASK-02)
  - `author_id_duplicate_name_in_join` 352: same person credited twice under two
    records (TASK-02)
  - `author_id_dangling` 252, `author_id_tombstoned` 22 (TASK-02)
  - `held_owner_manual` 1,464 (Doctor Who / Big Finish / Torchwood): stay held. Not in
    scope.
- The book ids for every class are at
  `GET /api/v1/operations/01MABDP8K7Z5XZ6C7EAZWTT4G4/class-lists/<class>` (prod; Claude
  only). Use them as fixtures' shapes, not as data in the repo (the repo is public).

## The rule for "which author wins" (default, set 2026-12-21)

When two candidates for a book's main author disagree, pick by evidence, best first:

1. **Audible author id.** A candidate whose author record carries an Audible author
   ASIN (`Author.ASINs`, `internal/books/store/pebble_store_author_asin.go`) that also
   appears on the book's applied Audible metadata, or that the authority index
   (`internal/authority`, tier A) ties to that name.
2. **The applied metadata match.** The author list of the metadata that was actually
   applied to the book (the book has `MetadataSource` set and an ASIN, and the apply
   journal row exists). A cached candidate that was never applied is not evidence.
3. **The file tag.** The artist/album-artist author the book's files carry (the
   guard's tag reader, `repairsGuardTags`).
4. **Tie or no evidence:** do not write. File the book under a review class that says
   which candidates tied and why, so it shows in the Repairs lane.

As built (`internal/authorevidence`, 2026-12-22), three readings of the rule above:

- The authority lists never pick a winner alone. They prove that a name is a real author,
  not that this author wrote this book. They only supply the Audible id of an author the
  applied metadata lists without one.
- Applied metadata that names none of the candidates contradicts them all. The book is
  held; the file tag is not asked to overrule it.
- A name in the artist tag that the book credits as narrator is not evidence of an author.

Never pick by "most books", alphabetical order, or which id is older. Those pick a
namesake as often as the right person.

### Holes found in review (fix them as written here)

- **Namesakes.** Two real people with the same name are two records with different
  ASINs. Rule 1 compares ASINs, never names, so it cannot merge them. Rule 2 and 3 compare
  names: if the winning name folds (`personname.LettersKey`) to more than one live
  record, it is a tie.
- **A wrong applied match.** Rule 2 trusts an apply that the gate let through. If the
  apply was later undone (`undo-last-apply`) or the book's `metadata_review_status` says
  rejected, rule 2 is skipped for that book.
- **Combined names are not candidates.** A candidate that `authorcredit.LooksCombined`
  reports is TASK-01's job; TASK-02 skips the book (`skipped_combined`) instead of
  choosing between a person and a pair.
- **The placeholder never wins** (`authorname.IsPlaceholder`).
- **User locks win over everything.** A user-locked author field holds the book.
- **The tag goes stale on a rescan.** Rule 3 can lose to rule 1 or 2 and the next scan
  of an UNLOCKED field will read the tag back. The writer must not lock the field
  (that is the owner's lock), so say in the row reason when the winner disagrees with
  the tag; TASK-03 checks after the next scan whether any came back.

## Shared start block

- Read `CLAUDE.md` first. It is mandatory: file headers (`file` + `guid` only),
  worktree discipline, concurrency rules (whole-library loops need a bounded worker
  pool), and "Fix it right".
- Follow the existing Repairs-lane fixer shape: plan rows, preview, apply under the
  scan stand-down, every write journaled in `internal/undo` and revertable with the
  operation's revert. `combined_author_fixer.go` is the model.
- Preview by default. Never write without `{"mode":"live"}` on the start request.
- One PR per task. Add a `changelog.d/` fragment (no header) and check the HANDOFF row
  off in the same PR.

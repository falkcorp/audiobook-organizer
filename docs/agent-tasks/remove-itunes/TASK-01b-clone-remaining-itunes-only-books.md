<!-- file: docs/agent-tasks/remove-itunes/TASK-01b-clone-remaining-itunes-only-books.md -->
<!-- guid: 13c4909e-844d-4ad1-9a44-e3badbacd40c -->

# TASK-01b: bring the remaining iTunes-only books into the library

**Model:** Opus · **Priority:** P1 · **Effort:** M · **Topic:** `itunes-clone-rest`

Read the README's rules first. Gate for TASK-03: this task's dry run, run on prod by
Claude, must show 0 books whose only on-disk copy is under `books/itunes/**`.

## Why

`itunes.clone-into-library` (`internal/plugins/maintenance/itunes_clone_into_library.go`)
only plans version groups that are "held" with an **organized** member whose files are
outside the root. The 2026-12-19 prod census (TASK-01) found what it leaves behind, by
disk truth, after it cloned 49 groups:

| Case | Books/groups | What the op does today |
| --- | --- | --- |
| Group's only on-disk copy is iTunes, no member organized | 45 groups | `no_organized_member_outside_library` |
| Destination already holds a file, same size as the iTunes source, no member has a library copy | 67 groups | `destination_exists` |
| Destination holds a different-size file, no library copy | 38 groups | `destination_exists` |
| Some row flagged Missing, iTunes file is the only copy | 6 groups | `has_missing_rows` |
| Book in a group that is not a candidate (state imported 560, organized_source 229, suspicious 130, organized 53, none 8) | 940 books / 822 groups | never discovered |
| Book with no version group | 40 books | never discovered (`discoverITunesCloneGroups` needs a group) |

(120 more groups have no file on disk anywhere; nothing to save. 12 are in the newbooks
folder, already on disk outside iTunes.)

## Change

1. **Discovery:** a group (or a group-less book, as a group of one) is a candidate when no
   live member has a regular file on disk under the root outside `books/itunes/**`, and
   some live member has an active file on disk under `books/itunes/**`. Use disk truth
   (`os.Stat`), not the `Missing` flag, as #5455 did for `libraryCopies`.
2. **Source:** the best live member with an on-disk iTunes file, any library state.
   Imported / suspicious / no-state books are cloned as a new version whose state is
   what the organize service gives a clone today; do not promote metadata. Say in the PR
   what state the clone gets and why.
3. **Missing rows:** clone the files that exist; leave missing rows as they are (do not
   delete them). Report the count.
4. **Destination exists, same size:** do not reflink over it. Adopt it: link the existing
   file as the clone's row (hash both first; adopt only on equal hash, else treat as
   different). Record it in the rollback record as adopted (rollback unlinks, never deletes
   that file).
5. **Destination exists, different content:** pick a free destination with the existing
   collision rule (grep `_copy` in `internal/organizer`) and report the group as
   `destination_conflict_cloned_beside`; never overwrite.
6. Keep: reflink only, dry run by default, `group_ids` for apply, rollback records,
   refuse during `library.scan`, owner-manual books skipped, `RunItems` with
   `Concurrency` set (groups are disjoint).
7. Tests for each row of the table above.

Leave the PR ready and merge it per HANDOFF section 4 (no store level change). Claude
runs the prod dry run and apply afterwards and updates TASK-01.

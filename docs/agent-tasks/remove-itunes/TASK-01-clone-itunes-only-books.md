<!-- file: docs/agent-tasks/remove-itunes/TASK-01-clone-itunes-only-books.md -->
<!-- guid: d878c92a-245a-44be-a00f-1ea4cfd9d084 -->

# TASK-01: clone iTunes-only books into the library (prod)

**Model:** Claude (production) · **Priority:** P1 · **Topic:** `itunes-clone`

Owner (2026-12-19): move the books whose only copy is in the iTunes folder into the library.

1. Prod must run a build with #5455 (the clone op stats library copies).
2. Dry run `itunes.clone-into-library` (params `{}`). Save the result off-repo.
3. Apply with `apply: true` and `group_ids` from the dry run's `clone` decisions, in
   batches (start with 20, check them in Audiobookshelf, then larger). Not while
   `library.scan` runs (the op refuses anyway).
4. Disk census: for every live book with an active file under `books/itunes/**`, is there
   a live, organized book (same group or a library match) with a regular file on disk
   under the library root? Count the ones with none, by the dry run's skip reason.
   Target: 0. List any left (e.g. `has_missing_rows`, no version group) for the owner.
5. Record the numbers in this file and check TASK-01 off in `HANDOFF.md`.

Rollback: `rollback: true` with `group_ids` reverses a clone from its record.

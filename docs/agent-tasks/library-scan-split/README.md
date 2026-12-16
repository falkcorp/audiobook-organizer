<!-- file: docs/agent-tasks/library-scan-split/README.md -->
<!-- guid: 7f343055-92bb-4cc4-a154-04d823461e0d -->

# Library scan split: fast scan, pending holding space, deep follow-up jobs

Owner ask (2026-12-16): a library scan should do a quick file walk, compare it
against the paths and imports we already know, put everything new into a
pending holding space that shows in the Library, and exit. The slow work
(tags, hashes, AI parse, saving, dedup, organize) runs afterwards in separate
jobs so nothing else hangs on the scan. Progress is
`processed / leftover`, where leftover is the files on disk we don't already
know.

## Already done (do not redo)

The write-set fix landed with these task files: `books.library.scan`,
`books.library.scan-full` and `books.library.folder-auto-scan` now put only
`books/library_scan` in their dispatch write set (`libraryScanSubjects` in
`internal/server/library_core_ops.go`, `ops.ResLibraryScan` in
`pkg/ops/effects.go`). Before that, a running scan made core's dispatcher defer
every task that writes books, files, authors or series (reason `writeset`) for
the hours a scan runs. HEAD's v2 `library.scan` def declared no `Writes`, so
this was a regression from the F5-18 port, and the fix restores HEAD behaviour.
Use the same `Subjects` mechanism in the new kinds below.

## Tasks, in order (each PR is safe to merge alone)

| # | File | What | Depends on |
|---|------|------|------------|
| 1 | [TASK-01-pending-store.md](TASK-01-pending-store.md) | `scan_pending:` keyspace + store API | none |
| 2 | [TASK-02-deep-process-kind.md](TASK-02-deep-process-kind.md) | `books.library.scan-process` kind that drains pending folders | 01 |
| 3 | [TASK-03-fast-scan.md](TASK-03-fast-scan.md) | `books.library.scan` becomes walk + classify + enqueue, then exits | 01, 02 |
| 4 | [TASK-04-library-pending-ui.md](TASK-04-library-pending-ui.md) | pending list API + "Pending scan" chip in the Library page | 01 |

02 lands before 03 so that pending folders always have something to drain them.
04 can run in parallel with 02/03.

## Holes found in the original design (adversarial review) and how the tasks close them

1. **"total files - known files = leftover" is wrong in two directions.** Files
   that are known but changed (size/mtime differ, or `needs_rescan`) need work
   but are subtracted away; known paths that are gone from disk make "known"
   larger than what is on disk, so leftover shrinks or goes negative. Fix
   (TASK-03): compute leftover by **set membership during the walk**: a file
   counts as leftover unless it matches an unchanged scan-cache entry. Report
   `total_on_disk`, `known_unchanged`, `leftover` (= new + changed) and
   `missing` separately.
2. **Files vs books.** The work unit is a book (often many chapter files), the
   owner's numbers are files. Progress is reported in files: the deep job
   advances by the number of files of each book it finishes.
3. **A new file in an existing book's folder is not a new book.** If pending
   were per file, a new chapter dropped into an existing book's folder would
   be grouped alone and become a one-chapter book. Pending unit is the
   **folder** (TASK-01), and the deep job re-groups the whole folder with the
   existing scanner path, which already attaches files to their owning book.
4. **Moves look like new + missing.** Organize, or the owner moving a folder,
   makes the old path missing and the new path new. The fast scan must never
   create books; the deep job goes through `saveBookToDatabase`, which already
   does file-ownership and retired-hash checks, so a moved file is relinked,
   not duplicated. TASK-02 adds a test for exactly this.
5. **An unmounted or empty root would mark the whole library missing.** If a
   root walks to zero files (NFS/ZFS not mounted, permission error), the fast
   scan must abort for that root and record nothing as missing. TASK-03.
6. **Half-written files.** A copy that isn't a torrent is not caught by the
   unfinished-torrent deferral. Keep the existing rescan-age gate
   (`rescanGateNow`): the deep job re-stats each file and leaves a folder
   pending if any file changed since the fast scan saw it or is newer than the
   gate.
7. **Two scans racing.** A fast scan can run while a deep batch is processing a
   folder. Pending rows are keyed by folder path; the fast scan only updates
   rows in state `pending`/`failed`, never `processing`. A `processing` row
   whose run is no longer alive is reclaimed (TASK-02).
8. **Crash between "pending written" and "deep job enqueued".** The deep kind is
   enqueued by the fast scan AND has a schedule/startup check that enqueues it
   when pending is non-empty, with `DedupeQueuedRuns`.
9. **Pending rows must not leak.** They are not book rows: never synced to
   Audiobookshelf, never dedup candidates, never organized, never in library
   stats. Separate keyspace, read only by the pending list API.
10. **"Lock only the specific files."** The per-book `internal/scanlock` lock
    already does this between scan and applies. The deep job's dispatch write set
    is `books/scan_pending#<folder ids>` plus `books/books#<id>` for books it
    already knows it will touch; new books get fresh ids and can't conflict.
11. **Missing files.** Out of scope to act on: the fast scan counts them and
    leaves them for the existing `maintenance.recover-missing-files` path. Do
    not delete or retire anything from the fast scan.
12. **Dirty folders and unfinished torrents.** Keep both: `needs_rescan`
    folders become pending even when unchanged on disk; unfinished torrent
    folders are skipped as today (`withScanDeferrals`).

## House rules every task must follow

- Read `CLAUDE.md` first (file headers: `file` + `guid` only; worktree; concurrency rule).
- Fragments: `changelog.d/` and `todo.d/` only, headerless.
- Owner rule: admin-merge the PR, then fix forward from post-merge CI.
  Do not deploy; only the release thread deploys.
- Every job must survive a restart (checkpoint or idempotent re-run).

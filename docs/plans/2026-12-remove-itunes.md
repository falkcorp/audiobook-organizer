<!-- file: docs/plans/2026-12-remove-itunes.md -->
<!-- guid: 07ba054a-07e0-4e0e-adfa-19f33847cb33 -->

# Remove iTunes support (plan, 2026-12-19)

**Owner's ask (2026-12-19):** "Stop caring about iTunes and rip all of the iTunes code
out." And: move the books whose only copy is in the iTunes folder into the library.

## Size

About 1,000 Go/TS files mention iTunes (12,700 mentions). `internal/itunes` and
`internal/itunes/service` alone are ~32k lines. The rest is spread over maintenance
fixers (~3,000 mentions), the store, merge, reconcile, repairs, handlers and the web UI.
That is several PRs, ordered so no book loses its only file.

## Two different kinds of iTunes code

1. **Features:** the importer, ITL/XML parsing and export, playlist import, position
   sync, heal/regroup/path-reconcile/path-repair, transfer, the `/api/v1/itunes/*` routes,
   the settings pages, `cmd/itl-*`, `tools/cmd/itunes-group-preview`. Removing these
   changes nothing on disk.
2. **Protection:** every guard that keeps fixers away from books with a file under
   `books/itunes/**` (`internal/itunesguard`, `repairs.SkipITunes` and
   `ITunesDatabaseOnly`, `pathutil.UnderFrozenITunesTree` callers, the keeper rules in
   `book_file_copies`, `merge/itunes_guard.go`, dedup's `itunes_flags.go`,
   `protected_paths`). Removing these lets merge, dedup, retire and organize act on
   ~9,574 books that today are hands-off.

## Adversarial review: what goes wrong if this is done naively

| # | Hole | Fix in this plan |
| --- | --- | --- |
| 1 | The 2026-12-12 survey found 67 of 300 sampled library twins of iTunes books **absent on disk**. For those, the iTunes file is the only copy. Lift the guards first and dedup/merge can keep the ghost row and retire the real file. | Phase 1 clones every iTunes-only book into the library **before** any guard comes out, and a disk census must show zero at-risk books before phase 3. |
| 2 | The clone op (`itunes.clone-into-library`) skipped a group as `already_in_library` when a matching book's row wasn't flagged Missing, without checking the disk, i.e. exactly the ghost case. | Fixed in #5455 (stats the file). |
| 3 | `BookFile.ITunesPath` / PIDs can be the only pointer to the real file for a row. Dropping the fields first loses it. | The fields and indexes are never dropped (owner, 2026-12-19: keep the stored data). |
| 4 | Config is fail-closed: `core/config` refuses unknown keys (`ErrUnknownKey`). Deleting the `itunes.*` config section while prod's config, env (`ABO_ITUNES_*`) or override store still sets a key stops prod booting. | Phase 2 retires the keys (accepted and ignored, logged once) instead of deleting them, and checks prod's actual config first. |
| 5 | Persisted task runs and schedules name `books.itunes.*` kinds. Jobs must survive a restart (owner rule). Deleting a kind can strand or break them. | Retire kinds through `internal/books/kindrename` (`books.retired.<id>`), as other removed kinds were. |
| 6 | Stored keyspaces (`itunes:`, `deferred_itunes:`, `book_file_pid:`, `itunes_clone_record:`) are listed in `keyfamilies.go`; an unlisted live prefix trips the keyspace guard, and deleting rows is a store-level change. | Not deleted: the keyspaces are kept and marked no longer read (owner, 2026-12-19). |
| 7 | The credits backfill's guard returned at the iTunes check before the Doctor Who / Big Finish / Torchwood path check, so with `allow:["itunes"]` a DW book under `books/itunes/**` could be written. | Fixed in #5454 while removing the held-iTunes rule. Phase 3 must keep the owner-manual checks when it lifts the iTunes ones. |
| 8 | The clone op only looks at books in a version group (`discoverITunesCloneGroups`) and skips a book with any Missing row (`has_missing_rows`). iTunes-only books outside those cases stay unmoved. | Phase 1's census counts them by disk truth and lists any left over. |
| 9 | Organize has no dry-run and metadata is still bad (title as author, "Chapter 01" series). Once the guard lifts, an organize run could move the whole iTunes tree into odd folders. | Phase 3 does not run organize. The `books/itunes` tree stays where it is; files there are ordinary files. |
| 10 | The `books/itunes` files themselves. "Rip out iTunes" must not mean deleting that folder. | Nothing in this plan deletes files there. Duplicates are retired only through the dedup process, which compares copies first (owner rule 2026-12-13). |

## Phases

| Phase | What | Who | Gate |
| --- | --- | --- | --- |
| 0 | Credits and author index treat iTunes books like any other | done, #5454 | none |
| 1 | Clone iTunes-only books into the library on prod (dry run, then apply in batches), then a disk census | Claude ([TASK-01](../agent-tasks/remove-itunes/TASK-01-clone-itunes-only-books.md)) | #5455 deployed |
| 2 | Remove the features; retire kinds and config keys | Opus/Sonnet/Haiku ([TASK-02a-d](../agent-tasks/remove-itunes/README.md)) | none (no data change) |
| 3 | Lift the guards | Opus ([TASK-03](../agent-tasks/remove-itunes/TASK-03-lift-itunes-guards.md)) | phase 1 census shows 0 at-risk books. 2026-12-29: 182 at risk, so only the database-only fixers were lifted |
| 4 | Last code cleanup; stored iTunes data on books is kept (owner, 2026-12-19), no migration | Opus ([TASK-04](../agent-tasks/remove-itunes/TASK-04-drop-itunes-data.md)) | phase 3 deployed |

## Rollback

Phases 0, 2, 3: revert the PR. Phase 1: the clone op writes a rollback record per
group (`rollback=true` with `group_ids`); reflinks cost no space until either copy
changes. Phase 4: revert the PR (no stored data is deleted).

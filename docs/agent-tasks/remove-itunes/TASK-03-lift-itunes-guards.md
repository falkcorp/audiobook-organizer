<!-- file: docs/agent-tasks/remove-itunes/TASK-03-lift-itunes-guards.md -->
<!-- guid: aa3d2925-d2f0-4529-bade-66977bc02747 -->

# TASK-03: lift every iTunes guard

**Model:** Opus · **Priority:** P2 · **Effort:** L · **Topic:** `lift-itunes-guards`

**Gate:** TASK-01's census shows 0 books whose only on-disk copy is under `books/itunes/**`.
Do not start before; this task makes ~9,574 books reachable by merge, dedup and retire.

## State, 2026-12-29

The census found 182 live books whose only audio is under `books/itunes/**`, and 213
more with only a partial copy elsewhere. So the gate is **not** met, and only the guards
that protect no file are gone:

- **Lifted** (`repairs.ITunesDatabaseOnly`; each writes only the database):
  author-named series, folder-name reparse, series prune, junk authors, scan title
  revert, Audible read status, master-list read status. The tag writer still refuses
  every file under `books/itunes/**` on its own (`pathutil.UnderProtectedPath`), so a
  detail changed there never reaches the file.
- **Stay until the gate is met:** `merge/itunes_guard.go`, `itunesguard` and the
  primary-version rules, the organizer's in-place refusals, the scanner's frozen-import
  rule, the Deluge and tag-write protected paths, the keeper rules, `pathutil`'s frozen
  tree, and the fixers listed in `itunes_guard_list_test.go`. They keep a file from being
  moved, merged away, re-pointed or trashed.
- To bring the count down, `repoint-book-file-rows` takes `same_audio_copy` on an item: it
  moves a record from `books/itunes` to a library file proven to hold the same audio.
- `core.library.protected_paths` may be empty on a server, so do not count on that setting.
- Never treat `books/itunes` as a folder that can be deleted whole: it can hold device
  backups beside the audio.

## Remove

Also retire the guard-only keys `itunes.library_write_path`, `itunes.library_read_path` and `itunes.media_root` and their protected-path validation.

`internal/itunesguard`; `repairs.SkipITunes`, `ITunesDatabaseOnly`,
`GuardBookPathsIgnoringITunes` (fold into the plain guard); `handsoff.ITunesPath`;
`merge/itunes_guard.go`; dedup `itunes_flags.go`; the iTunes keeper rules in
`books/store` `keeperLess` (`COPY-KEEPER-NON-ITUNES-OUTSIDE` etc.); every fixer class
and skip reason named `*itunes*` (`grep -rn 'SkipITunes\|UnderFrozenITunesTree\|held_itunes\|skipped_itunes'`);
`books/itunes` in the default `protected_paths`.

## Must hold after

- Doctor Who / Big Finish / Torchwood and unreadable-path guards stay exactly as strong.
  Where a guard returned early on iTunes, make sure the owner-manual check still runs
  (the credits backfill had this bug, fixed in #5454).
- A copy whose file is missing on disk never wins a keeper/primary/dedup comparison over a
  present copy. Add a test per comparator (`versionprimary`, `book_file_copies`, dedup
  keep-better) with an iTunes-path present copy vs a library-path missing copy.
- No fixer moves files on its own because a guard lifted; organize is not run.
- Say in the PR which fixers will now act on iTunes books on the next nightly run.

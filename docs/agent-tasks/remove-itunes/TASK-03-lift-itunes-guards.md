<!-- file: docs/agent-tasks/remove-itunes/TASK-03-lift-itunes-guards.md -->
<!-- guid: aa3d2925-d2f0-4529-bade-66977bc02747 -->

# TASK-03: lift every iTunes guard

**Model:** Opus · **Priority:** P2 · **Effort:** L · **Topic:** `lift-itunes-guards`

**Gate:** TASK-01's census shows 0 books whose only on-disk copy is under `books/itunes/**`.
Do not start before; this task makes ~9,574 books reachable by merge, dedup and retire.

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

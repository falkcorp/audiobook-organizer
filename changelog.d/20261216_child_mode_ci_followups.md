### Changed

#### Test follow-ups to the child-mode deletion

- `internal/books/configkeys/testdata/rename_table.golden` no longer lists the `UOS_DB_PATH`, `UOS_DB_TYPE`, `UOS_ROOT_DIR` and `UOS_SOCKET` reads, which went with child mode.
- The tasks-flip guard's own self-test (`TestTasksFlipGuard_CatchesEachBypass`) now includes coredoc in its clean tree, matching the guard's list of known `TasksBoot: true` writers.

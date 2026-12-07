### Changed

- F5-18 flip branch: the tasks flip is on for good. `tasksFlipOn` returns true, the test selector and the flip-off tests are gone, and the arch guard now pins the predicate to `return true`. HEAD's ops metrics recorder is retired when the books package initialises, so nothing in the process can claim the ops families before the boot does.

### Fixed

- M4 (`books.tasks-cutover`) reported its Verify counts in runs and records, not Source rows, so the cutover suite's count rule failed on the R0 corpus (read 62, the Source held 1,167). It now counts each Source row where its fate is staged: imported, deleted by rule, or quarantined. On the R0 corpus that is 691 + 465 + 11 = 1,167.

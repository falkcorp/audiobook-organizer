### Fixed

- Review → Authors (and the series duplicates view) showed nothing after a
  duplicate scan. Since jobs moved to the new task runner, the author, series
  and book duplicate scans kept their results to themselves and never filled
  the list those pages read, so prod found 2,648 author groups on 2026-12-21
  and the page still answered "needs refresh". The author list also no longer
  empties itself 30 minutes after a scan.

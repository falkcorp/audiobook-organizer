### Fixed

- `maintenance.duration-backfill` counts a file once when a book of at most three rows holds it twice at the same size (within 4 KiB or 0.1%) with durations within 2%, even under an hour or when one copy's measurement drifted (`size-twin-rows`). The iTunes copy is the one left out. On prod (2026-12-07) this was most of the 226 remaining ~2x books (Ahead of Time, Urban Enemies, UnderVerse). Books with more rows are never judged on size, so equal CBR chapters stay summed.

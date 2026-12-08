### Fixed

- `maintenance.duration-backfill` counts a whole-book file once when a book holds it more than once under different names: when two or more counted rows remain and all carry one duration (within 1 s) of at least an hour, the extra rows are left out (`same-length-copy-rows`). On prod (2026-12-07) this was the remaining doubling after the stale-twin fix (Ashes Fall, Hunter's Oath). Equal short chapters stay summed.

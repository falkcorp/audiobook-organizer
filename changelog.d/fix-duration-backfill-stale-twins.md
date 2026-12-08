### Fixed

- `maintenance.duration-backfill` no longer doubles a book's runtime by summing a stale row beside the file it was moved or renamed to. A row whose file is missing on disk is never summed: when a present row has the same duration (within 1 s) it is left out as a stale twin, otherwise it is an unresolved segment and the book's total is withheld. A present row in the frozen iTunes tree with the same duration as a row outside it is counted once. On prod (2026-12-07) 10 of 11 sampled "~2x" corrections were these twins. The summary adds `stale-twin-rows` and `itunes-twin-rows`.
